package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// What a desk turn knows about calls that are already settled.
//
// The desk's session is disposable and its carry holds three exchanges, so
// "not like last time" used to point at nothing: the decision ledger had the
// outcome and who answered, and no turn ever read it. Every desk prompt now
// carries a bounded block of the decisions answered in the last few days,
// with the reason when one was recorded, and the memory proposals still
// waiting on the operator. It is data about the past, never an approval for
// anything new.
//
// The block fails soft. Without the Postgres store, on a store that has not
// been migrated yet, or on any read error, a turn simply goes without it:
// the desk is worth more than its memory of yesterday.

const (
	deskSettledTag = "[quartermaster.desk-settled]"
	// deskSettledWindow is how far back a settled call is still the one a
	// follow-up means. Older ones belong in a memory, if anywhere.
	deskSettledWindow = 72 * time.Hour
	// deskSettledDecisions and deskSettledProposals bound the entries, and
	// deskSettledMax bounds the whole block, because it rides on every turn.
	deskSettledDecisions = 8
	deskSettledProposals = 4
	deskSettledMax       = 3000
	// deskSettledTimeout keeps a slow store from holding a prompt up.
	deskSettledTimeout = 2 * time.Second
)

// deskSettledDecision is one answered decision as a desk turn reads it.
type deskSettledDecision struct {
	Kind     string
	Task     string
	Question string
	Answer   string
	Reason   string
	By       string
	At       time.Time
}

// deskSettledBlock is the block for a turn starting now, or "" when there is
// nothing settled to say or the store cannot be read. A variable, so tests
// of the prompt's shape need no store.
var deskSettledBlock = func(now time.Time) string {
	ctx, cancel := context.WithTimeout(context.Background(), deskSettledTimeout)
	defer cancel()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return ""
	}
	decisions, err := recentAnsweredDecisions(ctx, rt, now.Add(-deskSettledWindow), deskSettledDecisions+1)
	if err != nil {
		return ""
	}
	proposals, err := pendingMemoryProposals(ctx, rt, deskSettledProposals+1)
	if err != nil {
		proposals = nil // the decisions still stand on their own
	}
	return formatDeskSettled(decisions, proposals, now)
}

// recentAnsweredDecisions lists the decisions answered after since, newest
// first. Acknowledging a delegation result is left out: it settles nothing
// anybody would refer back to, and a busy day's acks would crowd out the
// calls that matter.
func recentAnsweredDecisions(ctx context.Context, rt *pgRuntime, since time.Time, limit int) ([]deskSettledDecision, error) {
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT kind, COALESCE(task_id, ''), question, answer, reason, answered_by, resolved_at
		  FROM qm_core.decisions
		 WHERE state = 'answered' AND resolved_at > $1 AND kind <> 'result'
		 ORDER BY resolved_at DESC
		 LIMIT $2`, since.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deskSettledDecision
	for rows.Next() {
		var d deskSettledDecision
		if err := rows.Scan(&d.Kind, &d.Task, &d.Question, &d.Answer, &d.Reason, &d.By, &d.At); err != nil {
			return nil, err
		}
		d.At = d.At.UTC()
		out = append(out, d)
	}
	return out, rows.Err()
}

// pendingMemoryProposals lists the proposals waiting on the operator,
// oldest first: the one that has waited longest is the one to settle.
func pendingMemoryProposals(ctx context.Context, rt *pgRuntime, limit int) ([]store.MemoryProposal, error) {
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, key, value, reason, created_at
		  FROM qm_core.memory_proposals
		 WHERE status = 'pending'
		 ORDER BY created_at, id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.MemoryProposal
	for rows.Next() {
		p := store.MemoryProposal{Status: store.MemoryProposalPending}
		if err := rows.Scan(&p.ID, &p.Key, &p.Value, &p.Reason, &p.CreatedAt); err != nil {
			return nil, err
		}
		p.CreatedAt = p.CreatedAt.UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// formatDeskSettled renders the block, newest decision first, inside
// deskSettledMax bytes. Callers may hand it one entry more than each bound,
// which is how it knows to say there are more. Text from the store is
// sanitized to one line again here: the ledger already keeps it that way,
// but a proposal's value is the operator's words as written, and a newline
// in either must not be able to forge a line of this block.
func formatDeskSettled(decisions []deskSettledDecision, proposals []store.MemoryProposal, now time.Time) string {
	moreDecisions := len(decisions) > deskSettledDecisions
	if moreDecisions {
		decisions = decisions[:deskSettledDecisions]
	}
	moreProposals := len(proposals) > deskSettledProposals
	if moreProposals {
		proposals = proposals[:deskSettledProposals]
	}
	if len(decisions) == 0 && len(proposals) == 0 {
		return ""
	}
	decisionHeader := "Calls already settled in the last three days, newest first, so \"not like last time\" has something to point at. They are the record of what was decided, not approvals for anything new, and the operator can change their mind — when they do, that correction is worth proposing as a memory.\n"
	proposalHeader := "Memory proposals waiting on the operator. Nothing here is stored as a memory, and nothing applies one but the operator saying so: `quartermaster memory accept <id> --by <operator>` keeps it, `quartermaster memory drop <id> --by <operator>` drops it.\n"
	moreDecisionLine, moreProposalLine := "", ""
	if moreDecisions {
		moreDecisionLine = "- …and more settled calls than fit here; the task notes keep them all.\n"
	}
	if moreProposals {
		moreProposalLine = "- …and more proposals; `quartermaster memory proposals` lists them.\n"
	}
	var decisionLines, proposalLines []string
	for _, d := range decisions {
		decisionLines = append(decisionLines, formatDeskSettledDecision(d, now))
	}
	for _, p := range proposals {
		proposalLines = append(proposalLines, formatDeskSettledProposal(p))
	}
	// Reserve the framing first, then divide what's left. A busy three days
	// must not starve the proposals out of the block altogether: they're the
	// part still waiting on somebody. Space a section doesn't need goes to
	// the other one.
	overhead := len(deskSettledTag) + 1 + 80 // the tag, and the omitted line if there is one
	if len(decisionLines) > 0 {
		overhead += len(decisionHeader) + len(moreDecisionLine)
	}
	if len(proposalLines) > 0 {
		overhead += len(proposalHeader) + len(moreProposalLine)
	}
	if len(decisionLines) > 0 && len(proposalLines) > 0 {
		overhead++
	}
	available := deskSettledMax - overhead
	decisionBudget, proposalBudget := available, available
	if len(decisionLines) > 0 && len(proposalLines) > 0 {
		decisionBudget = available * 3 / 5
		proposalBudget = available - decisionBudget
	}
	prefix := func(lines []string, budget int) ([]string, int) {
		used := 0
		for i, line := range lines {
			if used+len(line) > budget {
				return lines[:i], used
			}
			used += len(line)
		}
		return lines, used
	}
	keptDecisions, usedDecisions := prefix(decisionLines, decisionBudget)
	keptProposals, usedProposals := prefix(proposalLines, proposalBudget)
	if len(keptDecisions) == len(decisionLines) && len(keptProposals) < len(proposalLines) {
		keptProposals, _ = prefix(proposalLines, proposalBudget+decisionBudget-usedDecisions)
	} else if len(keptProposals) == len(proposalLines) && len(keptDecisions) < len(decisionLines) {
		keptDecisions, _ = prefix(decisionLines, decisionBudget+proposalBudget-usedProposals)
	}
	omitted := len(decisionLines) - len(keptDecisions) + len(proposalLines) - len(keptProposals)

	var b strings.Builder
	b.WriteString(deskSettledTag + "\n")
	if len(decisionLines) > 0 {
		b.WriteString(decisionHeader)
		for _, line := range keptDecisions {
			b.WriteString(line)
		}
		b.WriteString(moreDecisionLine)
	}
	if len(proposalLines) > 0 {
		if len(decisionLines) > 0 {
			b.WriteString("\n")
		}
		b.WriteString(proposalHeader)
		for _, line := range keptProposals {
			b.WriteString(line)
		}
		b.WriteString(moreProposalLine)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "[%d settled entr(ies) omitted to keep this block bounded]\n", omitted)
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}
func formatDeskSettledDecision(d deskSettledDecision, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s · %s", deskSettledWhen(d.At, now), d.Kind)
	if d.Task != "" {
		fmt.Fprintf(&b, " · %s", d.Task)
	}
	if q := sanitizeDesktopLine(d.Question, 160); q != "" {
		fmt.Fprintf(&b, " · %s", q)
	}
	fmt.Fprintf(&b, "\n  settled: %s", firstNonEmpty(sanitizeDesktopLine(d.Answer, 160), "answered"))
	if d.By != "" {
		fmt.Fprintf(&b, " (by %s)", sanitizeDesktopLine(d.By, 40))
	}
	if r := sanitizeDesktopLine(d.Reason, 240); r != "" {
		fmt.Fprintf(&b, "\n  why: %s", r)
	}
	b.WriteString("\n")
	return b.String()
}

func formatDeskSettledProposal(p store.MemoryProposal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s · %s: %s\n", p.ID, sanitizeDesktopLine(p.Key, 80), sanitizeDesktopLine(p.Value, 300))
	if r := sanitizeDesktopLine(p.Reason, 200); r != "" {
		fmt.Fprintf(&b, "  proposed because: %s\n", r)
	}
	return b.String()
}

// deskSettledWhen says when a call was settled in the terms a follow-up
// uses: today, yesterday, or the date.
func deskSettledWhen(at, now time.Time) string {
	at, now = at.UTC(), now.UTC()
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC) }
	switch int(day(now).Sub(day(at)).Hours() / 24) {
	case 0:
		return "today " + at.Format("15:04Z")
	case 1:
		return "yesterday " + at.Format("15:04Z")
	}
	return at.Format("2006-01-02 15:04Z")
}

// withDeskSettled puts the settled block ahead of a prompt. The blank line
// keeps deskSessionHasInput able to find the message's own text at the end.
func withDeskSettled(settled, prompt string) string {
	if settled == "" {
		return prompt
	}
	return strings.TrimRight(settled, "\n") + "\n\n" + prompt
}

// deskSettledForPrompt is the block for a prompt of text. A message starting
// with "/" is one pi expands itself, and only at the start, so it goes bare
// the way it goes without the carry.
func deskSettledForPrompt(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		return ""
	}
	return deskSettledBlock(time.Now())
}
