package importer

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

func loadPGDomainSnapshotsTx(ctx context.Context, tx pgx.Tx, plan *importPlan, schemaEpoch int64) (map[string]domainSnapshot, error) {
	snaps := make(map[string]domainSnapshot, len(divergenceDomainSpecs))
	for _, spec := range divergenceDomainSpecs {
		if spec.Ordered {
			snaps[spec.Name] = domainSnapshot{Ordered: map[string][]orderedRow{}}
		} else {
			snaps[spec.Name] = domainSnapshot{Keyed: map[string]string{}}
		}
	}

	putKeyed := func(domain, key string, row any) error {
		h, err := hashRow(row)
		if err != nil {
			return fmt.Errorf("hash postgres %s/%s: %w", domain, key, err)
		}
		snaps[domain].Keyed[key] = h
		return nil
	}
	appendOrdered := func(domain, group string, row any) error {
		h, err := hashRow(row)
		if err != nil {
			return fmt.Errorf("hash postgres %s/%s: %w", domain, group, err)
		}
		snaps[domain].Ordered[group] = append(snaps[domain].Ordered[group], orderedRow{Hash: h})
		return nil
	}

	if err := loadPGCoreSnapshotsTx(ctx, tx, plan, schemaEpoch, putKeyed, appendOrdered); err != nil {
		return nil, err
	}
	if err := loadPGOpsSnapshotsTx(ctx, tx, putKeyed, appendOrdered); err != nil {
		return nil, err
	}
	if err := loadPGAuthSnapshotsTx(ctx, tx, putKeyed, appendOrdered); err != nil {
		return nil, err
	}
	return snaps, nil
}

func loadPGCoreSnapshotsTx(
	ctx context.Context,
	tx pgx.Tx,
	plan *importPlan,
	schemaEpoch int64,
	putKeyed func(domain, key string, row any) error,
	appendOrdered func(domain, group string, row any) error,
) error {
	// 1. tasks
	if err := scanPGQuery(ctx, tx, `
		SELECT id, title, description, design, acceptance_criteria, status, priority,
		       issue_type, bead_kind, assignee, COALESCE(parent_id, ''), incarnation, wait_gen,
		       criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest,
		       verifier_context_digest, defer_until, pinned, ephemeral, is_template,
		       close_admissions, exempt_admissions, last_close_eval_state, close_reason,
		       closed_at, created_at, updated_at
		FROM qm_core.tasks ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divTaskRow
		var deferUntil, closedAt *time.Time
		if err := rows.Scan(
			&r.ID, &r.Title, &r.Description, &r.Design, &r.AcceptanceCriteria, &r.Status, &r.Priority,
			&r.IssueType, &r.BeadKind, &r.Assignee, &r.ParentID, &r.Incarnation, &r.WaitGen,
			&r.CriteriaRev, &r.CriteriaDigest, &r.DeliverableDigest, &r.EvidenceBundleDigest,
			&r.VerifierContextDigest, &deferUntil, &r.Pinned, &r.Ephemeral, &r.IsTemplate,
			&r.CloseAdmissions, &r.ExemptAdmissions, &r.LastCloseEvalState, &r.CloseReason,
			&closedAt, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return err
		}
		r.DeferUntil = normTimePtr(deferUntil)
		r.ClosedAt = normTimePtr(closedAt)
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("tasks", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.tasks: %w", err)
	}

	// 2. task_notes
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, seq, actor, body, created_at
		FROM qm_core.task_notes ORDER BY task_id ASC, seq ASC`, func(rows pgx.Rows) error {
		var r divTaskNoteRow
		if err := rows.Scan(&r.TaskID, &r.Seq, &r.Actor, &r.Body, &r.CreatedAt); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("task_notes", fmt.Sprintf("%s#%d", r.TaskID, r.Seq), r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_notes: %w", err)
	}

	// 3. task_labels
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, label, created_at
		FROM qm_core.task_labels ORDER BY task_id ASC, label ASC`, func(rows pgx.Rows) error {
		var r divTaskLabelRow
		if err := rows.Scan(&r.TaskID, &r.Label, &r.CreatedAt); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("task_labels", r.TaskID+"/"+r.Label, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_labels: %w", err)
	}

	// 4. task_dependencies
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, COALESCE(depends_on_task_id, ''), COALESCE(depends_on_external, ''), dep_type, created_at
		FROM qm_core.task_dependencies ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divTaskDepRow
		if err := rows.Scan(&r.TaskID, &r.DependsOnTaskID, &r.DependsOnExternal, &r.DepType, &r.CreatedAt); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		key := fmt.Sprintf("%s|%s|local:%s", r.TaskID, r.DepType, r.DependsOnTaskID)
		if r.DependsOnExternal != "" {
			key = fmt.Sprintf("%s|%s|ext:%s", r.TaskID, r.DepType, r.DependsOnExternal)
		}
		return putKeyed("task_dependencies", key, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_dependencies: %w", err)
	}

	// 5. memories
	if err := scanPGQuery(ctx, tx, `
		SELECT key, value, updated_by, created_at, updated_at
		FROM qm_core.memories ORDER BY key ASC`, func(rows pgx.Rows) error {
		var r divMemoryRow
		if err := rows.Scan(&r.Key, &r.Value, &r.UpdatedBy, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("memories", r.Key, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.memories: %w", err)
	}

	// 6 & 7. events & event_log_meta
	legacyEpoch := ""
	if plan.SourceEventMeta != nil {
		legacyEpoch = plan.SourceEventMeta.Epoch
	}
	baseEventSeqs := make(map[int64]bool, len(plan.Events))
	for _, ev := range plan.Events {
		baseEventSeqs[ev.Seq] = true
	}
	commonBaseEpoch := ""
	commonBaseEpochCount := 0
	commonBaseEpochOK := true

	if err := scanPGQuery(ctx, tx, `
		SELECT seq, event_id, lineage, epoch, kind, audience, audiences,
		       COALESCE(task_id, ''), run_id, actor, payload, created_at
		FROM qm_core.events ORDER BY seq ASC`, func(rows pgx.Rows) error {
		var r divEventRow
		var epoch string
		var payloadRaw []byte
		var audiences []string
		if err := rows.Scan(
			&r.Seq, &r.EventID, &r.Lineage, &epoch, &r.Kind, &r.Audience, &audiences,
			&r.TaskID, &r.RunID, &r.Actor, &payloadRaw, &r.CreatedAt,
		); err != nil {
			return err
		}
		payloadDoc, err := canonJSONRaw(payloadRaw)
		if err != nil {
			return err
		}
		r.Audiences = nonNilStrs(audiences)
		r.Payload = payloadDoc
		r.CreatedAt = normTime(r.CreatedAt)
		r.EpochValid = isValidImportEventEpoch(epoch, schemaEpoch, legacyEpoch)
		if baseEventSeqs[r.Seq] {
			commonBaseEpochCount++
			if !r.EpochValid {
				commonBaseEpochOK = false
			} else if commonBaseEpoch == "" {
				commonBaseEpoch = epoch
			} else if commonBaseEpoch != epoch {
				commonBaseEpochOK = false
			}
		}
		return putKeyed("events", strconv.FormatInt(r.Seq, 10), r)
	}); err != nil {
		return fmt.Errorf("load qm_core.events: %w", err)
	}

	{
		var r divEventMetaRow
		var epoch string
		err := tx.QueryRow(ctx, `
			SELECT lineage, epoch, floor_seq, notify_count, notify_synced_seq
			FROM qm_core.event_log_meta WHERE id = 1`).Scan(
			&r.Lineage, &epoch, &r.FloorSeq, &r.NotifyCount, &r.NotifySyncedSeq,
		)
		if err == nil {
			r.EpochValid = isValidImportEventEpoch(epoch, schemaEpoch, legacyEpoch)
			if len(plan.Events) > 0 && commonBaseEpochCount == len(plan.Events) && commonBaseEpochOK && commonBaseEpoch != "" {
				r.EpochValid = r.EpochValid && (epoch == commonBaseEpoch)
			}
			if perr := putKeyed("event_log_meta", "1", r); perr != nil {
				return perr
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.event_log_meta: %w", err)
		}
	}

	// 8 & 9. delegations & delegation_events
	if err := scanPGQuery(ctx, tx, `
		SELECT id, COALESCE(client_key, ''), goal, COALESCE(task_id, ''), created_by,
		       state, terminal, canceled, notified, summary, beads, error_text,
		       result_json, deadline, created_at, updated_at, finished_at
		FROM qm_core.delegations ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divDelegationRow
		var beads []string
		var resRaw []byte
		var deadline, finished *time.Time
		if err := rows.Scan(
			&r.ID, &r.ClientKey, &r.Goal, &r.TaskID, &r.CreatedBy,
			&r.State, &r.Terminal, &r.Canceled, &r.Notified, &r.Summary, &beads, &r.ErrorText,
			&resRaw, &deadline, &r.CreatedAt, &r.UpdatedAt, &finished,
		); err != nil {
			return err
		}
		resDoc, err := canonJSONRaw(resRaw)
		if err != nil {
			return err
		}
		r.Beads = nonNilStrs(beads)
		r.Result = resDoc
		r.Deadline = normTimePtr(deadline)
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		r.FinishedAt = normTimePtr(finished)
		return putKeyed("delegations", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.delegations: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT delegation_id, at, state, canceled, notified, amended, summary,
		       beads, error_text, by_actor, result_json
		FROM qm_core.delegation_events ORDER BY delegation_id ASC, id ASC`, func(rows pgx.Rows) error {
		var r divDelegationEventRow
		var beads []string
		var resRaw []byte
		if err := rows.Scan(
			&r.DelegationID, &r.At, &r.State, &r.Canceled, &r.Notified, &r.Amended,
			&r.Summary, &beads, &r.ErrorText, &r.ByActor, &resRaw,
		); err != nil {
			return err
		}
		resDoc, err := canonJSONRaw(resRaw)
		if err != nil {
			return err
		}
		r.At = normTime(r.At)
		r.Beads = nonNilStrs(beads)
		r.Result = resDoc
		return appendOrdered("delegation_events", r.DelegationID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.delegation_events: %w", err)
	}

	// 10-13. jobs, job_events, job_answer_claims, task_holds
	if err := scanPGQuery(ctx, tx, `
		SELECT id, client_key, verb, target, COALESCE(task_id, ''), request_json,
		       state, terminal, canceled, attempts, result_json, created_at, updated_at, finished_at
		FROM qm_core.jobs ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divJobRow
		var reqRaw, resRaw []byte
		var finished *time.Time
		if err := rows.Scan(
			&r.ID, &r.ClientKey, &r.Verb, &r.Target, &r.TaskID, &reqRaw,
			&r.State, &r.Terminal, &r.Canceled, &r.Attempts, &resRaw,
			&r.CreatedAt, &r.UpdatedAt, &finished,
		); err != nil {
			return err
		}
		var err error
		if r.Request, err = canonJSONRaw(reqRaw); err != nil {
			return err
		}
		if r.Result, err = canonJSONRaw(resRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		r.FinishedAt = normTimePtr(finished)
		return putKeyed("jobs", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.jobs: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT job_id, kind, payload, created_at
		FROM qm_core.job_events ORDER BY job_id ASC, id ASC`, func(rows pgx.Rows) error {
		var r divJobEventRow
		var raw []byte
		if err := rows.Scan(&r.JobID, &r.Kind, &raw, &r.CreatedAt); err != nil {
			return err
		}
		var err error
		if r.Payload, err = canonJSONRaw(raw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return appendOrdered("job_events", r.JobID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.job_events: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT claim_digest, kind, hash, job_id, task_id, claimed_at
		FROM qm_core.job_answer_claims ORDER BY claim_digest ASC`, func(rows pgx.Rows) error {
		var r divJobClaimRow
		if err := rows.Scan(&r.ClaimDigest, &r.Kind, &r.Hash, &r.JobID, &r.TaskID, &r.ClaimedAt); err != nil {
			return err
		}
		r.ClaimedAt = normTime(r.ClaimedAt)
		return putKeyed("job_answer_claims", r.ClaimDigest, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.job_answer_claims: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, COALESCE(job_id, ''), reason, by_actor, created_at
		FROM qm_core.task_holds ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divTaskHoldRow
		if err := rows.Scan(&r.TaskID, &r.JobID, &r.Reason, &r.ByActor, &r.CreatedAt); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("task_holds", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.task_holds: %w", err)
	}

	// 14. idempotency_keys
	if err := scanPGQuery(ctx, tx, `
		SELECT family, client_key, version, request_digest, object_id, state, result_json, created_at, done_at
		FROM qm_core.idempotency_keys ORDER BY family ASC, client_key ASC`, func(rows pgx.Rows) error {
		var r divIdemKeyRow
		var resRaw []byte
		var doneAt *time.Time
		if err := rows.Scan(
			&r.Family, &r.ClientKey, &r.Version, &r.RequestDigest, &r.ObjectID,
			&r.State, &resRaw, &r.CreatedAt, &doneAt,
		); err != nil {
			return err
		}
		var err error
		if r.Result, err = canonJSONRaw(resRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.DoneAt = normTimePtr(doneAt)
		return putKeyed("idempotency_keys", r.Family+"/"+r.ClientKey, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.idempotency_keys: %w", err)
	}

	// 15-17. outbox_messages (all rows incl. delivered), outbox_channel_cursors, outbox_ledger_entries
	if err := scanPGQuery(ctx, tx, `
		SELECT host, agent_name, kind, body, delivered_at
		FROM qm_core.outbox_messages ORDER BY host ASC, agent_name ASC, kind ASC, id ASC`, func(rows pgx.Rows) error {
		var r divOutboxMsgRow
		var delAt *time.Time
		if err := rows.Scan(&r.Host, &r.AgentName, &r.Kind, &r.Body, &delAt); err != nil {
			return err
		}
		r.Delivered = delAt != nil
		r.DeliveredAt = normTimePtr(delAt)
		return appendOrdered("outbox_messages", r.Host+"/"+r.AgentName+"/"+r.Kind, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.outbox_messages: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT channel, cursor, updated_at
		FROM qm_core.outbox_channel_cursors ORDER BY channel ASC`, func(rows pgx.Rows) error {
		var r divOutboxCursorRow
		if err := rows.Scan(&r.Channel, &r.Cursor, &r.UpdatedAt); err != nil {
			return err
		}
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("outbox_channel_cursors", r.Channel, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.outbox_channel_cursors: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT channel, item_id, last_reported_status, first_reported_at, last_reported_at, day_count, content_hash
		FROM qm_core.outbox_ledger_entries ORDER BY channel ASC, item_id ASC`, func(rows pgx.Rows) error {
		var r divOutboxLedgerRow
		if err := rows.Scan(&r.Channel, &r.ItemID, &r.LastReportedStatus, &r.FirstReportedAt, &r.LastReportedAt, &r.DayCount, &r.ContentHash); err != nil {
			return err
		}
		r.FirstReportedAt = normTime(r.FirstReportedAt)
		r.LastReportedAt = normTime(r.LastReportedAt)
		return putKeyed("outbox_ledger_entries", r.Channel+"/"+r.ItemID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.outbox_ledger_entries: %w", err)
	}

	// 18-19. review_loops & review_rounds
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, COALESCE(reviewer_task_id, ''), reviewer_role, reviewer_spawned,
		       spawned_reviewers, pending_resolve_tasks, max_rounds, state, current_round,
		       last_head_sha, passed_head_sha, notified_head_sha, skipped_head_sha, skipped_gate,
		       escalated_at, escalated_why, updated_at
		FROM qm_core.review_loops ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divReviewLoopRow
		var spawned, pending []string
		var escAt *time.Time
		if err := rows.Scan(
			&r.TaskID, &r.ReviewerTaskID, &r.ReviewerRole, &r.ReviewerSpawned,
			&spawned, &pending, &r.MaxRounds, &r.State, &r.CurrentRound,
			&r.LastHeadSHA, &r.PassedHeadSHA, &r.NotifiedHeadSHA, &r.SkippedHeadSHA, &r.SkippedGate,
			&escAt, &r.EscalatedWhy, &r.UpdatedAt,
		); err != nil {
			return err
		}
		r.SpawnedReviewers = nonNilStrs(spawned)
		r.PendingResolveTasks = nonNilStrs(pending)
		r.EscalatedAt = normTimePtr(escAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("review_loops", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.review_loops: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role,
		       matched_security_paths, requested_at, requested_by, verdict, summary,
		       findings_json, later_items, verdict_at, verdict_by, routed_at, route_result
		FROM qm_core.review_rounds ORDER BY task_id ASC, round ASC`, func(rows pgx.Rows) error {
		var r divReviewRoundRow
		var secPaths, later []string
		var fRaw []byte
		var vAt, rAt *time.Time
		if err := rows.Scan(
			&r.TaskID, &r.Round, &r.HeadSHA, &r.PRURL, &r.ReviewerTaskID, &r.ReviewerRole,
			&secPaths, &r.RequestedAt, &r.RequestedBy, &r.Verdict, &r.Summary,
			&fRaw, &later, &vAt, &r.VerdictBy, &rAt, &r.RouteResult,
		); err != nil {
			return err
		}
		var err error
		if r.Findings, err = canonJSONRaw(fRaw); err != nil {
			return err
		}
		r.MatchedSecurityPaths = nonNilStrs(secPaths)
		r.LaterItems = nonNilStrs(later)
		r.RequestedAt = normTime(r.RequestedAt)
		r.VerdictAt = normTimePtr(vAt)
		r.RoutedAt = normTimePtr(rAt)
		return putKeyed("review_rounds", fmt.Sprintf("%s#%d", r.TaskID, r.Round), r)
	}); err != nil {
		return fmt.Errorf("load qm_core.review_rounds: %w", err)
	}

	// 20-24. verify_marks, verify_repos, distill_proposals, distill_scan_state, friction_reports
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, task_updated_at, linear_updated, prs_fingerprint, main_head_sha,
		       description_snap, inputs_json, evidence_json, line, acted, rejected,
		       rejected_count, full_at, checked_at
		FROM qm_core.verify_marks ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divVerifyMarkRow
		var inRaw, evRaw []byte
		var rej []string
		if err := rows.Scan(
			&r.TaskID, &r.TaskUpdatedAt, &r.LinearUpdated, &r.PRsFingerprint, &r.MainHeadSHA,
			&r.DescriptionSnap, &inRaw, &evRaw, &r.Line, &r.Acted, &rej,
			&r.RejectedCount, &r.FullAt, &r.CheckedAt,
		); err != nil {
			return err
		}
		var err error
		if r.Inputs, err = canonJSONRaw(inRaw); err != nil {
			return err
		}
		if r.Evidence, err = canonJSONRaw(evRaw); err != nil {
			return err
		}
		r.Rejected = nonNilStrs(rej)
		r.TaskUpdatedAt = normTime(r.TaskUpdatedAt)
		r.FullAt = normTime(r.FullAt)
		r.CheckedAt = normTime(r.CheckedAt)
		return putKeyed("verify_marks", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.verify_marks: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT repo_slug, head_sha, searched_at
		FROM qm_core.verify_repos ORDER BY repo_slug ASC`, func(rows pgx.Rows) error {
		var r divVerifyRepoRow
		if err := rows.Scan(&r.RepoSlug, &r.HeadSHA, &r.SearchedAt); err != nil {
			return err
		}
		r.SearchedAt = normTime(r.SearchedAt)
		return putKeyed("verify_repos", r.RepoSlug, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.verify_repos: %w", err)
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT id, kind, status, class, signal, normalized_key, summary, occurrences,
		       first_seen, last_seen, source_tasks, evidence, seen_fingerprints, action_json,
		       approved_at, approved_by, approved_via, applied_at, applied_result,
		       dismissed_at, dismissed_by, dismissed_via, dismiss_reason
		FROM qm_core.distill_proposals ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divDistillProposalRow
		var src, ev, fps []string
		var actRaw []byte
		var appAt, aplAt, disAt *time.Time
		if err := rows.Scan(
			&r.ID, &r.Kind, &r.Status, &r.Class, &r.Signal, &r.NormalizedKey, &r.Summary, &r.Occurrences,
			&r.FirstSeen, &r.LastSeen, &src, &ev, &fps, &actRaw,
			&appAt, &r.ApprovedBy, &r.ApprovedVia, &aplAt, &r.AppliedResult,
			&disAt, &r.DismissedBy, &r.DismissedVia, &r.DismissReason,
		); err != nil {
			return err
		}
		var err error
		if r.Action, err = canonJSONRaw(actRaw); err != nil {
			return err
		}
		r.SourceTasks = nonNilStrs(src)
		r.Evidence = nonNilStrs(ev)
		r.SeenFingerprints = nonNilStrs(fps)
		r.FirstSeen = normTime(r.FirstSeen)
		r.LastSeen = normTime(r.LastSeen)
		r.ApprovedAt = normTimePtr(appAt)
		r.AppliedAt = normTimePtr(aplAt)
		r.DismissedAt = normTimePtr(disAt)
		return putKeyed("distill_proposals", r.ID, r)
	}); err != nil {
		return fmt.Errorf("load qm_core.distill_proposals: %w", err)
	}

	{
		var scanAt *time.Time
		err := tx.QueryRow(ctx, `SELECT last_scan_at FROM qm_core.distill_scan_state WHERE id = 1`).Scan(&scanAt)
		if err == nil {
			if perr := putKeyed("distill_scan_state", "1", divDistillScanRow{LastScanAt: normTimePtr(scanAt)}); perr != nil {
				return perr
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load qm_core.distill_scan_state: %w", err)
		}
	}

	if err := scanPGQuery(ctx, tx, `
		SELECT at, category, summary, detail, tool, COALESCE(task_id, ''), role, source, fingerprint
		FROM qm_core.friction_reports ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divFrictionRow
		if err := rows.Scan(&r.At, &r.Category, &r.Summary, &r.Detail, &r.Tool, &r.TaskID, &r.Role, &r.Source, &r.Fingerprint); err != nil {
			return err
		}
		r.At = normTime(r.At)
		return appendOrdered("friction_reports", "", r)
	}); err != nil {
		return fmt.Errorf("load qm_core.friction_reports: %w", err)
	}
	return nil
}

func scanPGQuery(ctx context.Context, tx pgx.Tx, query string, fn func(pgx.Rows) error) error {
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
