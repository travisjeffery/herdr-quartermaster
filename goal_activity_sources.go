package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	blockerOnce sync.Once
	blockers    map[string]string
	once        sync.Once
	history     map[string][]goalMark
	warnings    []string
}

// Other Activity filters need the Attention indicator without loading history.
func (src *goalSources) dependencyBlockers() map[string]string {
	src.blockerOnce.Do(func() { src.blockers = goalDependencyBlockers(src.beads) })
	return src.blockers
}

func (src *goalSources) prepare(snap inboxSnapshot) {
	src.once.Do(func() {
		h := map[string][]goalMark{}
		src.history = h
		visible := map[string]bool{}
		byID := map[string]Bead{}
		var ids []string
		for _, b := range src.beads {
			if b.ID != "" && !visible[b.ID] {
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
		goalDecisionMarks(byID, snap, src.notices, cards, h)
		goalPlanMarks(byID, snap.Plans, h)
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
	return goalMark{"milestone", id + ":" + key, label, msg, at, nil}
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
			h[d.Bead] = append(h[d.Bead], goalMark{"prompt", d.ID, "Prompt", "Delegated goal · " + msg, d.CreatedAt, nil})
		}
		if !d.Terminal || d.Canceled || d.FinishedAt == nil {
			continue
		}
		msg := "Terminal delegation response · " + d.State
		// A result can be amended later. Don't back-date amended prose.
		if d.UpdatedAt.Equal(*d.FinishedAt) && d.Summary != "" {
			msg += " · " + goalSnippet(d.Summary)
		}
		h[d.Bead] = append(h[d.Bead], goalMark{"reply", d.ID, "Reply", msg, *d.FinishedAt, nil})
	}
}

// Match operator waits to active cards, or to a still-blocked worker for an
// unreadable prompt. Neither needs_me nor a retained notice alone proves a wait.
func goalDecisionMarks(tasks map[string]Bead, snap inboxSnapshot, notices []DeskEventItem, cards *inboxCardReader, h map[string][]goalMark) {
	questions := map[string]inboxQuestion{}
	for _, q := range snap.Questions {
		questions[q.Bead] = q
	}
	prompts := map[string]inboxPrompt{}
	for _, p := range snap.Prompts {
		prompts[p.Bead] = p
	}
	blocked := map[string]bool{}
	for _, w := range snap.Fleet {
		blocked[w.Bead] = w.AgentStatus == "blocked"
	}
	seen := map[[2]string]bool{}
	hasQuestion := map[string]bool{}
	hasPrompt := map[string]bool{}
	for _, e := range notices {
		b, ok := tasks[e.Bead]
		if !ok || b.Status == StatusClosed || e.Kind != DeskDecisionNeeded || e.Clears == nil || e.Clears.Bead != b.ID || e.File == "" {
			continue
		}
		var review *goalDecisionReview
		switch e.Clears.Kind {
		case "needs_me":
			if _, active := questions[b.ID]; !active || b.Status != StatusNeedsMe || e.Clears.Key != asked(b) {
				continue
			}
			if rev := questions[b.ID].ReviewRevision; rev != "" && rev != e.ExpectHash {
				continue
			}
			review = goalQuestionReview(b, questions[b.ID])
			hasQuestion[b.ID] = true
		case "prompt":
			if p, active := prompts[b.ID]; !active || e.ExpectHash == "" || p.Hash != e.ExpectHash {
				continue
			}
			hasPrompt[b.ID] = true
		case "agent_blocked":
			if _, readable := prompts[b.ID]; !blocked[b.ID] || readable {
				continue
			}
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
		h[b.ID] = append(h[b.ID], goalMark{"decision", e.File, "Decision", msg, e.At, review})
	}
	for id, q := range questions {
		b, ok := tasks[id]
		if !ok || b.Status != StatusNeedsMe || hasQuestion[id] {
			continue
		}
		h[id] = append(h[id], goalQuestionMark(b, q, cards))
	}
	for id, p := range prompts {
		b, ok := tasks[id]
		if !ok || b.Status == StatusClosed || hasPrompt[id] {
			continue
		}
		msg := goalSnippet(p.Summary)
		if msg == "" {
			msg = "Approval prompt waiting for an operator."
		}
		h[id] = append(h[id], goalMark{"decision", "prompt:" + p.Hash, "Decision", msg, time.Time{}, nil})
	}
}

// The snapshot already selects pending checked plans. Use their explicit
// task and full digest, never a short display digest, step text or URL. A
// repeated observation of the same plan keeps its latest recorded event.
func goalPlanMarks(tasks map[string]Bead, plans []inboxPlan, h map[string][]goalMark) {
	pending := map[[2]string]inboxPlan{}
	for _, p := range plans {
		b, visible := tasks[p.Bead]
		if !visible || b.Status == StatusClosed || p.Bead == "" || p.Digest == "" {
			continue
		}
		key := [2]string{p.Bead, p.Digest}
		if prev, ok := pending[key]; !ok || p.UpdatedAt.After(prev.UpdatedAt) {
			pending[key] = p
		}
	}
	for _, p := range pending {
		context := "Pending checked plan " + short(p.Digest)
		if p.Why != "" {
			context += " · " + p.Why
		}
		review := &goalDecisionReview{Kind: "plan"}
		if storeSHA256HexRE.MatchString(p.Digest) {
			review.Revision = p.Digest
		}
		h[p.Bead] = append(h[p.Bead], goalMark{"decision", "plan:" + p.Digest, "Plan decision", goalSnippet(context), p.UpdatedAt, review})
	}
}

func goalQuestionReview(b Bead, q inboxQuestion) *goalDecisionReview {
	if q.Kind == "run" {
		return &goalDecisionReview{Kind: "run"}
	}
	if q.Parked || !q.Tappable || q.FreeText == nil || q.Bead == layer2Target || !isValidDeskTaskID(q.Bead) || !strings.HasPrefix(q.ReviewRevision, tapPasskeyHashPrefix) || !storeSHA256HexRE.MatchString(strings.TrimPrefix(q.ReviewRevision, tapPasskeyHashPrefix)) {
		return nil
	}
	canonical, ok := parseTappableNeedsMeQuestion(b.Notes)
	if !ok || b.ID != q.Bead || b.Status != StatusNeedsMe || canonical.Hash != q.ReviewRevision {
		return nil
	}
	return &goalDecisionReview{"marked-question", q.ReviewRevision}
}

func goalQuestionMark(b Bead, live inboxQuestion, cards *inboxCardReader) goalMark {
	msg := live.Question
	var at time.Time
	if live.Kind == "run" || pendingCommand(b.Notes) != "" {
		msg = "Operator command requested. See Attention needed for details."
	} else if q, structured := parseNeedsMeQuestion(b.Notes); structured {
		msg = q.Summary()
		if c, ok := cards.loadQuestionCard(b.ID); ok && c.Hash != "" && c.Hash == q.Hash {
			at, _ = time.Parse(time.RFC3339Nano, c.CreatedAt)
			msg = c.Question
		}
	}
	if msg == "" {
		msg = "Waiting for an operator decision"
	}
	return goalMark{"decision", "question:" + asked(b), "Decision", goalSnippet(msg), at, goalQuestionReview(b, live)}
}
