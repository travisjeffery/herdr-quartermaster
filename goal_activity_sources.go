package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Loaded at most once per authenticated Desk snapshot; /desk.json doesn't pay
// for timeline construction. All joins start from the same visible task set.
type goalSources struct {
	beads       []Bead
	cards       *inboxCardReader
	delegations []Delegation
	notices     []DeskEventItem
	operator    []goalNotice
	noticeError bool
	once        sync.Once
	history     map[string][]goalMark
	warnings    []string
}

func (src *goalSources) prepare(snap inboxSnapshot) {
	src.once.Do(func() {
		h := map[string][]goalMark{}
		src.history = h
		visible := map[string]bool{}
		byID := map[string]Bead{}
		var ids []string
		for _, b := range src.beads {
			if isValidDeskTaskID(b.ID) && !visible[b.ID] {
				visible[b.ID] = true
				byID[b.ID] = b
				ids = append(ids, b.ID)
			}
		}
		if len(ids) == 0 {
			return
		}
		cards := src.cards
		if cards == nil {
			cards = newInboxCardReader(context.Background())
		}
		deliveries, trimmed, err := goalRetainedMessages(context.Background(), cards, ids, visible)
		goalPromptMarks(deliveries, visible, h)
		if err != nil {
			src.warnings = append(src.warnings, "Operator delivery history unavailable or incomplete.")
		}
		if trimmed {
			src.warnings = append(src.warnings, "Older protocol records were trimmed. Retained task-addressed deliveries are still shown.")
		}
		if err := readGoalMilestones(context.Background(), cards, ids, h); err != nil {
			src.warnings = append(src.warnings, "Milestone history unavailable or incomplete.")
		}
		if src.noticeError {
			src.warnings = append(src.warnings, "Pending Desk notices unavailable.")
		}
		// An archived, superseded or answered notice must not revive a question.
		current := map[string]Bead{}
		for _, q := range slices.Concat(snap.Questions, snap.ParkedQuestions) {
			if b, ok := byID[q.Bead]; ok {
				current[b.ID] = b
			}
		}
		prompts := map[string]string{}
		for _, p := range snap.Prompts {
			prompts[p.Bead] = p.Hash
		}
		var notices []DeskEventItem
		for _, n := range src.notices {
			if n.Clears != nil && n.Clears.Kind == "prompt" {
				if n.ExpectHash == "" || prompts[n.Bead] != n.ExpectHash {
					continue
				}
				if b, ok := byID[n.Bead]; ok {
					current[b.ID] = b
				}
			}
			notices = append(notices, n)
		}
		goalDecisionMarks(current, notices, cards, h)
		shown := slices.Clone(snap.Delegations)
		known := map[string]bool{}
		for _, d := range shown {
			known[d.ID] = true
		}
		for _, d := range src.delegations {
			if visible[d.Bead] && !known[d.ID] {
				shown = append(shown, inboxDelegation{ID: d.ID, Bead: d.Bead, Goal: "Retained task-linked request · " + d.ID, CreatedAt: d.CreatedAt, FinishedAt: d.FinishedAt, Terminal: d.Terminal, Canceled: d.Canceled, State: d.State})
			}
		}
		goalDelegationMarks(visible, shown, h)
	})
}

func goalMilestone(id, key, phase, summary string, at time.Time) goalMark {
	label := goalSnippet(phase)
	msg := goalSnippet(summary)
	if msg == "" {
		msg = label
	}
	if label != "" {
		label = "Milestone · " + label
	} else {
		label = "Milestone"
	}
	return goalMark{"milestone", id + ":" + key, label, msg, at}
}

func readGoalMilestones(ctx context.Context, cards *inboxCardReader, ids []string, h map[string][]goalMark) error {
	if cards.pgErr != nil {
		return cards.pgErr
	}
	if cards.pgEnabled {
		// One visibility-constrained read, not a query per task. Omit evidence
		// blobs and use the actual primary key rather than a content hash.
		rows, err := cards.pgRT.appDB.Pool().Query(ctx, `SELECT task_id, id, phase, summary, at FROM qm_core.task_milestones WHERE task_id = ANY($1) AND version IN (0,1) AND phase <> '' ORDER BY task_id,id`, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, phase, summary string
			var pk int64
			var at time.Time
			if err := rows.Scan(&id, &pk, &phase, &summary, &at); err != nil {
				return err
			}
			h[id] = append(h[id], goalMilestone(id, fmt.Sprintf("%020d", pk), phase, summary, at))
		}
		return rows.Err()
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		for i, m := range cards.loadMilestones(id, 0) {
			at, _ := time.Parse(time.RFC3339Nano, m.At)
			h[id] = append(h[id], goalMilestone(id, fmt.Sprintf("%020d", i), m.Phase, m.Summary, at))
		}
	}
	return nil
}

// The immutable goal and terminal response are an explicitly task-linked
// exchange. Result Beads are references, NOT recipients of the request.
func goalDelegationMarks(visible map[string]bool, shown []inboxDelegation, h map[string][]goalMark) {
	seen := map[string]bool{}
	for _, d := range shown {
		if !visible[d.Bead] || validDelegationID(d.ID) != nil || seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		if msg := goalSnippet(d.Goal); msg != "" {
			h[d.Bead] = append(h[d.Bead], goalMark{"prompt", d.ID, "Prompt", "Delegated goal · " + msg, d.CreatedAt})
		}
		if !d.Terminal || d.Canceled || d.FinishedAt == nil {
			continue
		}
		msg := "Terminal delegation response · " + d.State
		// A result can be amended later. Don't back-date amended prose.
		if d.UpdatedAt.Equal(*d.FinishedAt) && d.Summary != "" {
			msg += " · " + goalSnippet(d.Summary)
		}
		h[d.Bead] = append(h[d.Bead], goalMark{"reply", d.ID, "Reply", msg, *d.FinishedAt})
	}
}

func goalDecisionMarks(tasks map[string]Bead, notices []DeskEventItem, cards *inboxCardReader, h map[string][]goalMark) {
	seen := map[[2]string]bool{}
	hasQuestion := map[string]bool{}
	for _, e := range notices {
		b, ok := tasks[e.Bead]
		if !ok || b.Status == StatusClosed || e.Kind != DeskDecisionNeeded || e.Clears == nil || e.Clears.Bead != b.ID || e.File == "" {
			continue
		}
		switch e.Clears.Kind {
		case "needs_me":
			if b.Status != StatusNeedsMe || e.Clears.Key != asked(b) {
				continue
			}
			hasQuestion[b.ID] = true
		case "prompt", "agent_blocked": // The active Desk notice, not a transcript or a capability.
		default:
			continue
		}
		key := [2]string{b.ID, e.File}
		if seen[key] {
			continue
		}
		seen[key] = true
		msg := goalSnippet(e.Question)
		if msg == "" {
			msg = "See Attention needed for this pending Desk notice."
		}
		h[b.ID] = append(h[b.ID], goalMark{"decision", e.File, "Decision", msg, e.At})
	}
	for _, b := range tasks {
		if b.Status != StatusNeedsMe || hasQuestion[b.ID] {
			continue
		}
		msg := activeQuestionText(b.Notes)
		if msg == "" {
			continue
		}
		key := asked(b)
		var at time.Time
		q, structured := parseNeedsMeQuestion(b.Notes)
		if pendingCommand(b.Notes) != "" {
			msg = "Operator command requested. See Attention needed for details."
		} else if structured {
			msg = q.Summary()
			// A card from a previous instance is not the clock for this one.
			if c, ok := cards.loadQuestionCard(b.ID); ok && c.Hash != "" && c.Hash == q.Hash {
				at, _ = time.Parse(time.RFC3339Nano, c.CreatedAt)
				msg = c.Question
			}
		}
		h[b.ID] = append(h[b.ID], goalMark{"decision", "question:" + key, "Decision", goalSnippet(msg), at})
	}
}
