package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *RunStore implements store.RunStore.
var _ store.RunStore = (*RunStore)(nil)

const (
	opxDelegationMaxGoalRunes = 8000
	opxDelegationMaxTextRunes = 4000
	opxDelegationMaxByRunes   = 64
)

// RunStore persists delegations, coordinator jobs, answer claims, task holds,
// and operational idempotency keys in qm_core.
type RunStore struct {
	opxBase
}

// NewRunStore returns the Postgres RunStore over db.
func NewRunStore(db *DB, opts OperationalOptions) *RunStore {
	return &RunStore{opxBase: opxNewBase(db, opts)}
}

func (r *RunStore) begin(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.checkWritable()
}

// ---------------------------------------------------------------------------
// Delegations (qm_core.delegations + append-only qm_core.delegation_events)

func opxCheckDelegationID(id string) error {
	if !store.DelegationIDRE.MatchString(id) {
		return fmt.Errorf("%w: invalid delegation id %q (want dlg-<12 hex>)", store.ErrInvalidInput, id)
	}
	return nil
}

func opxNormalizeDelegationRequest(req store.DelegationRequest) (store.DelegationRequest, error) {
	req.Key = strings.TrimSpace(req.Key)
	req.Bead = strings.TrimSpace(req.Bead)
	req.Goal = strings.TrimSpace(req.Goal)
	req.CreatedBy = store.OneLine(req.CreatedBy)
	if req.Key != "" && (!store.DelegationKeyRE.MatchString(req.Key) || strings.Contains(req.Key, "..")) {
		return req, fmt.Errorf("%w: invalid idempotency key %q", store.ErrInvalidInput, req.Key)
	}
	if req.Goal == "" {
		return req, fmt.Errorf("%w: goal is required", store.ErrInvalidInput)
	}
	if !utf8.ValidString(req.Goal) || strings.ContainsRune(req.Goal, 0) {
		return req, fmt.Errorf("%w: goal must be valid UTF-8 text", store.ErrInvalidInput)
	}
	if utf8.RuneCountInString(req.Goal) > opxDelegationMaxGoalRunes {
		return req, fmt.Errorf("%w: goal exceeds %d characters", store.ErrInvalidInput, opxDelegationMaxGoalRunes)
	}
	if req.Bead != "" && !store.ValidTaskID(req.Bead) {
		return req, fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, req.Bead)
	}
	if req.CreatedBy == "" {
		req.CreatedBy = "desk"
	}
	if utf8.RuneCountInString(req.CreatedBy) > opxDelegationMaxByRunes {
		return req, fmt.Errorf("%w: created_by exceeds %d characters", store.ErrInvalidInput, opxDelegationMaxByRunes)
	}
	return req, nil
}

func opxCheckDelegationText(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8 text", store.ErrInvalidInput, field)
	}
	if utf8.RuneCountInString(s) > opxDelegationMaxTextRunes {
		return "", fmt.Errorf("%w: %s exceeds %d characters", store.ErrInvalidInput, field, opxDelegationMaxTextRunes)
	}
	return s, nil
}

func opxMintHex(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

// opxDelegationEventValid mirrors the legacy events.jsonl read filter.
func opxDelegationEventValid(e store.DelegationEvent) bool {
	return (e.State != "" && store.IsValidRunState(e.State)) ||
		(e.State == "" && (e.Notified || (e.Amended && e.Result != nil)))
}

const opxDelegationSpecCols = `id, COALESCE(client_key, ''), goal, COALESCE(task_id, ''), created_by, created_at, deadline`

func opxScanDelegationSpec(row pgx.Row) (store.DelegationSpec, error) {
	var (
		spec     store.DelegationSpec
		created  time.Time
		deadline *time.Time
	)
	if err := row.Scan(&spec.ID, &spec.Key, &spec.Goal, &spec.Bead, &spec.CreatedBy, &created, &deadline); err != nil {
		return store.DelegationSpec{}, err
	}
	spec.Version = store.DelegationSchemaVersion
	spec.CreatedAt = opxScanTime(created)
	spec.Deadline = opxPtrFromNull(deadline)
	return spec, nil
}

func opxScanDelegationEvent(rows pgx.Rows) (string, store.DelegationEvent, error) {
	var (
		id     string
		e      store.DelegationEvent
		at     time.Time
		beads  []string
		result []byte
	)
	if err := rows.Scan(&id, &at, &e.State, &e.Canceled, &e.Notified, &e.Amended, &e.Summary, &beads,
		&e.Error, &e.By, &result); err != nil {
		return "", store.DelegationEvent{}, err
	}
	e.At = opxScanTime(at)
	e.Beads = opxNilIfEmpty(beads)
	if len(result) > 0 && string(result) != "null" {
		var res store.RunResult
		if err := json.Unmarshal(result, &res); err != nil {
			return "", store.DelegationEvent{}, fmt.Errorf("%w: delegation %s event result: %v", store.ErrCorrupt, id, err)
		}
		e.Result = &res
	}
	return id, e, nil
}

const opxDelegationEventCols = `delegation_id, at, state, canceled, notified, amended, summary, beads, error_text, by_actor, result_json`

func (r *RunStore) loadDelegation(ctx context.Context, q opxQuerier, id string, forUpdate bool) (store.Delegation, error) {
	sql := `SELECT ` + opxDelegationSpecCols + ` FROM qm_core.delegations WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	spec, err := opxScanDelegationSpec(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Delegation{}, fmt.Errorf("%w: %s", store.ErrDelegationNotFound, id)
	}
	if err != nil {
		return store.Delegation{}, opxMapErr(err)
	}
	rows, err := q.Query(ctx, `SELECT `+opxDelegationEventCols+` FROM qm_core.delegation_events
		WHERE delegation_id = $1 ORDER BY id`, id)
	if err != nil {
		return store.Delegation{}, opxMapErr(err)
	}
	defer rows.Close()
	var events []store.DelegationEvent
	for rows.Next() {
		_, e, err := opxScanDelegationEvent(rows)
		if err != nil {
			return store.Delegation{}, opxMapErr(err)
		}
		if opxDelegationEventValid(e) {
			events = append(events, e)
		}
	}
	if err := rows.Err(); err != nil {
		return store.Delegation{}, opxMapErr(err)
	}
	return store.FoldDelegation(spec, events), nil
}

// appendDelegationEvent inserts ev, refolds the delegation, and refreshes the
// materialized columns in the caller's transaction.
func (r *RunStore) appendDelegationEvent(ctx context.Context, tx pgx.Tx, id string, ev store.DelegationEvent) (store.Delegation, error) {
	ev.At = opxTime(ev.At)
	var result []byte
	if ev.Result != nil {
		var err error
		if result, err = opxJSON(ev.Result); err != nil {
			return store.Delegation{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.delegation_events (delegation_id, at, state, canceled, notified, amended, summary,
			beads, error_text, by_actor, result_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, ev.At, ev.State, ev.Canceled, ev.Notified, ev.Amended, ev.Summary, opxStrs(ev.Beads),
		ev.Error, ev.By, result); err != nil {
		return store.Delegation{}, err
	}
	d, err := r.loadDelegation(ctx, tx, id, false)
	if err != nil {
		return store.Delegation{}, err
	}
	var res []byte
	if d.Result != nil {
		if res, err = opxJSON(d.Result); err != nil {
			return store.Delegation{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE qm_core.delegations SET state = $2, terminal = $3, canceled = $4, notified = $5, summary = $6,
			beads = $7, error_text = $8, result_json = $9, updated_at = $10, finished_at = $11
		WHERE id = $1`,
		id, d.State, d.Terminal, d.Canceled, d.Notified, d.Summary, opxStrs(d.Beads), d.Error, res,
		opxLedgerTime(d.UpdatedAt), opxNullTimePtr(d.FinishedAt)); err != nil {
		return store.Delegation{}, err
	}
	return d, nil
}

// withDelegation runs fn in a transaction holding the delegation row lock.
func (r *RunStore) withDelegation(ctx context.Context, id string, fn func(tx pgx.Tx, cur store.Delegation) error) error {
	if err := opxCheckDelegationID(id); err != nil {
		return err
	}
	return r.inTx(ctx, func(tx pgx.Tx) error {
		cur, err := r.loadDelegation(ctx, tx, id, true)
		if err != nil {
			return err
		}
		return fn(tx, cur)
	})
}

func (r *RunStore) CreateDelegation(ctx context.Context, req store.DelegationRequest, now time.Time) (store.Delegation, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, err
	}
	req, err := opxNormalizeDelegationRequest(req)
	if err != nil {
		return store.Delegation{}, err
	}
	if now.IsZero() {
		now = r.now()
	}
	now = opxTime(now)
	digest, err := store.DelegationRequestDigest(req.Goal, req.Bead)
	if err != nil {
		return store.Delegation{}, err
	}
	var out store.Delegation
	err = r.inTx(ctx, func(tx pgx.Tx) error {
		if req.Key != "" {
			if err := opxXactLock(ctx, tx, "delegation-key:"+req.Key); err != nil {
				return err
			}
			var existingID, goal, bead string
			err := tx.QueryRow(ctx, `SELECT id, goal, COALESCE(task_id, '') FROM qm_core.delegations
				WHERE client_key = $1`, req.Key).Scan(&existingID, &goal, &bead)
			switch {
			case err == nil:
				have, derr := store.DelegationRequestDigest(goal, bead)
				if derr != nil {
					return derr
				}
				if have != digest {
					return fmt.Errorf("%w: key %q bound to %s with different goal or bead", store.ErrKeyConflict, req.Key, existingID)
				}
				existing, lerr := r.loadDelegation(ctx, tx, existingID, false)
				if lerr != nil {
					return lerr
				}
				existing.Deduped = true
				out = existing
				return nil
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
		}
		spec := store.DelegationSpec{
			Version:   store.DelegationSchemaVersion,
			Key:       req.Key,
			Goal:      req.Goal,
			Bead:      req.Bead,
			CreatedBy: req.CreatedBy,
			CreatedAt: now,
			Deadline:  opxNullTimePtr(req.Deadline),
		}
		for range 16 {
			cand, merr := opxMintHex("dlg", 6)
			if merr != nil {
				return merr
			}
			tag, ierr := tx.Exec(ctx, `
				INSERT INTO qm_core.delegations (id, client_key, goal, task_id, created_by, state, deadline,
					created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, 'queued', $6, $7, $7)
				ON CONFLICT (id) DO NOTHING`,
				cand, opxNullText(spec.Key), spec.Goal, opxNullText(spec.Bead), spec.CreatedBy, spec.Deadline, now)
			if ierr != nil {
				return ierr
			}
			if tag.RowsAffected() == 1 {
				spec.ID = cand
				break
			}
		}
		if spec.ID == "" {
			return fmt.Errorf("%w: could not allocate unique delegation id", store.ErrUnavailable)
		}
		d, aerr := r.appendDelegationEvent(ctx, tx, spec.ID, store.DelegationEvent{
			At: spec.CreatedAt, State: store.RunStateQueued, By: spec.CreatedBy,
		})
		out = d
		return aerr
	})
	return out, err
}

func (r *RunStore) GetDelegation(ctx context.Context, id string) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	id = strings.TrimSpace(id)
	if err := opxCheckDelegationID(id); err != nil {
		return store.Delegation{}, err
	}
	var out store.Delegation
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = r.loadDelegation(ctx, tx, id, false)
		return err
	})
	return out, err
}

func (r *RunStore) ListDelegations(ctx context.Context, activeOnly bool) ([]store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []store.Delegation
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		filter := ``
		if activeOnly {
			filter = ` WHERE NOT d.terminal`
		}
		rows, err := tx.Query(ctx, `SELECT `+opxDelegationSpecCols+` FROM qm_core.delegations d`+filter)
		if err != nil {
			return err
		}
		specs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.DelegationSpec, error) {
			return opxScanDelegationSpec(row)
		})
		if err != nil {
			return err
		}
		if len(specs) == 0 {
			return nil
		}
		ids := make([]string, len(specs))
		for i, s := range specs {
			ids[i] = s.ID
		}
		erows, err := tx.Query(ctx, `SELECT `+opxDelegationEventCols+` FROM qm_core.delegation_events
			WHERE delegation_id = ANY($1) ORDER BY id`, ids)
		if err != nil {
			return err
		}
		events := map[string][]store.DelegationEvent{}
		for erows.Next() {
			id, e, err := opxScanDelegationEvent(erows)
			if err != nil {
				erows.Close()
				return err
			}
			if opxDelegationEventValid(e) {
				events[id] = append(events[id], e)
			}
		}
		erows.Close()
		if err := erows.Err(); err != nil {
			return err
		}
		for _, s := range specs {
			d := store.FoldDelegation(s, events[s.ID])
			if activeOnly && d.Terminal {
				continue
			}
			out = append(out, d)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (r *RunStore) AppendDelegationEvent(ctx context.Context, id string, ev store.DelegationEvent) (store.Delegation, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, err
	}
	if ev.At.IsZero() {
		ev.At = r.now()
	}
	var out store.Delegation
	err := r.withDelegation(ctx, id, func(tx pgx.Tx, _ store.Delegation) error {
		var err error
		out, err = r.appendDelegationEvent(ctx, tx, id, ev)
		return err
	})
	return out, err
}

func (r *RunStore) TransitionDelegation(ctx context.Context, id, fromState, toState, summary, by string, now time.Time) (store.Delegation, bool, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, false, err
	}
	if fromState != "" && !store.IsValidRunState(fromState) {
		return store.Delegation{}, false, fmt.Errorf("%w: unknown fromState %q", store.ErrInvalidInput, fromState)
	}
	if toState != store.RunStateRunning && toState != store.RunStateParked {
		return store.Delegation{}, false, fmt.Errorf("%w: cannot transition to %q (want running or parked)", store.ErrInvalidTransition, toState)
	}
	summary, err := opxCheckDelegationText("summary", summary)
	if err != nil {
		return store.Delegation{}, false, err
	}
	if now.IsZero() {
		now = r.now()
	}
	var (
		out     store.Delegation
		changed bool
	)
	err = r.withDelegation(ctx, id, func(tx pgx.Tx, cur store.Delegation) error {
		out = cur
		if fromState != "" && cur.State != fromState {
			return nil
		}
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", store.ErrTerminal, id, cur.State)
		}
		if cur.State == toState && (summary == "" || summary == cur.Summary) {
			return nil
		}
		d, err := r.appendDelegationEvent(ctx, tx, id, store.DelegationEvent{
			At: now, State: toState, Summary: summary, By: store.OneLine(by),
		})
		if err != nil {
			return err
		}
		out, changed = d, true
		return nil
	})
	if err != nil {
		changed = false
	}
	return out, changed, err
}

func (r *RunStore) ReplyDelegation(ctx context.Context, id string, reply store.DelegationReply, now time.Time) (store.Delegation, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, err
	}
	var result *store.RunResult
	if reply.Result != nil {
		res, err := store.NormalizeRunResult(*reply.Result)
		if err != nil {
			return store.Delegation{}, err
		}
		if s := strings.TrimSpace(reply.State); s != "" && s != res.Outcome {
			return store.Delegation{}, fmt.Errorf("%w: reply state %q differs from its result's outcome %q", store.ErrInvalidInput, s, res.Outcome)
		}
		reply.State, reply.Summary, reply.Beads, reply.Error = res.Outcome, res.Summary, slices.Clone(res.Beads), res.Error
		result = &res
	}
	state := strings.TrimSpace(reply.State)
	if !store.IsTerminalRunState(state) {
		return store.Delegation{}, fmt.Errorf("%w: reply state must be done, blocked or needs_tj, not %q", store.ErrInvalidInput, state)
	}
	summary, err := opxCheckDelegationText("summary", reply.Summary)
	if err != nil {
		return store.Delegation{}, err
	}
	if summary == "" {
		return store.Delegation{}, fmt.Errorf("%w: a reply needs a summary", store.ErrInvalidInput)
	}
	errText, err := opxCheckDelegationText("error", reply.Error)
	if err != nil {
		return store.Delegation{}, err
	}
	var beads []string
	for _, b := range reply.Beads {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !store.ValidTaskID(b) {
			return store.Delegation{}, fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, b)
		}
		if !slices.Contains(beads, b) {
			beads = append(beads, b)
		}
	}
	if now.IsZero() {
		now = r.now()
	}
	var out store.Delegation
	err = r.withDelegation(ctx, id, func(tx pgx.Tx, cur store.Delegation) error {
		if cur.Terminal {
			out = cur
			// A repeated reply with the recorded outcome is an at-least-once
			// retry: report Deduped without appending. A different outcome, or a
			// canceled delegation, never changes.
			if cur.State != state || cur.Canceled {
				what := cur.State
				if cur.Canceled {
					what = "canceled"
				}
				return fmt.Errorf("%w: %s is already %s", store.ErrTerminal, id, what)
			}
			out.Deduped = true
			return nil
		}
		d, err := r.appendDelegationEvent(ctx, tx, id, store.DelegationEvent{
			At:      now,
			State:   state,
			Summary: summary,
			Beads:   beads,
			Error:   errText,
			By:      store.OneLine(reply.By),
			Result:  result,
		})
		if err != nil {
			return err
		}
		if !d.Terminal || d.State != state {
			return fmt.Errorf("%w: %s did not record its %s reply", store.ErrCorrupt, id, state)
		}
		out = d
		return nil
	})
	return out, err
}

func (r *RunStore) CancelDelegation(ctx context.Context, id, reason, by string, now time.Time) (store.Delegation, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, err
	}
	reason, err := opxCheckDelegationText("reason", reason)
	if err != nil {
		return store.Delegation{}, err
	}
	if reason == "" {
		reason = "canceled"
	}
	if now.IsZero() {
		now = r.now()
	}
	var out store.Delegation
	err = r.withDelegation(ctx, id, func(tx pgx.Tx, cur store.Delegation) error {
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", store.ErrTerminal, id, cur.State)
		}
		var err error
		out, err = r.appendDelegationEvent(ctx, tx, id, store.DelegationEvent{
			At:       now,
			State:    store.RunStateBlocked,
			Canceled: true,
			Error:    reason,
			By:       store.OneLine(by),
		})
		return err
	})
	return out, err
}

func (r *RunStore) MarkDelegationNotified(ctx context.Context, id string, now time.Time) (store.Delegation, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, err
	}
	if now.IsZero() {
		now = r.now()
	}
	var out store.Delegation
	err := r.withDelegation(ctx, id, func(tx pgx.Tx, cur store.Delegation) error {
		if !cur.Terminal {
			return fmt.Errorf("%w: cannot mark non-terminal delegation %s notified", store.ErrInvalidTransition, id)
		}
		if cur.Notified {
			out = cur
			return nil
		}
		var err error
		out, err = r.appendDelegationEvent(ctx, tx, id, store.DelegationEvent{At: now, Notified: true})
		return err
	})
	return out, err
}

func (r *RunStore) AmendDelegation(ctx context.Context, id string, amend store.DelegationAmend, now time.Time) (store.Delegation, []string, error) {
	if err := r.begin(ctx); err != nil {
		return store.Delegation{}, nil, err
	}
	if now.IsZero() {
		now = r.now()
	}
	var (
		out     store.Delegation
		changed []string
	)
	err := r.withDelegation(ctx, id, func(tx pgx.Tx, cur store.Delegation) error {
		out = cur
		switch {
		case !cur.Terminal:
			return store.NewCodedError("invalid_request", store.ErrInvalidTransition, false,
				map[string]any{"run": id, "state": cur.State},
				"%s is %s: an amend corrects a finished delegation's result; finish it with a reply first", id, cur.State)
		case cur.Canceled:
			return store.NewCodedError("invalid_request", store.ErrInvalidTransition, false,
				map[string]any{"run": id, "state": "canceled"},
				"%s was canceled: a canceled delegation has no result to amend", id)
		}
		merged, fields, err := store.AmendRunResult(store.DelegationResult(cur), amend.Patch)
		if err != nil {
			return err
		}
		if merged.Outcome != cur.State {
			return store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
				map[string]any{"field": "outcome", "run": id, "state": cur.State},
				"an amend never changes the outcome: %s stays %s", id, cur.State)
		}
		if merged.Summary == "" {
			return fmt.Errorf("%w: a result needs a summary", store.ErrInvalidInput)
		}
		if amend.Validate != nil {
			if err := amend.Validate(merged); err != nil {
				return err
			}
		}
		if len(fields) == 0 {
			out.Deduped = true
			return nil
		}
		d, err := r.appendDelegationEvent(ctx, tx, id, store.DelegationEvent{
			At:      now,
			Amended: true,
			Summary: merged.Summary,
			Beads:   merged.Beads,
			Error:   merged.Error,
			By:      store.OneLine(amend.By),
			Result:  &merged,
		})
		if err != nil {
			return err
		}
		if d.Result == nil || !store.RunResultEqual(*d.Result, merged) {
			return fmt.Errorf("%w: %s did not record its amend", store.ErrCorrupt, id)
		}
		out, changed = d, fields
		return nil
	})
	if err != nil {
		changed = nil
	}
	return out, changed, err
}

// ---------------------------------------------------------------------------
// Jobs (qm_core.jobs + append-only qm_core.job_events), answer claims, holds

func (r *RunStore) loadJob(ctx context.Context, q opxQuerier, id string, forUpdate bool) (store.JobSpec, []store.JobEvent, error) {
	sql := `SELECT id, client_key, request_json, created_at FROM qm_core.jobs WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	spec, err := opxScanJobSpec(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.JobSpec{}, nil, fmt.Errorf("%w: %s", store.ErrJobNotFound, id)
	}
	if err != nil {
		return store.JobSpec{}, nil, opxMapErr(err)
	}
	evs, err := r.jobEvents(ctx, q, []string{id})
	if err != nil {
		return store.JobSpec{}, nil, err
	}
	return spec, evs[id], nil
}

func opxScanJobSpec(row pgx.Row) (store.JobSpec, error) {
	var (
		spec    store.JobSpec
		req     []byte
		created time.Time
	)
	if err := row.Scan(&spec.ID, &spec.Key, &req, &created); err != nil {
		return store.JobSpec{}, err
	}
	spec.Version = store.JobSchemaVersion
	spec.CreatedAt = opxScanTime(created)
	if err := opxUnmarshal("job "+spec.ID+" request", req, &spec.Request); err != nil {
		return store.JobSpec{}, err
	}
	want, err := store.JobSpecDigest(spec)
	if err != nil || want != spec.ID {
		return store.JobSpec{}, fmt.Errorf("%w: job %s digest mismatch", store.ErrCorrupt, spec.ID)
	}
	return spec, nil
}

func (r *RunStore) jobEvents(ctx context.Context, q opxQuerier, ids []string) (map[string][]store.JobEvent, error) {
	rows, err := q.Query(ctx, `SELECT job_id, payload FROM qm_core.job_events WHERE job_id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	out := map[string][]store.JobEvent{}
	for rows.Next() {
		var (
			id  string
			raw []byte
		)
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, opxMapErr(err)
		}
		var ev store.JobEvent
		if json.Unmarshal(raw, &ev) == nil && ev.Kind != "" {
			out[id] = append(out[id], ev)
		}
	}
	return out, opxMapErr(rows.Err())
}

// appendJobEvent inserts ev and refreshes the job's materialized columns.
func (r *RunStore) appendJobEvent(ctx context.Context, tx pgx.Tx, spec store.JobSpec, prior []store.JobEvent, ev store.JobEvent) (store.JobView, error) {
	raw, err := opxJSON(ev)
	if err != nil {
		return store.JobView{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO qm_core.job_events (job_id, kind, payload, created_at) VALUES ($1, $2, $3, $4)`,
		spec.ID, ev.Kind, raw, opxTime(ev.At)); err != nil {
		return store.JobView{}, err
	}
	view := store.ReconstructJob(spec, append(slices.Clone(prior), ev))
	var status []byte
	if view.QMStatus != nil {
		if status, err = opxJSON(view.QMStatus); err != nil {
			return store.JobView{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE qm_core.jobs SET state = $2, terminal = $3, canceled = $4, attempts = $5, result_json = $6,
			updated_at = $7, finished_at = $8, task_id = COALESCE(task_id, `+opxTaskRefExpr("$9")+`)
		WHERE id = $1`,
		spec.ID, view.State, view.Terminal, view.Canceled, max(view.Attempts, 0), status,
		opxLedgerTime(view.UpdatedAt), opxNullTimePtr(view.FinishedAt), view.Bead); err != nil {
		return store.JobView{}, err
	}
	return view, nil
}

func (r *RunStore) CreateJob(ctx context.Context, spec store.JobSpec) (store.JobView, bool, error) {
	if err := r.begin(ctx); err != nil {
		return store.JobView{}, false, err
	}
	if spec.Version == 0 {
		spec.Version = store.JobSchemaVersion
	}
	if spec.Version != store.JobSchemaVersion || strings.TrimSpace(spec.Key) == "" || !store.IsValidJobVerb(spec.Request.Verb) {
		return store.JobView{}, false, fmt.Errorf("%w: invalid job spec", store.ErrInvalidInput)
	}
	if !store.JobKeyRE.MatchString(spec.Key) || strings.Contains(spec.Key, "..") {
		return store.JobView{}, false, fmt.Errorf("%w: invalid job idempotency key %q", store.ErrInvalidInput, spec.Key)
	}
	reqDigest, err := store.JobRequestDigest(spec.Request)
	if err != nil {
		return store.JobView{}, false, err
	}
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = r.now()
	}
	spec.CreatedAt = opxTime(spec.CreatedAt)
	wantID, err := store.JobSpecDigest(spec)
	if err != nil {
		return store.JobView{}, false, err
	}
	if spec.ID == "" {
		spec.ID = wantID
	} else if spec.ID != wantID {
		return store.JobView{}, false, fmt.Errorf("%w: job spec digest mismatch", store.ErrInvalidInput)
	}
	reqRaw, err := opxJSON(spec.Request)
	if err != nil {
		return store.JobView{}, false, err
	}
	var (
		view    store.JobView
		existed bool
	)
	err = r.inTx(ctx, func(tx pgx.Tx) error {
		if err := opxXactLock(ctx, tx, "job-key:"+spec.Key); err != nil {
			return err
		}
		var existingID string
		err := tx.QueryRow(ctx, `SELECT id FROM qm_core.jobs WHERE client_key = $1 OR id = $2 LIMIT 1`, spec.Key, spec.ID).Scan(&existingID)
		if err == nil {
			existingSpec, evs, lerr := r.loadJob(ctx, tx, existingID, false)
			if lerr != nil {
				return lerr
			}
			have, derr := store.JobRequestDigest(existingSpec.Request)
			if derr != nil {
				return derr
			}
			if have != reqDigest {
				return fmt.Errorf("%w: job key %q already bound to %s with different request", store.ErrKeyConflict, spec.Key, existingID)
			}
			view = store.ReconstructJob(existingSpec, evs)
			view.Deduped = true
			existed = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.jobs (id, client_key, verb, target, task_id, request_json, state, created_at, updated_at)
			VALUES ($1, $2, $3, $4, `+opxTaskRefExpr("$4")+`, $5, 'queued', $6, $6)`,
			spec.ID, spec.Key, spec.Request.Verb, spec.Request.Target, reqRaw, spec.CreatedAt); err != nil {
			return err
		}
		bead := ""
		if store.ValidTaskID(spec.Request.Target) {
			bead = spec.Request.Target
		}
		v, aerr := r.appendJobEvent(ctx, tx, spec, nil, store.JobEvent{
			At:          spec.CreatedAt,
			Kind:        store.JobEventQueued,
			Bead:        bead,
			Class:       -1,
			Level:       -1,
			EffectiveBy: spec.Request.By,
		})
		view = v
		return aerr
	})
	if err != nil {
		return store.JobView{}, false, err
	}
	return view, existed, nil
}

func (r *RunStore) GetJob(ctx context.Context, idOrPrefix string) (store.JobSpec, []store.JobEvent, store.JobView, error) {
	if err := ctx.Err(); err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	ref := strings.ToLower(strings.TrimSpace(idOrPrefix))
	if !store.JobPrefixRE.MatchString(ref) {
		return store.JobSpec{}, nil, store.JobView{}, fmt.Errorf("%w: give at least 6 hex chars of job id, not %q", store.ErrInvalidInput, ref)
	}
	var (
		spec store.JobSpec
		evs  []store.JobEvent
	)
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM qm_core.jobs WHERE starts_with(id, $1) ORDER BY id`, ref)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if slices.Contains(found, ref) {
			found = []string{ref}
		}
		switch len(found) {
		case 0:
			return fmt.Errorf("%w: %s", store.ErrJobNotFound, ref)
		case 1:
		default:
			return fmt.Errorf("%w: prefix %q matches %d jobs", store.ErrConflict, ref, len(found))
		}
		spec, evs, err = r.loadJob(ctx, tx, found[0], false)
		return err
	})
	if err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	return spec, evs, store.ReconstructJob(spec, evs), nil
}

func (r *RunStore) ListJobs(ctx context.Context) ([]store.JobView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []store.JobView
	err := r.inReadTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, client_key, request_json, created_at FROM qm_core.jobs`)
		if err != nil {
			return err
		}
		var specs []store.JobSpec
		for rows.Next() {
			spec, err := opxScanJobSpec(rows)
			if err != nil {
				if errors.Is(err, store.ErrCorrupt) {
					continue
				}
				rows.Close()
				return err
			}
			specs = append(specs, spec)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(specs) == 0 {
			return nil
		}
		ids := make([]string, len(specs))
		for i, s := range specs {
			ids[i] = s.ID
		}
		evs, err := r.jobEvents(ctx, tx, ids)
		if err != nil {
			return err
		}
		out = make([]store.JobView, 0, len(specs))
		for _, s := range specs {
			out = append(out, store.ReconstructJob(s, evs[s.ID]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Job > out[j].Job
	})
	return out, nil
}

func (r *RunStore) AppendJobEvent(ctx context.Context, spec store.JobSpec, ev store.JobEvent) error {
	if err := r.begin(ctx); err != nil {
		return err
	}
	if !store.JobIDRE.MatchString(spec.ID) || strings.TrimSpace(ev.Kind) == "" {
		return fmt.Errorf("%w: invalid job id or empty event kind", store.ErrInvalidInput)
	}
	if ev.At.IsZero() {
		ev.At = r.now()
	}
	ev.At = ev.At.UTC()
	return r.inTx(ctx, func(tx pgx.Tx) error {
		stored, prior, err := r.loadJob(ctx, tx, spec.ID, true)
		if err != nil {
			return err
		}
		_, err = r.appendJobEvent(ctx, tx, stored, prior, ev)
		return err
	})
}

// ClaimJobAnswer atomically binds (kind, task, hash) to the first claiming job.
func (r *RunStore) ClaimJobAnswer(ctx context.Context, kind, taskID, hash, jobID string, now time.Time) (string, bool, error) {
	if err := r.begin(ctx); err != nil {
		return "", false, err
	}
	if kind == "" || taskID == "" || hash == "" || jobID == "" {
		return "", false, fmt.Errorf("%w: incomplete answer claim key", store.ErrInvalidInput)
	}
	if now.IsZero() {
		now = r.now()
	}
	digest := store.SHA256Hex([]byte(kind + "|" + taskID + "|" + hash))
	var owner string
	err := r.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO qm_core.job_answer_claims (claim_digest, kind, hash, job_id, task_id, claimed_at)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (claim_digest) DO NOTHING`,
			digest, kind, hash, jobID, taskID, opxTime(now)); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT job_id FROM qm_core.job_answer_claims WHERE claim_digest = $1`, digest).Scan(&owner)
	})
	if err != nil {
		return "", false, err
	}
	return owner, owner == jobID, nil
}

func (r *RunStore) GetTaskHold(ctx context.Context, taskID string) (store.TaskHold, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.TaskHold{}, false, err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return store.TaskHold{}, false, err
	}
	holds, err := r.queryHolds(ctx, `WHERE task_id = $1`, taskID)
	if err != nil || len(holds) == 0 {
		return store.TaskHold{}, false, err
	}
	return holds[0], true, nil
}

func (r *RunStore) queryHolds(ctx context.Context, where string, args ...any) ([]store.TaskHold, error) {
	pool, err := r.pool()
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `SELECT task_id, COALESCE(job_id, ''), by_actor, reason, created_at
		FROM qm_core.task_holds `+where+` ORDER BY task_id`, args...)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.TaskHold
	for rows.Next() {
		var (
			h  store.TaskHold
			at time.Time
		)
		if err := rows.Scan(&h.Bead, &h.JobID, &h.By, &h.Why, &at); err != nil {
			return nil, opxMapErr(err)
		}
		h.At = opxScanTime(at)
		out = append(out, h)
	}
	return out, opxMapErr(rows.Err())
}

func (r *RunStore) SetTaskHold(ctx context.Context, hold store.TaskHold) error {
	if err := r.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckTaskID(hold.Bead); err != nil {
		return err
	}
	if hold.At.IsZero() {
		hold.At = r.now()
	}
	pool, err := r.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO qm_core.task_holds (task_id, job_id, reason, by_actor, created_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (task_id) DO UPDATE SET job_id = EXCLUDED.job_id, reason = EXCLUDED.reason,
			by_actor = EXCLUDED.by_actor, created_at = EXCLUDED.created_at`,
		hold.Bead, opxNullText(hold.JobID), hold.Why, hold.By, opxTime(hold.At))
	return opxMapErr(err)
}

func (r *RunStore) ClearTaskHold(ctx context.Context, taskID string) (bool, error) {
	if err := r.begin(ctx); err != nil {
		return false, err
	}
	if err := opxCheckTaskID(taskID); err != nil {
		return false, err
	}
	pool, err := r.pool()
	if err != nil {
		return false, err
	}
	tag, err := pool.Exec(ctx, `DELETE FROM qm_core.task_holds WHERE task_id = $1`, taskID)
	if err != nil {
		return false, opxMapErr(err)
	}
	return tag.RowsAffected() > 0, nil
}

func (r *RunStore) ListTaskHolds(ctx context.Context) ([]store.TaskHold, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.queryHolds(ctx, ``)
}

// ---------------------------------------------------------------------------
// Operational idempotency keys (qm_core.idempotency_keys)

func opxCheckIdemKey(family, key string) error {
	if err := opxSafeSegment(family); err != nil {
		return err
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("%w: idempotency key is required", store.ErrInvalidInput)
	}
	return nil
}

func (r *RunStore) GetIdempotencyKey(ctx context.Context, family, key string) (*store.IdempotencyKeyRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opxCheckIdemKey(family, key); err != nil {
		return nil, err
	}
	pool, err := r.pool()
	if err != nil {
		return nil, err
	}
	rec := store.IdempotencyKeyRecord{Family: family, Key: key}
	var (
		result  []byte
		created time.Time
		done    *time.Time
	)
	err = pool.QueryRow(ctx, `SELECT version, request_digest, object_id, state, result_json, created_at, done_at
		FROM qm_core.idempotency_keys WHERE family = $1 AND client_key = $2`, family, key).
		Scan(&rec.V, &rec.RequestDigest, &rec.ID, &rec.State, &result, &created, &done)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, opxMapErr(err)
	}
	if rec.State != store.IdempotencyKeyPending && rec.State != store.IdempotencyKeyDone {
		return nil, fmt.Errorf("%w: idempotency record for key %q in %s", store.ErrCorrupt, key, family)
	}
	if len(result) > 0 {
		rec.Result = json.RawMessage(result)
	}
	rec.CreatedAt = opxScanTime(created)
	rec.DoneAt = opxPtrFromNull(done)
	return &rec, nil
}

func (r *RunStore) PutIdempotencyKey(ctx context.Context, rec store.IdempotencyKeyRecord) error {
	if err := r.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckIdemKey(rec.Family, rec.Key); err != nil {
		return err
	}
	if rec.State != store.IdempotencyKeyPending && rec.State != store.IdempotencyKeyDone {
		return fmt.Errorf("%w: idempotency state %q (want pending or done)", store.ErrInvalidInput, rec.State)
	}
	if rec.V == 0 {
		rec.V = store.ProtocolVersion
	}
	var result []byte
	if len(rec.Result) > 0 {
		if !json.Valid(rec.Result) {
			return fmt.Errorf("%w: idempotency result is not valid JSON", store.ErrInvalidInput)
		}
		result = rec.Result
	}
	pool, err := r.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO qm_core.idempotency_keys (family, client_key, version, request_digest, object_id, state,
			result_json, created_at, done_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (family, client_key) DO UPDATE SET version = EXCLUDED.version,
			request_digest = EXCLUDED.request_digest, object_id = EXCLUDED.object_id, state = EXCLUDED.state,
			result_json = EXCLUDED.result_json, created_at = EXCLUDED.created_at, done_at = EXCLUDED.done_at`,
		rec.Family, rec.Key, rec.V, rec.RequestDigest, rec.ID, rec.State, result,
		opxLedgerTime(rec.CreatedAt), opxNullTimePtr(rec.DoneAt))
	return opxMapErr(err)
}

func (r *RunStore) DeleteIdempotencyKey(ctx context.Context, family, key string) error {
	if err := r.begin(ctx); err != nil {
		return err
	}
	if err := opxCheckIdemKey(family, key); err != nil {
		return err
	}
	pool, err := r.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `DELETE FROM qm_core.idempotency_keys WHERE family = $1 AND client_key = $2`, family, key)
	return opxMapErr(err)
}
