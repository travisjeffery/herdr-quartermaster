package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Decisions: one record per call waiting on the operator.
//
// Ten kinds of wait reach the operator (an approval prompt, the four shapes
// of a needs_me question, a plan to approve, a distill proposal, a pull
// request ready to merge, a delegation result to acknowledge). Each has its
// own source of truth, and they are only ever merged for display, in the
// catch-up's Actions. A decision is that merged item given an identity:
//
//   - a stable ID, derived from the installation, the kind, the task and the
//     subject, so the snapshot can name a decision before any row exists and
//     the same decision has the same ID wherever it is computed;
//   - on the Postgres store, a row in qm_core.decisions that says when it was
//     opened and what came of it: answered (by whom, how), or withdrawn when
//     it went away without an answer.
//
// The set of open decisions has one producer, the snapshot's catch-up
// actions (enrichCatchupBacklog), used by the web server for the page and by
// the ticker to reconcile the table. The ticker is the single driver of
// opened and withdrawn; each answer path records answered through
// recordDecisionAnswered. On the file store there is no ledger: IDs are the
// same, and nothing is recorded.

// Decision kinds are the catch-up action kinds.
const (
	decisionKindPrompt   = "prompt"
	decisionKindPlan     = "plan"
	decisionKindCritical = "critical"
	decisionKindDecide   = "decide"
	decisionKindProposal = "proposal"
	decisionKindRun      = "run"
	decisionKindQuestion = "question"
	decisionKindMerge    = "merge"
	decisionKindResult   = "result"
)

// Decision states.
const (
	decisionOpen      = "open"
	decisionAnswered  = "answered"
	decisionWithdrawn = "withdrawn"
)

// decisionRecordTimeout bounds how long an answer path waits on the ledger.
// It runs before the worker is prompted, so a slow store must not hold the
// prompt up for long; a missed record costs only the ledger row.
const decisionRecordTimeout = time.Second

// decisionQuestionMax bounds the question text kept on a decision row.
const decisionQuestionMax = 500

// decisionID is the stable ID of the decision of kind about task and subject.
//
// A needs_me question and an approval prompt keep the derivation /v1/decisions
// and `board --decision` have always used (legacyDecisionID over the task and
// the question or prompt hash), so their IDs do not change. The other kinds
// are identified by their subject alone (a plan digest, a proposal ID, a
// delegation ID, a pull request URL and head), which is what every path that
// answers one has in hand. It is "" when there is no lineage or no subject to
// derive it from.
func decisionID(lineage, kind, task, subject string) string {
	if lineage == "" || subject == "" {
		return ""
	}
	switch kind {
	case decisionKindDecide, decisionKindCritical, decisionKindQuestion, decisionKindRun:
		if task == "" {
			return ""
		}
		return legacyDecisionID(lineage, "question", task, subject)
	case decisionKindPrompt:
		if task == "" {
			return ""
		}
		return legacyDecisionID(lineage, "approval_prompt", task, subject)
	case decisionKindPlan, decisionKindProposal, decisionKindMerge, decisionKindResult:
		return legacyDecisionID(lineage, kind, "", subject)
	}
	return ""
}

// mergeDecisionSubject is what identifies a ready-to-merge decision: the pull
// request at one head. A new push is a new decision.
func mergeDecisionSubject(prURL, headSHA string) string {
	if prURL == "" {
		return ""
	}
	return prURL + "@" + headSHA
}

var (
	decisionLineageMu    sync.Mutex
	decisionLineageCache = map[string]string{}
)

// decisionLineage is this installation's lineage, the first input of every
// decision ID, or "" when it cannot be read. It is resolved once per state
// directory.
func decisionLineage() string {
	dir := stateDir()
	decisionLineageMu.Lock()
	defer decisionLineageMu.Unlock()
	if lin, ok := decisionLineageCache[dir]; ok {
		return lin
	}
	lin, err := WorkInstallationLineage(dir)
	if err != nil || lin == "" {
		return ""
	}
	decisionLineageCache[dir] = lin
	return lin
}

// openDecision is one decision the snapshot shows as waiting.
type openDecision struct {
	ID       string
	Kind     string
	Task     string
	Subject  string
	Class    int
	Question string
}

// openDecisionsOf lists the decisions in a catch-up's actions that have an
// ID. It is the one reading of "what is open" the reconcile uses.
func openDecisionsOf(c *Catchup) []openDecision {
	if c == nil {
		return nil
	}
	out := make([]openDecision, 0, len(c.Actions))
	seen := map[string]bool{}
	for _, a := range c.Actions {
		if a.ID == "" || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		out = append(out, openDecision{
			ID: a.ID, Kind: a.Kind, Task: a.Task, Subject: a.Subject, Class: -1,
			Question: decisionQuestionText(firstNonEmpty(a.Question, a.Title)),
		})
	}
	return out
}

// decisionQuestionText is the question as the ledger keeps it: sanitized the
// way event text is, one line, bounded.
func decisionQuestionText(raw string) string {
	return decisionBounded(sanitizeDesktopLine(raw, decisionQuestionMax), 2000)
}

// decisionReasonMax bounds the reason kept on a decision row. A free-text
// answer can run long; a desk turn needs the sense of it, and the task note
// keeps the whole thing.
const decisionReasonMax = 500

// decisionReasonText is a reason as the ledger keeps it: sanitized the way
// the question is, one line, bounded.
func decisionReasonText(raw string) string {
	return decisionBounded(sanitizeDesktopLine(raw, decisionReasonMax), 2000)
}

func decisionBounded(s string, max int) string {
	s = strings.TrimSpace(s)
	for len(s) > max {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

func decisionClass(class int) int {
	if class < 0 || class > 9 {
		return -1
	}
	return class
}

// reconcileDecisions makes qm_core.decisions agree with open: a decision with
// no open row is inserted (or reopened, when the same question is waiting
// again), and, with withdraw, an open row that is no longer waiting and was
// not answered is marked withdrawn. Pass withdraw false when the set may be
// incomplete (a source of decisions could not be read): a decision must not
// be recorded as gone because it could not be seen.
func reconcileDecisions(ctx context.Context, rt *pgRuntime, open []openDecision, withdraw bool, now time.Time) (opened, withdrawn int, err error) {
	tx, err := rt.appDB.Pool().Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// One reconcile at a time, so two processes cannot both insert a row.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('qm_decisions_reconcile', 0))`); err != nil {
		return 0, 0, err
	}
	states := map[string]string{}
	rows, err := tx.Query(ctx, `SELECT id, state FROM qm_core.decisions WHERE state = 'open' OR id = ANY($1)`, decisionIDs(open))
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			rows.Close()
			return 0, 0, err
		}
		states[id] = state
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	waiting := map[string]bool{}
	for _, d := range open {
		waiting[d.ID] = true
		state, exists := states[d.ID]
		switch {
		case !exists:
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.decisions (id, kind, task_id, subject, class, state, question, opened_at)
				VALUES ($1, $2, (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($3, '')), $4, $5, 'open', $6, $7)
				ON CONFLICT (id) DO NOTHING`,
				d.ID, d.Kind, d.Task, decisionBounded(d.Subject, 512), decisionClass(d.Class), decisionBounded(d.Question, 2000), now.UTC()); err != nil {
				return 0, 0, fmt.Errorf("open %s: %w", d.ID, err)
			}
			opened++
		case state == decisionWithdrawn:
			// The same decision is waiting again. An answered one stays
			// answered: the page may show it for a moment after the answer,
			// and that must not undo the record of it.
			if _, err := tx.Exec(ctx, `
				UPDATE qm_core.decisions
				   SET state = 'open', resolved_at = NULL, answer = '', reason = '', answered_by = '', via = '', opened_at = $2
				 WHERE id = $1 AND state = 'withdrawn'`, d.ID, now.UTC()); err != nil {
				return 0, 0, fmt.Errorf("reopen %s: %w", d.ID, err)
			}
			opened++
		}
	}
	if withdraw {
		for id, state := range states {
			if state != decisionOpen || waiting[id] {
				continue
			}
			tag, err := tx.Exec(ctx, `
				UPDATE qm_core.decisions SET state = 'withdrawn', resolved_at = $2
				 WHERE id = $1 AND state = 'open'`, id, now.UTC())
			if err != nil {
				return 0, 0, fmt.Errorf("withdraw %s: %w", id, err)
			}
			withdrawn += int(tag.RowsAffected())
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return opened, withdrawn, nil
}

func decisionIDs(open []openDecision) []string {
	ids := make([]string, 0, len(open))
	for _, d := range open {
		ids = append(ids, d.ID)
	}
	return ids
}

// decisionOutcome is an answer to record.
type decisionOutcome struct {
	Kind    string
	Task    string
	Subject string
	// Question is what was asked, for a row an answer path inserts before
	// the ticker has opened it. A row the ticker opened keeps its own.
	Question string
	// Answer is what was chosen: an option label, "approved", "dismissed",
	// "acknowledged", "merged", "closed". It is kept bounded and sanitized.
	Answer string
	// Reason is the words that came with the answer, when there were any:
	// the operator's note on a choice, or their free text when that was the
	// answer, the reason a coordinator or a deadline gave, the reason a task
	// was closed under. Without it the ledger says what was settled and not
	// why, which is half of what a later desk turn needs.
	Reason string
	// By is who answered and Via how (the tap's device and passkey, "cli",
	// "board").
	By  string
	Via string
}

// recordDecisionAnswered records that a decision was answered, by whom and
// how. Every answer path calls it once its own effect is durable. It is
// best effort by design: the answer has already been given, and failing to
// note it in the ledger must not fail or repeat it, so the error is only
// returned for the caller to log. It does nothing without a Postgres store.
//
// A decision the ticker has not opened yet (answered within one pass of
// being asked) is inserted as answered. One the ticker has already marked
// withdrawn, because it looked between the answer and this call, becomes
// answered. An answered one is left as first recorded.
func recordDecisionAnswered(o decisionOutcome) error {
	ctx, cancel := context.WithTimeout(context.Background(), decisionRecordTimeout)
	defer cancel()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return err
	}
	id := decisionID(decisionLineage(), o.Kind, o.Task, o.Subject)
	if id == "" {
		return nil
	}
	_, err = rt.appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.decisions (id, kind, task_id, subject, state, question, answer, reason, answered_by, via, resolved_at)
		VALUES ($1, $2, (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($3, '')), $4, 'answered', $5, $6, $7, $8, $9, now())
		ON CONFLICT (id) DO UPDATE
		   SET state = 'answered', answer = EXCLUDED.answer, reason = EXCLUDED.reason,
		       answered_by = EXCLUDED.answered_by, via = EXCLUDED.via, resolved_at = now(),
		       question = CASE WHEN qm_core.decisions.question = '' THEN EXCLUDED.question
		                       ELSE qm_core.decisions.question END
		 WHERE qm_core.decisions.state <> 'answered'`,
		id, o.Kind, o.Task, decisionBounded(o.Subject, 512),
		decisionQuestionText(o.Question),
		decisionBounded(sanitizeDesktopLine(o.Answer, 300), 2000),
		decisionReasonText(o.Reason),
		decisionBounded(sanitizeDesktopLine(o.By, 100), 128),
		decisionBounded(sanitizeDesktopLine(o.Via, 200), 256))
	return err
}

// noteDecisionAnswered is recordDecisionAnswered for a path that has nowhere
// to report a ledger failure: the answer stands either way.
func noteDecisionAnswered(o decisionOutcome) {
	if decisionAnsweredObserver != nil {
		decisionAnsweredObserver(o)
	}
	_ = recordDecisionAnswered(o)
}

// decisionAnsweredObserver, when set, sees every outcome an answer path
// records, ledger or not. Tests use it to prove each path records one.
var decisionAnsweredObserver func(decisionOutcome)

// noteTaskDecisionsAnswered is recordTaskDecisionsAnswered for a path that
// has nowhere to report a ledger failure.
func noteTaskDecisionsAnswered(task, answer, by, via, reason string) {
	if decisionAnsweredObserver != nil {
		decisionAnsweredObserver(decisionOutcome{Task: task, Answer: answer, By: by, Via: via, Reason: reason})
	}
	_ = recordTaskDecisionsAnswered(task, answer, by, via, reason)
}

// recordTaskDecisionsAnswered records every open decision about task as
// answered with one answer: what closing a task does to the calls that were
// waiting on it.
func recordTaskDecisionsAnswered(task, answer, by, via, reason string) error {
	if task == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return err
	}
	_, err = rt.appDB.Pool().Exec(ctx, `
		UPDATE qm_core.decisions
		   SET state = 'answered', answer = $2, answered_by = $3, via = $4, reason = $5, resolved_at = now()
		 WHERE task_id = $1 AND state = 'open' AND kind NOT IN ('result', 'proposal')`,
		task, decisionBounded(sanitizeDesktopLine(answer, 300), 2000),
		decisionBounded(sanitizeDesktopLine(by, 100), 128), decisionBounded(sanitizeDesktopLine(via, 200), 256),
		decisionReasonText(reason))
	return err
}

// answeredDecisionsSince lists the decisions answered after since, newest
// first, as catch-up events. It is empty without a Postgres store.
func answeredDecisionsSince(ctx context.Context, rt *pgRuntime, since time.Time, limit int) ([]CatchupEvent, error) {
	rows, err := rt.appDB.Pool().Query(ctx, `
		SELECT id, kind, COALESCE(task_id, ''), answer, answered_by, via, resolved_at
		  FROM qm_core.decisions
		 WHERE state = 'answered' AND resolved_at > $1
		 ORDER BY resolved_at DESC
		 LIMIT $2`, since.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatchupEvent
	for rows.Next() {
		var e CatchupEvent
		if err := rows.Scan(&e.ID, &e.Kind, &e.Task, &e.Answer, &e.By, &e.Via, &e.At); err != nil {
			return nil, err
		}
		e.At = e.At.UTC()
		e.Text = firstNonEmpty(e.Answer, "answered")
		out = append(out, e)
	}
	return out, rows.Err()
}

// loadDecision reads one decision row.
func loadDecision(ctx context.Context, rt *pgRuntime, id string) (state string, found bool, err error) {
	err = rt.appDB.Pool().QueryRow(ctx, `SELECT state FROM qm_core.decisions WHERE id = $1`, id).Scan(&state)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	return state, err == nil, err
}

// ---------------------------------------------------------------------------
// The ticker's reconcile.

// decisionReconcileEach is how often the ticker reconciles. Building the set
// of open decisions is a snapshot build, the cost of one page load.
const decisionReconcileEach = 20 * time.Second

func init() {
	registerTickHook(tickHook{Name: "decisions.reconcile", Run: decisionReconcileTickHook})
}

var (
	decisionLastReconcile atomic.Int64
	decisionSourceMu      sync.Mutex
	decisionSource        *tapServer
)

// decisionSnapshotSource is the snapshot builder the reconcile reads open
// decisions from: the web server's own code, so the ticker and the page
// cannot disagree about what is waiting. It mints no answer links and needs
// no tap secret, so it works whether or not [tap] is on and whichever
// process serves the page.
func decisionSnapshotSource(t Ticker) *tapServer {
	decisionSourceMu.Lock()
	defer decisionSourceMu.Unlock()
	if decisionSource == nil || decisionSource.fullCfg.Repo != t.cfg.Repo {
		decisionSource = &tapServer{
			cfg: t.cfg.Tap, fullCfg: t.cfg,
			env:     livePromptEnv(t.cfg, t.herdr),
			inbox:   liveTapInboxEnv(t.cfg, t.herdr),
			now:     time.Now,
			logf:    func(string, ...any) {},
			noLinks: true,
		}
	}
	return decisionSource
}

// decisionReconcileTickHook brings qm_core.decisions up to date with what is
// waiting on the operator, at most every decisionReconcileEach. Postgres
// only.
func decisionReconcileTickHook(t Ticker, p tickPass) error {
	last := decisionLastReconcile.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < decisionReconcileEach {
		return nil
	}
	if !decisionLastReconcile.CompareAndSwap(last, p.Now.UnixNano()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), tapInboxBuildTimeout)
	defer cancel()
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return err
	}
	if !ok || rt.remote {
		return nil
	}
	if decisionLineage() == "" {
		return nil
	}
	opened, withdrawn, err := reconcileDecisionsFrom(ctx, rt, decisionSnapshotSource(t), p.Now)
	if err != nil {
		return fmt.Errorf("reconcile decisions: %w", err)
	}
	if (opened > 0 || withdrawn > 0) && t.log != nil {
		t.log.Printf("decisions: %d opened, %d withdrawn", opened, withdrawn)
	}
	return nil
}

// questionDecisionKind is the decision kind a needs_me question is listed
// as, for a row an answer path inserts before the ticker has opened it.
func questionDecisionKind(q NeedsMeQuestion) string {
	switch {
	case q.isCritical():
		return decisionKindCritical
	case len(q.Options) == 0:
		return decisionKindQuestion
	}
	return decisionKindDecide
}

// decisionAnswersShown bounds the recorded answers a catch-up lists.
const decisionAnswersShown = 50

// operatorAnswersSince is what the operator answered since the last check,
// from the decision ledger, as catch-up events. An answer the coordinator or
// a deadline gave is already among the AUTO steps, so only the operator's are
// listed. It is empty without a Postgres store or on any error: the
// catch-up is complete without it.
func (s *tapServer) operatorAnswersSince(ctx context.Context, since time.Time) []CatchupEvent {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil || !ok || rt.remote {
		return nil
	}
	evs, err := answeredDecisionsSince(ctx, rt, since, decisionAnswersShown)
	if err != nil {
		return nil
	}
	out := evs[:0]
	for _, e := range evs {
		if e.By == "operator" || s.fullCfg.isOperator(e.By) {
			out = append(out, e)
		}
	}
	return out
}

// reconcileDecisionsFrom builds the snapshot s serves and reconciles the
// ledger with the decisions it shows.
func reconcileDecisionsFrom(ctx context.Context, rt *pgRuntime, s *tapServer, now time.Time) (opened, withdrawn int, err error) {
	root, stamp := s.inboxCache.localStateStamp()
	base := s.buildInboxBase(ctx, now, 0, root, stamp)
	if base == nil || base.snap.Catchup == nil {
		return 0, 0, nil
	}
	// A source that could not be read leaves its decisions out of the
	// snapshot. They are not gone.
	complete := len(base.snap.Warnings) == 0 && !base.snap.decisionsPartial
	return reconcileDecisions(ctx, rt, openDecisionsOf(base.snap.Catchup), complete, now)
}
