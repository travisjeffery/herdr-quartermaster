package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Optional decision deadlines ([decisions] deadline_hours, off by default).
//
// A needs_me question still open deadline_hours after it was asked is acted
// on by the ticker, once per decision, with on_timeout:
//
//   - "park" snoozes the task for another deadline_hours with a reason, so
//     the question leaves the queue until then; when it comes back it
//     waits as usual (a parked question is withdrawn and reopened by the
//     reconcile, and a deadline fires once per decision, so it is never
//     parked again in a loop);
//   - "recommend" answers the worker's recommended option as the
//     coordinator, but only when the question is routine at fire time
//     (evaluateNeedsMeGate: structured, a recommendation, not CRITICAL, not
//     RUN:, not passkey-required, no stop line by marker or by the
//     conservative text screen, no tripped breaker), through
//     answerNeedsMeBy with an AUTO note saying it fired on a deadline. A
//     stop-line question is never auto-answered and never parked out of
//     sight; it keeps waiting, visibly.
//
// Enabling "recommend" reverses, for the decisions it covers, the rule that
// a wait is a state and not a timeout (docs/design/coordinator-api.md).
//
// Deadlines run on the PostgreSQL store, where the decision ledger records
// when a decision opened and that its deadline fired; the operator can cancel
// a decision's deadline from the desk (POST /desk/decisions/<id>/deadline).

const (
	decisionTimeoutPark      = "park"
	decisionTimeoutRecommend = "recommend"
	// decisionDeadlineMaxHours bounds deadline_hours (30 days).
	decisionDeadlineMaxHours = 720
	// decisionDeadlineEach is how often the ticker looks for deadlines.
	decisionDeadlineEach = time.Minute
	// decisionDeadlineActor answers a question on a deadline.
	decisionDeadlineActor = "coordinator"
)

// DecisionsConfig is [decisions].
type DecisionsConfig struct {
	// DeadlineHours is how long a needs_me question waits before the ticker
	// acts on it; 0 (default) is no deadline.
	DeadlineHours int `toml:"deadline_hours"`
	// OnTimeout is what it does: "park" (default) or "recommend".
	OnTimeout string `toml:"on_timeout"`
	// BatchAt lists local wall-clock HH:MM times at which routine needs_me
	// questions are delivered together (decision_batch.go); empty (the
	// default) pushes each question as it is asked.
	BatchAt []string `toml:"batch_at"`
}

func (d DecisionsConfig) enabled() bool { return d.DeadlineHours > 0 }

func (d DecisionsConfig) deadline() time.Duration {
	return time.Duration(d.DeadlineHours) * time.Hour
}

func (d DecisionsConfig) onTimeout() string {
	if d.OnTimeout == "" {
		return decisionTimeoutPark
	}
	return d.OnTimeout
}

func (d DecisionsConfig) validate() error {
	if d.DeadlineHours < 0 || d.DeadlineHours > decisionDeadlineMaxHours {
		return fmt.Errorf("[decisions] deadline_hours %d must be between 0 (off) and %d", d.DeadlineHours, decisionDeadlineMaxHours)
	}
	switch d.OnTimeout {
	case "", decisionTimeoutPark, decisionTimeoutRecommend:
	default:
		return fmt.Errorf("[decisions] on_timeout %q must be %q or %q", d.OnTimeout, decisionTimeoutPark, decisionTimeoutRecommend)
	}
	return d.validateBatch() // decision_batch.go
}

// decisionDeadlineKinds are the decisions a deadline covers: needs_me
// questions that are neither CRITICAL nor a RUN: command, which stay in
// front of the operator whatever the deadline. An approval prompt holds a
// live pane and is never defaulted.
var decisionDeadlineKinds = []string{decisionKindDecide, decisionKindQuestion}

// CatchupDeadline is a decision's pending deadline, as the snapshot shows it.
type CatchupDeadline struct {
	At        time.Time `json:"at"`
	OnTimeout string    `json:"on_timeout"`
	// Default is the option the deadline would answer (recommend), when
	// the question names one.
	Default      int    `json:"default,omitempty"`
	DefaultLabel string `json:"default_label,omitempty"`
}

// dueDecision is an open decision whose deadline has passed.
type dueDecision struct {
	ID     string
	Task   string
	Kind   string
	Opened time.Time
}

// openDeadlines reads the deadline of each of ids that has one: open, not
// canceled, not yet fired for this opening.
func openDeadlines(ctx context.Context, rt *pgRuntime, ids []string, d time.Duration) (map[string]time.Time, error) {
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, opened_at FROM qm_core.decisions
		 WHERE id = ANY($1) AND state = 'open' AND kind = ANY($2)
		   AND deadline_canceled_at IS NULL
		   AND deadline_fired_at IS NULL`, ids, decisionDeadlineKinds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var opened time.Time
		if err := rows.Scan(&id, &opened); err != nil {
			return nil, err
		}
		out[id] = opened.Add(d).UTC()
	}
	return out, rows.Err()
}

// attachDecisionDeadlines puts the pending deadline on each action that has
// one. It changes nothing when deadlines are off or there is no ledger.
// A deadline fires once per decision ID: the same question asked again
// has no second deadline.
func (s *tapServer) attachDecisionDeadlines(ctx context.Context, c *Catchup) {
	dc := s.fullCfg.Decisions
	if c == nil || !dc.enabled() {
		return
	}
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return
	}
	var ids []string
	for _, a := range c.Actions {
		if a.ID != "" {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	due, err := openDeadlines(ctx, rt, ids, dc.deadline())
	if err != nil {
		return
	}
	for i := range c.Actions {
		a := &c.Actions[i]
		at, ok := due[a.ID]
		if !ok {
			continue
		}
		dl := &CatchupDeadline{At: at, OnTimeout: dc.onTimeout()}
		if dl.OnTimeout == decisionTimeoutRecommend {
			// Show a default only when the gate would take it now; a
			// question it would refuse keeps waiting, and the page says
			// nothing it would not do.
			rec, label, ok := s.deadlineDefault(*a)
			if !ok {
				continue
			}
			dl.Default, dl.DefaultLabel = rec, label
		}
		a.Deadline = dl
	}
}

// deadlineDefault is the option a recommend deadline would take on a, read
// from the live task through the same gate the firing uses.
func (s *tapServer) deadlineDefault(a CatchupAction) (int, string, bool) {
	if s.env.show == nil || a.Task == "" {
		return 0, "", false
	}
	b, err := s.env.show(a.Task)
	if err != nil || b.Status != StatusNeedsMe {
		return 0, "", false
	}
	gate, _, _ := evaluateNeedsMeGate(b)
	if gate == nil || decisionID(decisionLineage(), a.Kind, a.Task, gate.Question.Hash) != a.ID {
		return 0, "", false
	}
	label := ""
	for _, o := range gate.Question.Options {
		if o.Number == gate.Rec {
			label = o.Label
		}
	}
	return gate.Rec, label, true
}

// dueDecisions lists the open needs_me decisions whose deadline has passed.
func dueDecisions(ctx context.Context, rt *pgRuntime, d time.Duration, now time.Time) ([]dueDecision, error) {
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, task_id, kind, opened_at FROM qm_core.decisions
		 WHERE state = 'open' AND kind = ANY($1) AND task_id IS NOT NULL
		   AND deadline_canceled_at IS NULL
		   AND deadline_fired_at IS NULL
		   AND opened_at <= $2
		 ORDER BY opened_at
		 LIMIT 50`, decisionDeadlineKinds, now.Add(-d).UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueDecision
	for rows.Next() {
		var dd dueDecision
		if err := rows.Scan(&dd.ID, &dd.Task, &dd.Kind, &dd.Opened); err != nil {
			return nil, err
		}
		out = append(out, dd)
	}
	return out, rows.Err()
}

// claimDeadline takes a due deadline before acting on it, so a cancel that
// lands first wins, a cancel that lands after finds nothing to cancel, and
// two passes never both act. It reports whether this pass holds it.
func claimDeadline(ctx context.Context, rt *pgRuntime, id string, now time.Time) (bool, error) {
	tag, err := rt.appDB.Pool().Exec(ctx, `
		UPDATE qm_core.decisions SET deadline_fired_at = $2
		 WHERE id = $1 AND state = 'open' AND deadline_canceled_at IS NULL AND deadline_fired_at IS NULL`, id, now.UTC())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// releaseDeadline gives back a claim the pass could not act on (the task
// could not be read, the worker was busy), to try again next pass.
func releaseDeadline(ctx context.Context, rt *pgRuntime, id string) error {
	_, err := rt.appDB.Pool().Exec(ctx, `UPDATE qm_core.decisions SET deadline_fired_at = NULL WHERE id = $1`, id)
	return err
}

// markDeadlineFired records what a claimed deadline did.
func markDeadlineFired(ctx context.Context, rt *pgRuntime, id, outcome string) error {
	_, err := rt.appDB.Pool().Exec(ctx, `
		UPDATE qm_core.decisions SET deadline_outcome = $2 WHERE id = $1`, id, decisionBounded(sanitizeDesktopLine(outcome, 400), 500))
	return err
}

// cancelDecisionDeadline is the operator canceling one decision's deadline.
func cancelDecisionDeadline(ctx context.Context, rt *pgRuntime, id, by string, now time.Time) (bool, error) {
	tag, err := rt.appDB.Pool().Exec(ctx, `
		UPDATE qm_core.decisions SET deadline_canceled_at = $2, deadline_canceled_by = $3
		 WHERE id = $1 AND state = 'open' AND deadline_canceled_at IS NULL AND deadline_fired_at IS NULL`,
		id, now.UTC(), decisionBounded(sanitizeDesktopLine(by, 100), 128))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// deadlineEnv is what firing a deadline reads and changes.
type deadlineEnv struct {
	cfg    Config
	prompt promptEnv
	show   func(id string) (Task, error)
	snooze func(id string, entry SnoozeEntry, now time.Time) error
	logf   func(string, ...any)
}

// fireDecisionDeadline acts on one due decision and says what it did.
func fireDecisionDeadline(env deadlineEnv, dd dueDecision, lineage string, now time.Time) string {
	dc := env.cfg.Decisions
	b, err := env.show(dd.Task)
	if err != nil {
		return "" // try again next pass
	}
	if b.Status != StatusNeedsMe {
		return "skipped: the task is no longer waiting"
	}
	q, hasOptions := parseNeedsMeQuestion(b.Notes)
	hash := q.Hash
	if !hasOptions {
		if fq, ok := parseFreeTextNeedsMeQuestion(b.Notes); ok {
			hash = fq.Hash
		}
	}
	// The live question must still be the decision's: one asked anew is a
	// new decision with its own deadline.
	if hash == "" || decisionID(lineage, dd.Kind, dd.Task, hash) != dd.ID {
		return "skipped: the question changed"
	}
	if hasPendingRun(b.Notes) || (hasOptions && q.isCritical()) {
		return "skipped: a RUN: command or CRITICAL question stays with the operator"
	}
	if hasOptions {
		if stop := q.stopReason(); stop != "" {
			return "skipped: a stop line (" + stop + ") stays with the operator"
		}
	} else if fq, ok := parseFreeTextNeedsMeQuestion(b.Notes); ok && (fq.isCritical() || fq.stopReason() != "") {
		return "skipped: a stop line stays with the operator"
	}
	hours := dc.DeadlineHours
	switch dc.onTimeout() {
	case decisionTimeoutPark:
		reason := fmt.Sprintf("decision deadline: unanswered after %dh, parked for %dh", hours, hours)
		entry := SnoozeEntry{Until: now.Add(dc.deadline()), CreatedAt: now, TaskUpdated: b.UpdatedAt, Asked: asked(b), Reason: reason}
		if err := env.snooze(dd.Task, entry, now); err != nil {
			return ""
		}
		_ = appendJournal(journalRecord{At: now, Kind: journalNeedsMe, Task: dd.Task, Class: -1, Text: reason})
		return "parked until " + entry.Until.UTC().Format(time.RFC3339)
	case decisionTimeoutRecommend:
		gate, why, detail := evaluateNeedsMeGate(b)
		if gate == nil {
			return "skipped: " + strings.TrimSpace(why+" "+detail)
		}
		reason := fmt.Sprintf("fired on a decision deadline: nobody answered in %dh, so the worker's recommendation was taken ([decisions] on_timeout = %q)", hours, decisionTimeoutRecommend)
		msg, err := answerNeedsMeBy(env.prompt, dd.Task, strconv.Itoa(gate.Rec), "", gate.Question.Hash, decisionDeadlineActor, "decision deadline", reason)
		if err != nil {
			if errors.Is(err, errWorkerWorking) {
				return ""
			}
			return "skipped: " + err.Error()
		}
		return "answered " + strconv.Itoa(gate.Rec) + ": " + shortTitle(msg, 200)
	}
	return ""
}

var decisionDeadlineLast atomic.Int64

func init() {
	registerTickHook(tickHook{Name: "decisions.deadlines", Run: decisionDeadlineTickHook})
}

// decisionDeadlineTickHook acts on due deadlines, at most every minute.
func decisionDeadlineTickHook(t Ticker, p tickPass) error {
	if !t.cfg.Decisions.enabled() {
		return nil
	}
	last := decisionDeadlineLast.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < decisionDeadlineEach {
		return nil
	}
	if !decisionDeadlineLast.CompareAndSwap(last, p.Now.UnixNano()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return err
	}
	logf := func(string, ...any) {}
	if t.log != nil {
		logf = t.log.Printf
	}
	env := deadlineEnv{
		cfg:    t.cfg,
		prompt: livePromptEnv(t.cfg, t.herdr),
		show:   Tasks{}.Show,
		snooze: func(id string, entry SnoozeEntry, now time.Time) error {
			return mutateSnoozeState(now, func(st *SnoozeState) error {
				st.Tasks[id] = entry
				return nil
			})
		},
		logf: logf,
	}
	_, err = runDecisionDeadlines(ctx, rt, env, p.Now)
	return err
}

// runDecisionDeadlines fires every due deadline once and returns how many it
// acted on.
func runDecisionDeadlines(ctx context.Context, rt *pgRuntime, env deadlineEnv, now time.Time) (int, error) {
	lineage := decisionLineage()
	if lineage == "" {
		return 0, nil
	}
	due, err := dueDecisions(ctx, rt, env.cfg.Decisions.deadline(), now)
	if err != nil {
		return 0, fmt.Errorf("decision deadlines: %w", err)
	}
	n := 0
	for _, dd := range due {
		claimed, err := claimDeadline(ctx, rt, dd.ID, now)
		if err != nil {
			return n, err
		}
		if !claimed {
			continue // canceled, answered or taken since it was read
		}
		outcome := fireDecisionDeadline(env, dd, lineage, now)
		if outcome == "" {
			// Transient: try again next pass.
			if err := releaseDeadline(ctx, rt, dd.ID); err != nil {
				return n, err
			}
			continue
		}
		if err := markDeadlineFired(ctx, rt, dd.ID, outcome); err != nil {
			return n, err
		}
		if env.logf != nil {
			env.logf("decision deadline %s (%s): %s", dd.ID, dd.Task, outcome)
		}
		n++
	}
	return n, nil
}
