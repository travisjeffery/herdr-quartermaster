package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"
)

// messages.go: message.delivered is emitted with audience = m.From.Kind, not
// the recipient. Only operator-originated deliveries are prompt markers. Site
// chatter from ticks, relays by agents, and transport retries are not turns.
// Read durable message headers as well as retained delivery evidence: a busy
// unrelated task cannot push a prompt out of the index used for sorting.
func goalRetainedMessages(ctx context.Context, cards *inboxCardReader, ids []string, visible map[string]bool) ([]qmpEvent, bool, error) {
	if cards.pgErr != nil {
		return nil, false, cards.pgErr
	}
	var out []qmpEvent
	add := func(task, id string, at time.Time) {
		out = append(out, qmpEvent{Kind: qmpEventMessageDelivered, Subject: qmpSubject{Bead: task, Message: id}, At: at, Audience: []string{qmpKindOperator}})
	}
	if cards.pgEnabled {
		// Fetch only identities and clocks. Never select message text, event data,
		// a transcript, or opaque decision/authorisation material.
		rows, err := cards.pgRT.appDB.Pool().Query(ctx, `SELECT to_task_id,id,delivered_at FROM qm_core.worker_messages WHERE to_task_id=ANY($1) AND state='delivered' AND delivered_at IS NOT NULL AND message_json->'from'->>'kind'=$2 UNION ALL SELECT task_id,payload->'subject'->>'message',created_at FROM qm_core.events WHERE task_id=ANY($1) AND kind=$3 AND audiences @> ARRAY[$2]::text[] AND payload->'subject'->>'message' IS NOT NULL ORDER BY 3,1,2`, ids, qmpKindOperator, qmpEventMessageDelivered)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var task, id string
			var at time.Time
			if err := rows.Scan(&task, &id, &at); err != nil {
				return nil, false, err
			}
			add(task, id, at)
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
		bounds, err := cards.pgRT.events.Bounds(ctx)
		return out, bounds.FloorSeq > 1, err
	}
	// Legacy JSONL rotations are bounded (four archived 4MiB segments plus
	// active). Only carry matching delivery headers forward, not event payloads.
	snap, err := readEventLogSnapshot(0)
	if err != nil {
		return nil, false, err
	}
	for _, e := range snap.Events {
		if visible[e.Subject.Bead] && e.Kind == qmpEventMessageDelivered {
			e.Text = ""
			e.Data = nil
			out = append(out, e)
		}
	}
	entries, err := os.ReadDir(messagesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return out, snap.FloorSeq > 1, nil
	}
	if err != nil {
		return out, snap.FloorSeq > 1, err
	}
	var readErr error
	for _, d := range entries {
		if !d.IsDir() || checkMessageID(d.Name()) != nil {
			continue
		}
		var m struct {
			ID, State   string
			To          messageTo
			From        *struct{ Kind string }
			DeliveredAt time.Time `json:"delivered_at"`
		}
		f, err := os.Open(messagePath(d.Name()))
		if err != nil {
			readErr = err
			continue
		}
		err = json.NewDecoder(f).Decode(&m)
		f.Close()
		if err != nil {
			readErr = err
			continue
		}
		if m.ID == d.Name() && visible[m.To.Bead] && m.From != nil && m.From.Kind == qmpKindOperator && m.State == messageDelivered {
			add(m.To.Bead, m.ID, m.DeliveredAt)
		}
	}
	return out, snap.FloorSeq > 1, readErr
}
