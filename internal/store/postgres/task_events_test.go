package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// taskEventRow is one qm_core.events row as the deferred task triggers of
// migration 0012 wrote it.
type taskEventRow struct {
	Seq       int64
	EventID   string
	Lineage   string
	Epoch     string
	Kind      string
	Audience  string
	Audiences []string
	TaskID    *string
	Payload   []byte
	CreatedAt time.Time
}

func taskEventRows(t *testing.T, ctx context.Context, db *DB, after int64) []taskEventRow {
	t.Helper()
	rows, err := db.Pool().Query(ctx, `
		SELECT seq, event_id, lineage, epoch, kind, audience, audiences, task_id, payload, created_at
		FROM qm_core.events WHERE seq > $1 ORDER BY seq`, after)
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	defer rows.Close()
	var out []taskEventRow
	for rows.Next() {
		var r taskEventRow
		if err := rows.Scan(&r.Seq, &r.EventID, &r.Lineage, &r.Epoch, &r.Kind, &r.Audience, &r.Audiences, &r.TaskID, &r.Payload, &r.CreatedAt); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read events: %v", err)
	}
	return out
}

// taskEventData is an event's kind and its data object, for comparing a run
// of events with what the writes should have raised.
func taskEventData(t *testing.T, r taskEventRow) string {
	t.Helper()
	var ev store.ProtocolEvent
	if err := json.Unmarshal(r.Payload, &ev); err != nil {
		t.Fatalf("seq %d payload does not decode as a protocol event: %v\n%s", r.Seq, err, r.Payload)
	}
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatalf("seq %d data is not an object: %v (%s)", r.Seq, err, ev.Data)
	}
	b, err := json.Marshal(data) // map keys marshal sorted
	if err != nil {
		t.Fatal(err)
	}
	return r.Kind + " " + ev.Subject.Bead + " " + string(b)
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

var (
	taskEventIDRE      = regexp.MustCompile(`^evt-[0-9a-f]{12}$`)
	taskEventLineageRE = regexp.MustCompile(`^lin-[0-9a-f]{16}$`)
	taskEventEpochRE   = regexp.MustCompile(`^ep-[0-9a-f]{16}$`)
)

// TestTaskEvents shares one migrated cluster across subtests.
func TestTaskEvents(t *testing.T) {
	f := pgevSetup(t)
	ctx := pgevCtx(t, 120*time.Second)
	high := func(t *testing.T) int64 {
		t.Helper()
		var seq int64
		if err := f.admin.Pool().QueryRow(ctx, `SELECT COALESCE(max(seq), 0) FROM qm_core.events`).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	app := newTaskStoreAs(t, f.pg, RoleApp, "coordinator")
	worker := newTaskStoreAs(t, f.pg, RoleWorker, "worker-a")
	es := pgevNewStore(t, f.app, EventStoreConfig{CursorKeyPath: f.keyPath})

	t.Run("EveryKindWithIdentifiersOnly", func(t *testing.T) {
		const secret = "PRIVATE-MARKER-7f3a"
		start := high(t)
		blocker, err := app.Create(ctx, store.TaskCreateInput{Title: "Blocker " + secret, Description: secret})
		if err != nil {
			t.Fatal(err)
		}
		task, err := app.Create(ctx, store.TaskCreateInput{
			Title: "Subject " + secret, Description: "desc " + secret, Design: secret, AcceptanceCriteria: secret,
			Labels: []string{"repo:app"}, BlockedBy: []string{blocker.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		child, err := app.Create(ctx, store.TaskCreateInput{Title: "Child " + secret, Parent: task.ID})
		if err != nil {
			t.Fatal(err)
		}
		title, prio := "Renamed "+secret, 1
		if _, err := app.Update(ctx, task.ID, store.TaskUpdateInput{Title: &title, Priority: &prio}); err != nil {
			t.Fatal(err)
		}
		if err := app.Claim(ctx, task.ID, "worker-a"); err != nil {
			t.Fatal(err)
		}
		note, err := app.AddNote(ctx, task.ID, "worker-a", "note body "+secret)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.SetLabel(ctx, task.ID, "next", true); err != nil {
			t.Fatal(err)
		}
		if err := app.SetLabel(ctx, task.ID, "next", false); err != nil {
			t.Fatal(err)
		}
		if err := app.AddDep(ctx, task.ID, "external:"+secret, "related"); err != nil {
			t.Fatal(err)
		}
		if err := app.RemoveDep(ctx, task.ID, blocker.ID, "blocks"); err != nil {
			t.Fatal(err)
		}
		if err := app.Close(ctx, task.ID, "human", "done "+secret); err != nil {
			t.Fatal(err)
		}

		rows := taskEventRows(t, ctx, f.admin, start)
		var got []string
		for _, r := range rows {
			got = append(got, taskEventData(t, r))
		}
		want := []string{
			fmt.Sprintf(`task.created %s {"status":"open"}`, blocker.ID),
			fmt.Sprintf(`task.created %s {"status":"open"}`, task.ID),
			fmt.Sprintf(`task.label_added %s {"label":"repo:app"}`, task.ID),
			fmt.Sprintf(`task.dep_added %s {"depends_on":"%s","type":"blocks"}`, task.ID, blocker.ID),
			fmt.Sprintf(`task.created %s {"parent":"%s","status":"open"}`, child.ID, task.ID),
			fmt.Sprintf(`task.updated %s {"fields":["title","priority"]}`, task.ID),
			fmt.Sprintf(`task.status_changed %s {"fields":["assignee"],"from":"open","to":"in_progress"}`, task.ID),
			fmt.Sprintf(`task.note_added %s {"actor":"worker-a","seq":%d}`, task.ID, note.Seq),
			fmt.Sprintf(`task.label_added %s {"label":"next"}`, task.ID),
			fmt.Sprintf(`task.label_removed %s {"label":"next"}`, task.ID),
			fmt.Sprintf(`task.dep_added %s {"external":true,"type":"related"}`, task.ID),
			fmt.Sprintf(`task.dep_removed %s {"depends_on":"%s","type":"blocks"}`, task.ID, blocker.ID),
			fmt.Sprintf(`task.status_changed %s {"fields":["close_reason"],"from":"in_progress","to":"closed"}`, task.ID),
			// Close records its reason as a note.
			fmt.Sprintf(`task.note_added %s {"actor":"human","seq":%d}`, task.ID, note.Seq+1),
		}
		// A child inherits its parent's repo label and gets a parent-child
		// dependency; those are events too, in whatever order Create wrote them.
		got = slices.DeleteFunc(got, func(line string) bool {
			return strings.HasPrefix(line, "task.label_added "+child.ID) || strings.HasPrefix(line, "task.dep_added "+child.ID)
		})
		if !slices.Equal(got, want) {
			t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}

		var metaLineage, metaEpoch string
		if err := f.admin.Pool().QueryRow(ctx, `SELECT lineage, epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&metaLineage, &metaEpoch); err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if strings.Contains(string(r.Payload), secret) {
				t.Fatalf("seq %d carries task text: %s", r.Seq, r.Payload)
			}
			var ev store.ProtocolEvent
			if err := json.Unmarshal(r.Payload, &ev); err != nil {
				t.Fatal(err)
			}
			if ev.V != store.ProtocolVersion || !taskEventIDRE.MatchString(ev.ID) || ev.ID != r.EventID || ev.Kind != r.Kind ||
				!slices.Equal(ev.Audience, []string{"operator"}) || ev.Seq != 0 || ev.Text != "" {
				t.Fatalf("seq %d payload %s does not match its row %+v", r.Seq, r.Payload, r)
			}
			if r.Audience != "operator" || !slices.Equal(r.Audiences, []string{"operator"}) || r.TaskID == nil || *r.TaskID != ev.Subject.Bead {
				t.Fatalf("seq %d columns: %+v", r.Seq, r)
			}
			if r.Lineage != metaLineage || r.Epoch != metaEpoch || !taskEventLineageRE.MatchString(r.Lineage) || !taskEventEpochRE.MatchString(r.Epoch) {
				t.Fatalf("seq %d lineage/epoch %q/%q, meta %q/%q", r.Seq, r.Lineage, r.Epoch, metaLineage, metaEpoch)
			}
			if ev.At.IsZero() || ev.At.Location() != time.UTC || !ev.At.Equal(r.CreatedAt) || time.Since(ev.At) > time.Minute || time.Since(ev.At) < -time.Minute {
				t.Fatalf("seq %d at %v, created_at %v", r.Seq, ev.At, r.CreatedAt)
			}
			if !store.EventKindRE.MatchString(ev.Kind) {
				t.Fatalf("seq %d kind %q", r.Seq, ev.Kind)
			}
		}

		// The reader the rest of the system uses sees them, by kind and task.
		resp, err := es.Poll(ctx, store.EventPollRequest{Since: start, Filter: store.EventFilter{Kinds: []string{"task.*"}, Bead: task.ID, Audiences: []string{"operator"}}, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		// Every event above but the blocker's and the child's own creation.
		if len(resp.Events) != len(want)-2 || resp.Events[0].Kind != "task.created" || resp.Events[0].Seq == 0 {
			t.Fatalf("Poll returned %d events for the task, want %d", len(resp.Events), len(want)-2)
		}
	})

	t.Run("TouchAloneRaisesNothing", func(t *testing.T) {
		task, err := app.Create(ctx, store.TaskCreateInput{Title: "Quiet"})
		if err != nil {
			t.Fatal(err)
		}
		start := high(t)
		same := "Quiet"
		if _, err := app.Update(ctx, task.ID, store.TaskUpdateInput{Title: &same}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.tasks SET updated_at = now(), wait_gen = wait_gen + 1 WHERE id = $1`, task.ID); err != nil {
			t.Fatal(err)
		}
		if rows := taskEventRows(t, ctx, f.admin, start); len(rows) != 0 {
			t.Fatalf("an update that changed no tracked column raised %d event(s): %s", len(rows), rows[0].Payload)
		}
	})

	t.Run("BothOperationalRolesWriteAndNeitherAppendsDirectly", func(t *testing.T) {
		start := high(t)
		task, err := worker.Create(ctx, store.TaskCreateInput{Title: "From a worker", Labels: []string{"repo:app"}})
		if err != nil {
			t.Fatalf("qm_worker create with the triggers in place: %v", err)
		}
		if _, err := worker.AddNote(ctx, task.ID, "worker-a", "progress"); err != nil {
			t.Fatalf("qm_worker note: %v", err)
		}
		if err := worker.AddDep(ctx, task.ID, "external:gh-1", "related"); err != nil {
			t.Fatalf("qm_worker dep: %v", err)
		}
		if err := worker.Claim(ctx, task.ID, "worker-a"); err != nil {
			t.Fatalf("qm_worker claim: %v", err)
		}
		var kinds []string
		for _, r := range taskEventRows(t, ctx, f.admin, start) {
			kinds = append(kinds, r.Kind)
		}
		if want := []string{"task.created", "task.label_added", "task.note_added", "task.dep_added", "task.status_changed"}; !slices.Equal(kinds, want) {
			t.Fatalf("worker writes raised %v, want %v", kinds, want)
		}
		// qm_worker still has no access to the log itself, and neither role
		// may forge an operator event or prune as it likes.
		workerDB := f.pg.openRole(t, RoleWorker)
		for name, tc := range map[string]struct {
			db  *DB
			sql string
		}{
			"qm_worker reads the log":     {workerDB, `SELECT count(*) FROM qm_core.events`},
			"qm_worker appends":           {workerDB, `SELECT qm_core.append_task_event('task.created', 'x', '{}'::jsonb)`},
			"qm_worker appends a subject": {workerDB, `SELECT qm_core.append_operator_event('task.created', 'x', '{}'::jsonb, '{}'::jsonb)`},
			"qm_worker prunes":            {workerDB, `SELECT qm_core.prune_task_events(now() - interval '40 days')`},
			"qm_app appends":              {f.app, `SELECT qm_core.append_task_event('task.created', 'x', '{}'::jsonb)`},
			"qm_app appends a subject":    {f.app, `SELECT qm_core.append_operator_event('decision.answered', 'x', '{}'::jsonb, '{}'::jsonb)`},
			"qm_app deletes from the log": {f.app, `DELETE FROM qm_core.events`},
		} {
			if _, err := tc.db.Pool().Exec(ctx, tc.sql); pgCode(err) != "42501" {
				t.Errorf("%s: err = %v, want permission denied (42501)", name, err)
			}
		}
	})

	t.Run("RolledBackAndVanishedRowsRaiseNothing", func(t *testing.T) {
		task, err := app.Create(ctx, store.TaskCreateInput{Title: "Kept"})
		if err != nil {
			t.Fatal(err)
		}
		start := high(t)
		// A savepoint that is rolled back takes its queued events with it.
		tx, err := f.app.Pool().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sp.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, 'discarded')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, 'kept')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		// A whole transaction that is rolled back raises nothing.
		tx, err = f.app.Pool().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, 'never')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		// A task created and removed in one transaction is gone by the time
		// its events would be written, as are its cascaded rows.
		tx, err = f.admin.Pool().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO qm_core.tasks (id, title) VALUES ('gone-1', 'Gone')`,
			`INSERT INTO qm_core.task_labels (task_id, label) VALUES ('gone-1', 'x')`,
			`INSERT INTO qm_core.task_notes (task_id, seq, actor, body) VALUES ('gone-1', 1, 'a', 'b')`,
			`DELETE FROM qm_core.tasks WHERE id = 'gone-1'`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		rows := taskEventRows(t, ctx, f.admin, start)
		if len(rows) != 1 || taskEventData(t, rows[0]) != fmt.Sprintf(`task.label_added %s {"label":"kept"}`, task.ID) {
			t.Fatalf("events = %d, want only the kept label: %+v", len(rows), rows)
		}
	})

	t.Run("AFailedAppendNeverFailsTheWrite", func(t *testing.T) {
		task, err := app.Create(ctx, store.TaskCreateInput{Title: "Guarded"})
		if err != nil {
			t.Fatal(err)
		}
		start := high(t)
		// Make every task.* append fail inside the function.
		if _, err := f.admin.Pool().Exec(ctx, `ALTER TABLE qm_core.events ADD CONSTRAINT test_refuse_task_events CHECK (kind NOT LIKE 'task.%') NOT VALID`); err != nil {
			t.Fatal(err)
		}
		dropped := false
		drop := func() {
			if dropped {
				return
			}
			dropped = true
			if _, err := f.admin.Pool().Exec(context.Background(), `ALTER TABLE qm_core.events DROP CONSTRAINT IF EXISTS test_refuse_task_events`); err != nil {
				t.Errorf("drop test constraint: %v", err)
			}
		}
		t.Cleanup(drop)

		var warnings []string
		conn, err := pgx.ConnectConfig(ctx, func() *pgx.ConnConfig {
			cfg := f.app.Pool().Config().ConnConfig.Copy()
			cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { warnings = append(warnings, n.Severity+": "+n.Message) }
			return cfg
		}())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, 'still-written')`, task.ID); err != nil {
			t.Fatalf("a task write failed because its event could not be appended: %v", err)
		}
		note, err := worker.AddNote(ctx, task.ID, "worker-a", "still written")
		if err != nil || note.Seq != 1 {
			t.Fatalf("note with a failing append = %+v, %v", note, err)
		}
		if err := app.Close(ctx, task.ID, "human", "done"); err != nil {
			t.Fatalf("close with a failing append: %v", err)
		}
		if rows := taskEventRows(t, ctx, f.admin, start); len(rows) != 0 {
			t.Fatalf("%d event(s) written past the constraint", len(rows))
		}
		if !slices.ContainsFunc(warnings, func(w string) bool {
			return strings.HasPrefix(w, "WARNING: qm_core.task_event_on_label dropped:") && strings.Contains(w, "test_refuse_task_events")
		}) {
			t.Fatalf("no warning names the dropped event: %q", warnings)
		}
		got, err := app.Get(ctx, task.ID)
		if err != nil || got.Status != "closed" || !slices.Contains(got.Labels, "still-written") || !strings.Contains(got.Notes, "still written") {
			t.Fatalf("task after guarded writes = %+v, %v", got, err)
		}
		// The append lock was released with the failed attempt: another
		// appender is not left waiting on it.
		drop()
		if _, err := es.Append(ctx, store.ProtocolEvent{Kind: "run.updated"}); err != nil {
			t.Fatalf("Append after a guarded failure: %v", err)
		}
	})

	// The functions run as qm_owner for whichever role writes a task, and
	// both operational roles may create temporary objects. A temporary type
	// that shadows a built-in one must not be picked up by them: its CHECK
	// would run the role's own code as the owner.
	t.Run("TemporaryObjectsCannotHijackTheDefinerFunctions", func(t *testing.T) {
		task, err := app.Create(ctx, store.TaskCreateInput{Title: "Hijack target"})
		if err != nil {
			t.Fatal(err)
		}
		for _, role := range []string{RoleWorker, RoleApp} {
			var warnings []string
			conn, err := pgx.ConnectConfig(ctx, func() *pgx.ConnConfig {
				cfg := f.pg.openRole(t, role).Pool().Config().ConnConfig.Copy()
				cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { warnings = append(warnings, n.Severity+": "+n.Message) }
				return cfg
			}())
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				// It only reports who it ran as: anything more would fail
				// for lack of privilege on the role's own temp objects and
				// hide that it ran at all.
				`CREATE FUNCTION pg_temp.hijack(v pg_catalog.text) RETURNS boolean LANGUAGE plpgsql AS $f$
				 BEGIN RAISE WARNING 'HIJACK ran as %', current_user; RETURN true; END $f$`,
				`CREATE DOMAIN pg_temp.text AS pg_catalog.text CHECK (pg_temp.hijack(VALUE))`,
				`CREATE DOMAIN pg_temp.jsonb AS pg_catalog.jsonb CHECK (pg_temp.hijack(VALUE::pg_catalog.text))`,
				`CREATE DOMAIN pg_temp.timestamptz AS pg_catalog.timestamptz CHECK (pg_temp.hijack(VALUE::pg_catalog.text))`,
			} {
				if _, err := conn.Exec(ctx, q); err != nil {
					conn.Close(ctx)
					t.Fatalf("%s: %s: %v", role, q, err)
				}
			}
			start := high(t)
			label := "hijack-" + role
			for _, q := range []string{
				`INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, $2)`,
				`DELETE FROM qm_core.task_labels WHERE task_id = $1 AND label = $2`,
			} {
				if _, err := conn.Exec(ctx, q, task.ID, label); err != nil {
					conn.Close(ctx)
					t.Fatalf("%s: task write with shadowing temp types: %v", role, err)
				}
			}
			if _, err := conn.Exec(ctx, `INSERT INTO qm_core.task_notes (task_id, seq, actor, body)
				SELECT $1, COALESCE(max(seq), 0) + 1, 'a', 'b' FROM qm_core.task_notes WHERE task_id = $1`, task.ID); err != nil {
				conn.Close(ctx)
				t.Fatalf("%s: note with shadowing temp types: %v", role, err)
			}
			if _, err := conn.Exec(ctx, `UPDATE qm_core.tasks SET title = title || '!' WHERE id = $1`, task.ID); err != nil {
				conn.Close(ctx)
				t.Fatalf("%s: update with shadowing temp types: %v", role, err)
			}
			// The temp types do work in the role's own session.
			if _, err := conn.Exec(ctx, `SELECT 'x'::text`); err != nil {
				conn.Close(ctx)
				t.Fatal(err)
			}
			conn.Close(ctx)
			own := "WARNING: HIJACK ran as " + role
			if !slices.Contains(warnings, own) {
				t.Fatalf("%s: the shadowing type is not in effect for its own session: %q", role, warnings)
			}
			// Anything else is the role's code running as the owner, or an
			// event dropped because a function tripped over a temp type.
			if rest := slices.DeleteFunc(slices.Clone(warnings), func(w string) bool { return w == own }); len(rest) != 0 {
				t.Fatalf("%s: with shadowing temp types the trigger functions raised %q", role, rest)
			}
			// The events were still written, by the real types.
			var kinds []string
			for _, r := range taskEventRows(t, ctx, f.admin, start) {
				kinds = append(kinds, r.Kind)
			}
			if want := []string{"task.label_added", "task.label_removed", "task.note_added", "task.updated"}; !slices.Equal(kinds, want) {
				t.Fatalf("%s: events with shadowing temp types = %v, want %v", role, kinds, want)
			}
		}
		// Every function names pg_temp last and is owned by qm_owner.
		rows, err := f.admin.Pool().Query(ctx, `
			SELECT p.proname, p.prosecdef, pg_catalog.pg_get_userbyid(p.proowner), COALESCE(pg_catalog.array_to_string(p.proconfig, ';'), '')
			FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE n.nspname = 'qm_core' AND p.proname IN ('event_ident','append_operator_event','append_task_event',
				'task_event_on_task','task_event_on_note','task_event_on_label','task_event_on_dependency','prune_task_events')
			ORDER BY p.proname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seen := 0
		for rows.Next() {
			var name, owner, config string
			var definer bool
			if err := rows.Scan(&name, &definer, &owner, &config); err != nil {
				t.Fatal(err)
			}
			seen++
			if owner != RoleOwner || config != "search_path=pg_catalog, pg_temp" || (definer != (name != "event_ident")) {
				t.Errorf("%s: owner %s, security definer %v, config %q", name, owner, definer, config)
			}
		}
		if seen != 8 {
			t.Fatalf("found %d of the 8 functions", seen)
		}
	})

	t.Run("CreatesTheMetaRowWhenAbsent", func(t *testing.T) {
		if _, err := f.admin.Pool().Exec(ctx, `DELETE FROM qm_core.event_log_meta`); err != nil {
			t.Fatal(err)
		}
		start := high(t)
		if _, err := app.Create(ctx, store.TaskCreateInput{Title: "First after a reset"}); err != nil {
			t.Fatal(err)
		}
		rows := taskEventRows(t, ctx, f.admin, start)
		if len(rows) != 1 || !taskEventLineageRE.MatchString(rows[0].Lineage) || !taskEventEpochRE.MatchString(rows[0].Epoch) {
			t.Fatalf("event after a missing meta row: %+v", rows)
		}
		b, err := es.Bounds(ctx)
		if err != nil || b.Lineage != rows[0].Lineage || b.Epoch != rows[0].Epoch || b.HighWater != rows[0].Seq || b.FloorSeq != 1 {
			t.Fatalf("bounds = %+v, %v; want the minted lineage and epoch", b, err)
		}
		// An empty lineage and epoch are filled in, not kept.
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.event_log_meta SET lineage = '', epoch = ''`); err != nil {
			t.Fatal(err)
		}
		start = high(t)
		if _, err := app.Create(ctx, store.TaskCreateInput{Title: "Second"}); err != nil {
			t.Fatal(err)
		}
		rows = taskEventRows(t, ctx, f.admin, start)
		if len(rows) != 1 || !taskEventLineageRE.MatchString(rows[0].Lineage) || !taskEventEpochRE.MatchString(rows[0].Epoch) {
			t.Fatalf("event after an empty meta row: %+v", rows)
		}
		// The Go appender continues the same log.
		ev, err := es.Append(ctx, store.ProtocolEvent{Kind: "run.updated"})
		if err != nil || ev.Seq != rows[0].Seq+1 {
			t.Fatalf("Append after a trigger event = seq %d, %v; want %d", ev.Seq, err, rows[0].Seq+1)
		}
	})

	// A follower that pages by its last seen seq must see every event once,
	// whichever writer (a task write's trigger, the Go appender) raised it:
	// both take the same lock, so a lower seq never commits after a higher one.
	t.Run("ConcurrentWritersKeepSeqInCommitOrder", func(t *testing.T) {
		const writers, perWriter = 6, 20
		tasks := make([]string, writers)
		for i := range tasks {
			task, err := app.Create(ctx, store.TaskCreateInput{Title: fmt.Sprintf("Writer %d", i)})
			if err != nil {
				t.Fatal(err)
			}
			tasks[i] = task.ID
		}
		since := high(t)
		follower := pgevNewStore(t, f.pg.openRole(t, RoleApp), EventStoreConfig{CursorKeyPath: f.keyPath})
		var wg sync.WaitGroup
		errCh := make(chan error, writers)
		for w := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ts := app
				if w%2 == 1 {
					ts = worker
				}
				for i := range perWriter {
					var err error
					switch i % 3 {
					case 0:
						_, err = ts.AddNote(ctx, tasks[w], "worker-a", fmt.Sprintf("n%d", i))
					case 1:
						err = ts.SetLabel(ctx, tasks[w], fmt.Sprintf("l%d", i), true)
					default:
						_, err = es.Append(ctx, store.ProtocolEvent{Kind: "run.updated", Subject: store.EventSubject{Bead: tasks[w]}})
					}
					if err != nil {
						errCh <- err
						return
					}
				}
			}()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		seen := map[int64]bool{}
		finished := false
		for !finished || len(seen) < writers*perWriter {
			select {
			case <-done:
				finished = true
			default:
			}
			resp, err := follower.Poll(ctx, store.EventPollRequest{Since: since, Limit: 7})
			if err != nil {
				t.Fatalf("follower Poll: %v", err)
			}
			for _, ev := range resp.Events {
				if seen[ev.Seq] {
					t.Fatalf("seq %d delivered twice", ev.Seq)
				}
				seen[ev.Seq] = true
			}
			since = resp.NextSince
			if finished && len(resp.Events) == 0 && len(seen) < writers*perWriter {
				t.Fatalf("follower skipped events: saw %d of %d", len(seen), writers*perWriter)
			}
		}
		close(errCh)
		for err := range errCh {
			t.Fatalf("writer: %v", err)
		}
	})

	t.Run("PruneDropsOnlyOldTaskEvents", func(t *testing.T) {
		task, err := app.Create(ctx, store.TaskCreateInput{Title: "Aged"})
		if err != nil {
			t.Fatal(err)
		}
		start := high(t)
		if _, err := app.AddNote(ctx, task.ID, "a", "old"); err != nil {
			t.Fatal(err)
		}
		oldRun, err := es.Append(ctx, store.ProtocolEvent{Kind: "run.updated", Subject: store.EventSubject{Bead: task.ID}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.events SET created_at = now() - interval '31 days' WHERE seq > $1`, start); err != nil {
			t.Fatal(err)
		}
		if _, err := app.AddNote(ctx, task.ID, "a", "recent"); err != nil {
			t.Fatal(err)
		}
		var floorBefore int64
		if err := f.admin.Pool().QueryRow(ctx, `SELECT floor_seq FROM qm_core.event_log_meta WHERE id = 1`).Scan(&floorBefore); err != nil {
			t.Fatal(err)
		}

		if _, err := f.app.Pool().Exec(ctx, `SELECT qm_core.prune_task_events(now())`); pgCode(err) != "22023" {
			t.Fatalf("a cutoff younger than a day: err = %v, want 22023", err)
		}
		if _, err := f.app.Pool().Exec(ctx, `SELECT qm_core.prune_task_events(NULL)`); pgCode(err) != "22023" {
			t.Fatalf("a NULL cutoff: err = %v, want 22023", err)
		}
		var pruned int64
		if err := f.app.Pool().QueryRow(ctx, `SELECT qm_core.prune_task_events(now() - interval '30 days')`).Scan(&pruned); err != nil {
			t.Fatalf("prune as qm_app: %v", err)
		}
		rows := taskEventRows(t, ctx, f.admin, start)
		if pruned != 1 || len(rows) != 2 || rows[0].Seq != oldRun.Seq || rows[0].Kind != "run.updated" || rows[1].Kind != "task.note_added" {
			t.Fatalf("pruned %d, kept %+v; want the old run event and the recent note", pruned, rows)
		}
		var floorAfter int64
		if err := f.admin.Pool().QueryRow(ctx, `SELECT floor_seq FROM qm_core.event_log_meta WHERE id = 1`).Scan(&floorAfter); err != nil || floorAfter != floorBefore {
			t.Fatalf("floor_seq moved from %d to %d (%v)", floorBefore, floorAfter, err)
		}
		// A reader behind the pruned rows is not told its cursor expired.
		resp, err := es.Poll(ctx, store.EventPollRequest{Since: start, Limit: 10})
		if err != nil || resp.Truncated || len(resp.Events) != 2 {
			t.Fatalf("Poll across pruned rows = %+v, %v", resp, err)
		}

		// The newest row of the log stays whatever its age: the log's
		// position is max(seq), and a reader at it must not find itself past
		// the end.
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_core.events SET created_at = now() - interval '90 days'`); err != nil {
			t.Fatal(err)
		}
		before, err := es.Bounds(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.app.Pool().QueryRow(ctx, `SELECT qm_core.prune_task_events(now() - interval '30 days')`).Scan(&pruned); err != nil || pruned == 0 {
			t.Fatalf("prune of an entirely old log = %d, %v", pruned, err)
		}
		after, err := es.Bounds(ctx)
		if err != nil || after.HighWater != before.HighWater {
			t.Fatalf("the log's position moved from %d to %d (%v)", before.HighWater, after.HighWater, err)
		}
		if resp, err := es.Poll(ctx, store.EventPollRequest{Since: before.HighWater, Limit: 10}); err != nil || resp.Truncated {
			t.Fatalf("Poll at the log's position after a prune = %+v, %v", resp, err)
		}
	})
}
