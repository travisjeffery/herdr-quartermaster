package main

import (
	"context"
)

// The file feed already has bounded retention. PostgreSQL's generic legacy
// feed reader reconstructs a feed from the entire retained protocol log; do
// not do that on a browser timer. Project only headers from the same last 500
// device notifications, in the same statement/snapshot. No event bodies,
// prompts, summaries, evidence, or global sequence numbers go on the wire.
// Items stored before B2 name the task under the old key, so the projection
// reads either.
func taskUpdatesFeed(ctx context.Context, base *cachedInboxBase) (notifyFeedFile, error) {
	cards := base.cards
	if cards == nil || (!cards.pgEnabled && cards.pgErr == nil) {
		return loadNotifyFeed()
	}
	if cards.pgErr != nil {
		return notifyFeedFile{}, cards.pgErr
	}
	kinds := make([]string, 0, len(notifyKnownEvents)+len(notifyFeedOnlyEvents))
	for _, set := range []map[string]bool{notifyKnownEvents, notifyFeedOnlyEvents} {
		for kind := range set {
			kinds = append(kinds, "notify."+kind)
		}
	}
	ids := make([]string, 0, len(base.tasks))
	for _, b := range base.tasks {
		if isValidDeskTaskID(b.ID) {
			ids = append(ids, b.ID)
		}
	}
	rows, err := cards.pgRT.appDB.Pool().Query(ctx, `
		SELECT n.seq, n.env->>'at', n.env->>'event', coalesce(i->>'task', i->>'bead'), i->>'reason'
		FROM (SELECT seq, payload->'data' AS env FROM qm_core.events
		      WHERE audiences @> ARRAY['device']::text[] AND kind=ANY($1)
		      ORDER BY seq DESC LIMIT $2) n
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(n.env->'items')='array'
		      THEN n.env->'items' ELSE '[]'::jsonb END) i
		WHERE coalesce(i->>'task', i->>'bead')=ANY($3) AND i->>'reason' IS NOT NULL
		      AND n.env->>'at' IS NOT NULL AND n.env->>'event' IS NOT NULL
		ORDER BY n.seq`, kinds, notifyFeedMaxEvents, ids)
	if err != nil {
		return notifyFeedFile{}, err
	}
	defer rows.Close()
	var f notifyFeedFile
	for rows.Next() {
		var ev NotifyFeedEvent
		var i NotifyItem
		if err := rows.Scan(&ev.Seq, &ev.At, &ev.Event, &i.Task, &i.Reason); err != nil {
			return notifyFeedFile{}, err
		}
		ev.Items = []NotifyItem{i}
		f.Events = append(f.Events, ev)
	}
	return f, rows.Err()
}
