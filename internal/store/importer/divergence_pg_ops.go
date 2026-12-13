package importer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func loadPGOpsSnapshotsTx(
	ctx context.Context,
	tx pgx.Tx,
	putKeyed func(domain, key string, row any) error,
	appendOrdered func(domain, group string, row any) error,
) error {
	// Inbox & Desk
	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(task_id, ''), kind, summary, clears_json, created_at, archived_at IS NOT NULL
		FROM qm_core.inbox_items ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divInboxRow
		var clearsRaw []byte
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Kind, &r.Summary, &clearsRaw, &r.CreatedAt, &r.Archived); err != nil {
			return err
		}
		var err error
		if r.Clears, err = canonJSONRaw(clearsRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("inbox_items", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.inbox_items: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT id, kind, COALESCE(task_id, ''), delegation_id, payload_json, created_at, archived_at IS NOT NULL
		FROM qm_core.desk_events ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divDeskEventRow
		var payloadRaw []byte
		if err := rows.Scan(&r.ID, &r.Kind, &r.TaskID, &r.DelegationID, &payloadRaw, &r.CreatedAt, &r.Archived); err != nil {
			return err
		}
		var err error
		if r.Payload, err = canonJSONRaw(payloadRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("desk_events", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.desk_events: %w", err)
	}

	{
		var r divDeskEscalationsRow
		var seenRaw, routedRaw []byte
		err := tx.QueryRow(ctx, `SELECT version, seen_json, routed_json FROM qm_core.desk_escalations WHERE id = 1`).
			Scan(&r.Version, &seenRaw, &routedRaw)
		if err == nil {
			if r.Seen, err = canonJSONRaw(seenRaw); err != nil {
				return fmt.Errorf("parse qm_core.desk_escalations.seen_json: %w", err)
			}
			if r.Routed, err = canonJSONRaw(routedRaw); err != nil {
				return fmt.Errorf("parse qm_core.desk_escalations.routed_json: %w", err)
			}
			if err := putKeyed("desk_escalations", "1", r); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.desk_escalations: %w", err)
		}
	}

	{
		var r divDeskCursorRow
		err := tx.QueryRow(ctx, `SELECT version, last_unix_nano FROM qm_core.desk_cursors WHERE id = 1`).
			Scan(&r.Version, &r.LastUnixNano)
		if err == nil {
			if err := putKeyed("desk_cursors", "1", r); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.desk_cursors: %w", err)
		}
	}

	// Ticker heartbeat (noise), ticker state, ticker snapshots
	{
		var (
			hbTick       *time.Time
			hbIntRaw     []byte
			stateRaw     []byte
			hasStateJSON bool
		)
		err := tx.QueryRow(ctx, `
			SELECT last_tick, intervals_json, state_json, state_json <> '{}'::jsonb
			FROM qm_core.ticker_meta WHERE id = 1`).Scan(&hbTick, &hbIntRaw, &stateRaw, &hasStateJSON)
		if err == nil {
			ivDoc, ierr := canonJSONRaw(hbIntRaw)
			if ierr != nil {
				return fmt.Errorf("parse qm_core.ticker_meta.intervals_json: %w", ierr)
			}
			if hbTick != nil || ivDoc != nil {
				if err := putKeyed("ticker_heartbeat", "1", divTickerHeartbeatRow{
					LastTick: normTimePtr(hbTick), Intervals: ivDoc,
				}); err != nil {
					return err
				}
			}
			if hasStateJSON {
				stDoc, serr := canonJSONRaw(stateRaw)
				if serr != nil {
					return fmt.Errorf("parse qm_core.ticker_meta.state_json: %w", serr)
				}
				if err := putKeyed("ticker_state", "1", stDoc); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.ticker_meta: %w", err)
		}
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, snapshot_json FROM qm_core.ticker_snapshots ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var taskID string
		var raw []byte
		if err := rows.Scan(&taskID, &raw); err != nil {
			return err
		}
		doc, err := canonJSONRaw(raw)
		if err != nil {
			return err
		}
		return putKeyed("ticker_snapshots", taskID, doc)
	}); err != nil {
		return fmt.Errorf("load qm_core.ticker_snapshots: %w", err)
	}

	// Autonomy config, leases, breakers
	{
		var r divAutonomyConfigRow
		err := tx.QueryRow(ctx, `
			SELECT level, stopped, updated_at > '-infinity'::timestamptz
			FROM qm_core.autonomy_config WHERE id = 1`).Scan(&r.Level, &r.Stopped, &r.Saved)
		if err == nil {
			if err := putKeyed("autonomy_config", "1", r); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.autonomy_config: %w", err)
		}
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT scope, level, until_at, prev_level FROM qm_core.autonomy_leases ORDER BY scope ASC`, func(rows pgx.Rows) error {
		var r divAutonomyLeaseRow
		if err := rows.Scan(&r.Scope, &r.Level, &r.UntilAt, &r.PrevLevel); err != nil {
			return err
		}
		r.UntilAt = normTime(r.UntilAt)
		return putKeyed("autonomy_leases", r.Scope, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.autonomy_leases: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT scope, at, reason FROM qm_core.autonomy_breakers ORDER BY scope ASC`, func(rows pgx.Rows) error {
		var r divAutonomyBreakerRow
		if err := rows.Scan(&r.Scope, &r.At, &r.Reason); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return putKeyed("autonomy_breakers", r.Scope, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.autonomy_breakers: %w", err)
	}

	// Journal, question cards, milestones
	if err := scanPGQuery(ctx, tx, `
		SELECT at, kind, COALESCE(task_id, ''), class, action, amount, pass, text, verifier_context
		FROM qm_core.journal_entries ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divJournalRow
		if err := rows.Scan(&r.At, &r.Kind, &r.TaskID, &r.Class, &r.Action, &r.Amount, &r.Pass, &r.Text, &r.VerifierContext); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("journal_entries", "", r)
	}); err != nil {
		return fmt.Errorf("load qm_core.journal_entries: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, version, hash, question, details, critical, class, class_reason, card_json, created_at
		FROM qm_core.question_cards ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divQuestionCardRow
		var raw []byte
		if err := rows.Scan(&r.TaskID, &r.Version, &r.Hash, &r.Question, &r.Details, &r.Critical, &r.Class, &r.ClassReason, &raw, &r.CreatedAt); err != nil {
			return err
		}
		var err error
		if r.Card, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("question_cards", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.question_cards: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, version, phase, status, summary, evidence_json, at
		FROM qm_core.task_milestones ORDER BY task_id ASC, id ASC`, func(rows pgx.Rows) error {
		var r divMilestoneRow
		var evRaw []byte
		if err := rows.Scan(&r.TaskID, &r.Version, &r.Phase, &r.Status, &r.Summary, &evRaw, &r.At); err != nil {
			return err
		}
		var err error
		if r.Evidence, err = canonJSONRaw(evRaw); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("task_milestones", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_milestones: %w", err)
	}

	// Worker messages & events, signals, resource leases & events
	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(client_key, ''), COALESCE(to_task_id, ''), urgency, state, message_json, created_at, updated_at, delivered_at
		FROM qm_core.worker_messages ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divWorkerMsgRow
		var raw []byte
		var delAt *time.Time
		if err := rows.Scan(&r.ID, &r.ClientKey, &r.ToTaskID, &r.Urgency, &r.State, &raw, &r.CreatedAt, &r.UpdatedAt, &delAt); err != nil {
			return err
		}
		var err error
		if r.Message, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		r.DeliveredAt = normTimePtr(delAt)
		return putKeyed("worker_messages", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.worker_messages: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT message_id, at, state, transport, reason, by_actor
		FROM qm_core.worker_message_events ORDER BY message_id ASC, id ASC`, func(rows pgx.Rows) error {
		var r divWorkerMsgEventRow
		if err := rows.Scan(&r.MessageID, &r.At, &r.State, &r.Transport, &r.Reason, &r.ByActor); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("worker_message_events", r.MessageID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.worker_message_events: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT signal_id, task_id, name, seq, value, source, by_json, evidence_json, note, expires_at, created_at
		FROM qm_core.signals ORDER BY task_id ASC, name ASC, seq ASC`, func(rows pgx.Rows) error {
		var r divSignalRow
		var byRaw, evRaw []byte
		var expAt *time.Time
		if err := rows.Scan(&r.SignalID, &r.TaskID, &r.Name, &r.Seq, &r.Value, &r.Source, &byRaw, &evRaw, &r.Note, &expAt, &r.CreatedAt); err != nil {
			return err
		}
		var err error
		if r.By, err = canonJSONRaw(byRaw); err != nil {
			return err
		}
		if r.Evidence, err = canonJSONRaw(evRaw); err != nil {
			return err
		}
		r.ExpiresAt = normTimePtr(expAt)
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("signals", fmt.Sprintf("%s/%s#%d", r.TaskID, r.Name, r.Seq), r)
	}); err != nil {
		return fmt.Errorf("load qm_core.signals: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT resource, lease_id, COALESCE(holder_task_id, ''), fencing, state, expires_at, lease_json
		FROM qm_core.resource_leases ORDER BY resource ASC`, func(rows pgx.Rows) error {
		var r divLeaseRow
		var expAt *time.Time
		var raw []byte
		if err := rows.Scan(&r.Resource, &r.LeaseID, &r.HolderTaskID, &r.Fencing, &r.State, &expAt, &raw); err != nil {
			return err
		}
		var err error
		if r.Lease, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.ExpiresAt = normTimePtr(expAt)
		return putKeyed("resource_leases", r.Resource, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.resource_leases: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT resource, at, event, lease_id, holder_task_id, fencing, payload_json
		FROM qm_core.resource_lease_events ORDER BY resource ASC, id ASC`, func(rows pgx.Rows) error {
		var r divLeaseEventRow
		var raw []byte
		if err := rows.Scan(&r.Resource, &r.At, &r.Event, &r.LeaseID, &r.HolderTaskID, &r.Fencing, &raw); err != nil {
			return err
		}
		var err error
		if r.Payload, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("resource_lease_events", r.Resource, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.resource_lease_events: %w", err)
	}

	// Watches, timers, schedules, snoozes, source_health
	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(task_id, ''), kind, status, config_json, next_check_at, created_at
		FROM qm_core.watches ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divWatchRow
		var raw []byte
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Kind, &r.Status, &raw, &r.NextCheckAt, &r.CreatedAt); err != nil {
			return err
		}
		var err error
		if r.Config, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.NextCheckAt = normTime(r.NextCheckAt)
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("watches", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.watches: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(task_id, ''), due_at, status, reason, created_by, created_at, fired_at, canceled_at
		FROM qm_core.timers ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divTimerRow
		var fired, canceled *time.Time
		if err := rows.Scan(&r.ID, &r.TaskID, &r.DueAt, &r.Status, &r.Reason, &r.CreatedBy, &r.CreatedAt, &fired, &canceled); err != nil {
			return err
		}
		r.DueAt = normTime(r.DueAt)
		r.CreatedAt = normTime(r.CreatedAt)
		r.FiredAt = normTimePtr(fired)
		r.CanceledAt = normTimePtr(canceled)
		return putKeyed("timers", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.timers: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT name, last_eval_at, last_outcome, COALESCE(last_task_id, ''), state_json
		FROM qm_core.schedule_runs ORDER BY name ASC`, func(rows pgx.Rows) error {
		var r divScheduleRow
		var evalAt *time.Time
		var raw []byte
		if err := rows.Scan(&r.Name, &evalAt, &r.LastOutcome, &r.LastTaskID, &raw); err != nil {
			return err
		}
		var err error
		if r.State, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.LastEvalAt = normTimePtr(evalAt)
		return putKeyed("schedule_runs", r.Name, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.schedule_runs: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, until_at, created_at, task_updated_at, asked_hash, reason
		FROM qm_core.task_snoozes ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divSnoozeRow
		var tu *time.Time
		if err := rows.Scan(&r.TaskID, &r.UntilAt, &r.CreatedAt, &tu, &r.AskedHash, &r.Reason); err != nil {
			return err
		}
		r.UntilAt = normTime(r.UntilAt)
		r.CreatedAt = normTime(r.CreatedAt)
		r.TaskUpdatedAt = normTimePtr(tu)
		return putKeyed("task_snoozes", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_snoozes: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen
		FROM qm_core.source_health ORDER BY source ASC`, func(rows pgx.Rows) error {
		var r divSourceHealthRow
		var okAt, errAt *time.Time
		if err := rows.Scan(&r.Source, &r.State, &okAt, &errAt, &r.LastError, &r.ConsecutiveFailures, &r.BookmarkFrozen); err != nil {
			return err
		}
		r.LastOKAt = normTimePtr(okAt)
		r.LastErrorAt = normTimePtr(errAt)
		return putKeyed("source_health", r.Source, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.source_health: %w", err)
	}

	// Plans, workflows, councils, council_members, tap nonces, singletons, layer2
	if err := scanPGQuery(ctx, tx, `
		SELECT digest, COALESCE(task_id, ''), actor, source, plan_json
		FROM qm_core.execution_plans ORDER BY digest ASC`, func(rows pgx.Rows) error {
		var r divPlanRow
		var raw []byte
		if err := rows.Scan(&r.Digest, &r.TaskID, &r.Actor, &r.Source, &raw); err != nil {
			return err
		}
		var err error
		if r.Plan, err = canonJSONRaw(raw); err != nil {
			return err
		}
		return putKeyed("execution_plans", r.Digest, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.execution_plans: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT digest, at, kind, payload_json
		FROM qm_core.execution_plan_events ORDER BY digest ASC, id ASC`, func(rows pgx.Rows) error {
		var r divPlanEventRow
		var raw []byte
		if err := rows.Scan(&r.Digest, &r.At, &r.Kind, &raw); err != nil {
			return err
		}
		var err error
		if r.Payload, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("execution_plan_events", r.Digest, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.execution_plan_events: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(task_id, ''), digest, spec_json, created_at
		FROM qm_core.workflows ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divWorkflowRow
		var raw []byte
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Digest, &raw, &r.CreatedAt); err != nil {
			return err
		}
		var err error
		if r.Spec, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("workflows", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.workflows: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT workflow_id, at, kind, payload_json
		FROM qm_core.workflow_events ORDER BY workflow_id ASC, id ASC`, func(rows pgx.Rows) error {
		var r divWorkflowEventRow
		var raw []byte
		if err := rows.Scan(&r.WorkflowID, &r.At, &r.Kind, &raw); err != nil {
			return err
		}
		var err error
		if r.Payload, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("workflow_events", r.WorkflowID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.workflow_events: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(task_id, ''), panel, phase, state_json, created_at, updated_at
		FROM qm_core.councils ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divCouncilRow
		var raw []byte
		if err := rows.Scan(&r.ID, &r.TaskID, &r.Panel, &r.Phase, &raw, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		var err error
		if r.State, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("councils", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.councils: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT council_id, role, label, COALESCE(helper_task_id, ''), status, member_json
		FROM qm_core.council_members ORDER BY council_id ASC, role ASC`, func(rows pgx.Rows) error {
		var r divCouncilMemberRow
		var raw []byte
		if err := rows.Scan(&r.CouncilID, &r.Role, &r.Label, &r.HelperTaskID, &r.Status, &raw); err != nil {
			return err
		}
		var err error
		if r.Member, err = canonJSONRaw(raw); err != nil {
			return err
		}
		return putKeyed("council_members", r.CouncilID+"/"+r.Role, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.council_members: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT nonce, expires_at, consumed_at FROM qm_core.tap_used_nonces ORDER BY nonce ASC`, func(rows pgx.Rows) error {
		var r divTapNonceRow
		if err := rows.Scan(&r.Nonce, &r.ExpiresAt, &r.ConsumedAt); err != nil {
			return err
		}
		r.ExpiresAt = normTime(r.ExpiresAt)
		r.ConsumedAt = normTime(r.ConsumedAt)
		return putKeyed("tap_used_nonces", r.Nonce, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.tap_used_nonces: %w", err)
	}

	for _, s := range []struct {
		domain string
		query  string
	}{
		{"notify_deliveries", `SELECT version, state_json FROM qm_core.notify_deliveries WHERE id = 1`},
		{"desktop_notifications", `SELECT version, journal_json FROM qm_core.desktop_notifications WHERE id = 1`},
		{"inbox_runner_state", `SELECT version, state_json FROM qm_core.inbox_runner_state WHERE id = 1`},
	} {
		var ver int
		var raw []byte
		err := tx.QueryRow(ctx, s.query).Scan(&ver, &raw)
		if err == nil {
			doc, cerr := canonJSONRaw(raw)
			if cerr != nil {
				return fmt.Errorf("parse qm_core.%s: %w", s.domain, cerr)
			}
			if perr := putKeyed(s.domain, "1", divVersionJSONRow{Version: ver, Doc: doc}); perr != nil {
				return perr
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.%s: %w", s.domain, err)
		}
	}

	{
		var at *time.Time
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT at, state_json FROM qm_core.digest_state WHERE id = 1`).Scan(&at, &raw)
		if err == nil {
			doc, cerr := canonJSONRaw(raw)
			if cerr != nil {
				return fmt.Errorf("parse qm_core.digest_state: %w", cerr)
			}
			if perr := putKeyed("digest_state", "1", divDigestStateRow{At: normTimePtr(at), Doc: doc}); perr != nil {
				return perr
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.digest_state: %w", err)
		}
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT hash, dialog_json, answer_json, raised_count, raised_at, last_raised_at
		FROM qm_core.layer2_decisions ORDER BY hash ASC`, func(rows pgx.Rows) error {
		var r divLayer2Row
		var dlgRaw, ansRaw []byte
		if err := rows.Scan(&r.Hash, &dlgRaw, &ansRaw, &r.RaisedCount, &r.RaisedAt, &r.LastRaisedAt); err != nil {
			return err
		}
		var err error
		if r.Dialog, err = canonJSONRaw(dlgRaw); err != nil {
			return err
		}
		if r.Answer, err = canonJSONRaw(ansRaw); err != nil {
			return err
		}
		r.RaisedAt = normTime(r.RaisedAt)
		r.LastRaisedAt = normTime(r.LastRaisedAt)
		return putKeyed("layer2_decisions", r.Hash, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.layer2_decisions: %w", err)
	}

	// Restore/reopen barrier tables (empty at fresh import; any post-import row is surfaced).
	hasBarriers, err := tableExistsTx(ctx, tx, "qm_core.restore_barriers")
	if err != nil {
		return fmt.Errorf("check qm_core.restore_barriers presence: %w", err)
	}
	if hasBarriers {
		if err := scanPGQuery(ctx, tx, `
			SELECT id, state, reason, detail, observed_incarnation, cap_stamp, original_conn_limit,
			       bound_incarnation, frontier_sha256, verify_report, release_report,
			       opened_at, updated_at, released_at
			FROM qm_core.restore_barriers ORDER BY id ASC`, func(rows pgx.Rows) error {
			var r divRestoreBarrierRow
			var obsRaw, bndRaw, verRaw, relRaw []byte
			var relAt *time.Time
			if err := rows.Scan(
				&r.ID, &r.State, &r.Reason, &r.Detail, &obsRaw, &r.CapStamp, &r.OriginalConnLimit,
				&bndRaw, &r.FrontierSHA256, &verRaw, &relRaw, &r.OpenedAt, &r.UpdatedAt, &relAt,
			); err != nil {
				return err
			}
			var err error
			if r.ObservedIncarnation, err = canonJSONRaw(obsRaw); err != nil {
				return err
			}
			if r.BoundIncarnation, err = canonJSONRaw(bndRaw); err != nil {
				return err
			}
			if r.VerifyReport, err = canonJSONRaw(verRaw); err != nil {
				return err
			}
			if r.ReleaseReport, err = canonJSONRaw(relRaw); err != nil {
				return err
			}
			r.OpenedAt = normTime(r.OpenedAt)
			r.UpdatedAt = normTime(r.UpdatedAt)
			r.ReleasedAt = normTimePtr(relAt)
			return putKeyed("restore_barriers", r.ID, r)
		}); err != nil {
			return fmt.Errorf("load qm_core.restore_barriers: %w", err)
		}
	}

	hasTapWindows, err := tableExistsTx(ctx, tx, "qm_core.tap_nonce_windows")
	if err != nil {
		return fmt.Errorf("check qm_core.tap_nonce_windows presence: %w", err)
	}
	if hasTapWindows {
		if err := scanPGQuery(ctx, tx, `
			SELECT barrier_id, window_start, window_end, token_ttl::text, created_at
			FROM qm_core.tap_nonce_windows ORDER BY barrier_id ASC`, func(rows pgx.Rows) error {
			var r divTapNonceWindowRow
			var winEnd *time.Time
			if err := rows.Scan(&r.BarrierID, &r.WindowStart, &winEnd, &r.TokenTTL, &r.CreatedAt); err != nil {
				return err
			}
			r.WindowStart = normTime(r.WindowStart)
			r.WindowEnd = normTimePtr(winEnd)
			r.CreatedAt = normTime(r.CreatedAt)
			return putKeyed("tap_nonce_windows", r.BarrierID, r)
		}); err != nil {
			return fmt.Errorf("load qm_core.tap_nonce_windows: %w", err)
		}
	}
	return nil
}

func tableExistsTx(ctx context.Context, tx pgx.Tx, reg string) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, reg).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}
