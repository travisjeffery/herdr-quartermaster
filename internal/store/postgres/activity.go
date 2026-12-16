package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// ChannelActivity is the LISTEN channel the activity_events insert trigger
// notifies (a wakeup only; readers re-query).
const ChannelActivity = "qm_activity"

// Compile-time check that *ActivityStore implements store.ActivityStore.
var _ store.ActivityStore = (*ActivityStore)(nil)

// ActivityStore persists the harness activity feed in qm_core.activity_events.
type ActivityStore struct {
	opxBase
}

// NewActivityStore returns the Postgres ActivityStore over db.
func NewActivityStore(db *DB, opts OperationalOptions) *ActivityStore {
	return &ActivityStore{opxBase: opxNewBase(db, opts)}
}

func (a *ActivityStore) Append(ctx context.Context, ev store.ActivityEvent) (store.ActivityEvent, error) {
	if err := ctx.Err(); err != nil {
		return store.ActivityEvent{}, err
	}
	if err := a.checkWritable(); err != nil {
		return store.ActivityEvent{}, err
	}
	if ev.At.IsZero() {
		ev.At = a.now()
	}
	ev, err := store.NormalizeActivityEvent(ev)
	if err != nil {
		return store.ActivityEvent{}, err
	}
	ev.At = opxTime(ev.At)
	pool, err := a.pool()
	if err != nil {
		return store.ActivityEvent{}, err
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO qm_core.activity_events (at, task_id, pane, session_id, harness, kind, tool, summary, cwd)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id`,
		ev.At, opxNullText(ev.Task), opxNullText(ev.Pane), ev.SessionID, ev.Harness, ev.Kind,
		opxNullText(ev.Tool), ev.Summary, ev.Cwd).Scan(&ev.ID)
	if err != nil {
		return store.ActivityEvent{}, opxMapErr(err)
	}
	return ev, nil
}

const activityColumns = `id, at, COALESCE(task_id, ''), COALESCE(pane, ''), session_id, harness, kind, COALESCE(tool, ''), summary, cwd`

func scanActivity(rows pgx.Rows) ([]store.ActivityEvent, error) {
	defer rows.Close()
	var out []store.ActivityEvent
	for rows.Next() {
		var ev store.ActivityEvent
		if err := rows.Scan(&ev.ID, &ev.At, &ev.Task, &ev.Pane, &ev.SessionID, &ev.Harness, &ev.Kind, &ev.Tool, &ev.Summary, &ev.Cwd); err != nil {
			return nil, opxMapErr(err)
		}
		ev.At = ev.At.UTC()
		out = append(out, ev)
	}
	return out, opxMapErr(rows.Err())
}

func (a *ActivityStore) List(ctx context.Context, filter store.ActivityFilter) ([]store.ActivityEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pool, err := a.pool()
	if err != nil {
		return nil, err
	}
	var limit *int
	if filter.Limit > 0 {
		limit = &filter.Limit
	}
	rows, err := pool.Query(ctx, `
		SELECT `+activityColumns+` FROM (
			SELECT * FROM qm_core.activity_events
			WHERE ($1::timestamptz IS NULL OR at >= $1)
			  AND ($2 = '' OR task_id = $2)
			ORDER BY id DESC
			LIMIT $3
		) t ORDER BY id`,
		opxNullTime(filter.Since), filter.Task, limit)
	if err != nil {
		return nil, opxMapErr(err)
	}
	return scanActivity(rows)
}

func (a *ActivityStore) Tail(ctx context.Context, since time.Time, perSession int) ([]store.ActivityEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if perSession <= 0 {
		perSession = 1
	}
	pool, err := a.pool()
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `
		SELECT `+activityColumns+` FROM (
			SELECT *, row_number() OVER (PARTITION BY session_id, harness ORDER BY id DESC) AS rn
			FROM qm_core.activity_events
			WHERE ($1::timestamptz IS NULL OR at >= $1)
		) t WHERE rn <= $2 ORDER BY id`,
		opxNullTime(since), perSession)
	if err != nil {
		return nil, opxMapErr(err)
	}
	return scanActivity(rows)
}

func (a *ActivityStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := a.checkWritable(); err != nil {
		return 0, err
	}
	pool, err := a.pool()
	if err != nil {
		return 0, err
	}
	tag, err := pool.Exec(ctx, `DELETE FROM qm_core.activity_events WHERE at < $1`, opxTime(before))
	if err != nil {
		return 0, opxMapErr(err)
	}
	return tag.RowsAffected(), nil
}
