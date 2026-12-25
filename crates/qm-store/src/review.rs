use std::collections::HashMap;
use std::time::{Duration, SystemTime};

use qm_core::{
    advisory_lock_id, authorize_review_action_with_session, enumerate_criteria,
    evaluation_context_digest, format_system_time_rfc3339, mint_protocol_id, require_head_sha,
    require_task_id, review_round_key, truncate_to_micros, validate_distinct_reviewer_actor,
    validate_message_text, validate_within_bounds, AwaitingAttestationTask, CloseOutcome,
    CloseResult, DomainError, EscalationReason, EvaluateCloseInput, EvaluationRecord, Message,
    PendingAttestation, RequestReviewInput, RequestReviewOutcome, RequestReviewResult,
    ReviewAskInput, ReviewAskResult, ReviewFinding, ReviewLoop, ReviewLoopStatus,
    ReviewLoopSummary, ReviewRound, ReviewVerdict, ReviewVerdictInput, ReviewVerdictResult,
    TaskNote, TaskStatus, DEFAULT_REVIEWER_ROLE, DEFAULT_REVIEW_MAX_ROUNDS,
    ESCALATION_AWAITING_ATTESTATION, EVENT_MESSAGE_SENT, EVENT_REVIEW_ESCALATED,
    EVENT_REVIEW_REQUESTED, EVENT_REVIEW_VERDICT, MESSAGE_MAX_BODY_CHARS,
    MESSAGE_MAX_DEFAULT_CHARS, MSG_KIND_REVIEW_QUESTION, MSG_KIND_TELL, MSG_STATE_OPEN,
    QUESTION_MIN_WITHIN_SECS, REVIEW_QUESTION_DEFAULT_ACTION, REVIEW_QUESTION_DEFAULT_WITHIN_SECS,
    REVIEW_QUESTION_MAX_WITHIN_SECS, REVIEW_STATE_CAN_MERGE, REVIEW_STATE_CHANGES_REQUESTED,
    REVIEW_STATE_ESCALATED, REVIEW_STATE_PENDING, REVIEW_VERDICT_CANNOT_MERGE,
    REVIEW_VERDICT_CAN_MERGE, ROUTE_RESULT_ATTESTED_CLOSED, ROUTE_RESULT_AWAITING_ATTESTATION,
    ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_ESCALATED_MAX_ROUNDS, ROUTE_RESULT_GATE_FAILED,
    ROUTE_RESULT_OPERATOR_CLOSED, ROUTE_RESULT_STANDING_FAILURE, ROUTE_RESULT_VERIFIED_CLOSED,
    ROUTE_RESULT_WEAK_CRITERIA,
};
use serde_json::json;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::close::evaluate_close_in_tx;
use crate::dispatch::load_latest_dispatch_by_mode_tx;
use crate::error::StoreError;
use crate::messages::{
    fetch_message_by_round_key_tx, insert_message_tx, settle_overdue_messages_tx,
    InsertMessageParams,
};
use crate::store::Store;
use crate::submit::{load_evidence_pointers_tx, resolve_required_session_tx};
use crate::write::{append_event_tx, WriteStore};

impl Store {
    /// Reads the complete review loop and round history (including any Part 3
    /// `review_question` exchanges with lazy deadline projection) for `task_id`.
    pub async fn review_loop(&self, task_id: &str) -> Result<Option<ReviewLoop>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_review_loop(&mut client, task_id, self.now()).await
    }

    /// Lists review loops across the store (non-closed tasks by default).
    pub async fn list_review_loops(
        &self,
        include_closed: bool,
    ) -> Result<Vec<ReviewLoopSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_review_loop_summaries(&mut client, include_closed).await
    }
}

impl WriteStore {
    pub async fn review_loop(&self, task_id: &str) -> Result<Option<ReviewLoop>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_review_loop(&mut client, task_id, self.now()).await
    }

    pub async fn list_review_loops(
        &self,
        include_closed: bool,
    ) -> Result<Vec<ReviewLoopSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_review_loop_summaries(&mut client, include_closed).await
    }

    /// Opens (or idempotently reuses) a review round for `task_id` at `head_sha`.
    ///
    /// Guarantees:
    /// - Refuses closed tasks.
    /// - Refuses self-review: `reviewer_actor` must be distinct from the task's
    ///   `claimed_by` and latest `work`-mode dispatch actor.
    /// - Never clears or steals the task's existing work claim (`claimed_by`).
    /// - Deduplicates by `head_sha`: pending round for same SHA is reused;
    ///   already-passed SHA returns `AlreadyPassed`; previously failed SHA is
    ///   refused until new work/evidence produces a new SHA.
    /// - Respects optional `max_rounds` cap (`escalated` loops require `--reset`).
    pub async fn request_review_round(
        &self,
        input: &RequestReviewInput,
    ) -> Result<RequestReviewResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let head_sha = require_head_sha(&input.head_sha)?;
        let pr_url = input.pr_url.trim().to_string();
        let reviewer_role = if input.reviewer_role.trim().is_empty() {
            DEFAULT_REVIEWER_ROLE.to_string()
        } else {
            input.reviewer_role.trim().to_string()
        };
        let requested_by = input.requested_by.trim().to_string();
        if let Some(cap) = input.max_rounds {
            if cap < 0 {
                return Err(DomainError::InvalidInput(
                    "max_rounds must be non-negative".to_string(),
                )
                .into());
            }
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin request_review_round transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;

        // Match add_note / close lock ordering: task_notes advisory lock first.
        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for review request",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status, claimed_by FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for review request",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);
        let claimed_by: String = task_row.get(1);
        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot request review on closed task {task_id}"
            )));
        }

        // Enforce self-review refusal against both claimed_by and latest work dispatch actor
        // plus any presented QM_SESSION_TOKEN.
        let work_dispatch_actor = load_latest_work_dispatch_actor_tx(&tx, &task_id).await?;
        let reviewer_actor = authorize_review_action_with_session(
            &task_id,
            None,
            &input.reviewer_actor,
            &claimed_by,
            work_dispatch_actor.as_deref(),
            session.as_ref(),
        )
        .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;

        // Settle any overdue sibling messages touching this task lazily.
        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        let existing = load_review_loop_tx(&tx, &task_id, now).await?;

        if let Some(ref lp) = existing {
            if lp.state == REVIEW_STATE_ESCALATED && !input.reset {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "review loop for {task_id} is escalated ({}); pass --reset to start a fresh cycle",
                    if lp.escalated_why.is_empty() {
                        "needs operator"
                    } else {
                        lp.escalated_why.as_str()
                    }
                )));
            }

            if !input.reset {
                if lp.state == REVIEW_STATE_PENDING {
                    if let Some(pending) = lp.pending_round() {
                        if pending.head_sha == head_sha {
                            let round_clone = pending.clone();
                            let loop_clone = lp.clone();
                            tx.commit().await.map_err(|source| StoreError::Query {
                                context: "commit reused pending review round",
                                source,
                            })?;
                            return Ok(RequestReviewResult {
                                outcome: RequestReviewOutcome::ReusedPending,
                                loop_state: loop_clone,
                                round: round_clone,
                            });
                        }
                        tx.rollback().await.ok();
                        return Err(StoreError::Conflict(format!(
                            "review round {} on {task_id} is still pending at head {}; record its verdict before opening a new round",
                            pending.round, pending.head_sha
                        )));
                    }
                }
                if let Some(existing_round) =
                    lp.rounds.iter().rev().find(|r| r.head_sha == head_sha)
                {
                    if existing_round.verdict == REVIEW_VERDICT_CAN_MERGE {
                        let round_clone = existing_round.clone();
                        let loop_clone = lp.clone();
                        tx.commit().await.map_err(|source| StoreError::Query {
                            context: "commit already passed review round",
                            source,
                        })?;
                        return Ok(RequestReviewResult {
                            outcome: RequestReviewOutcome::AlreadyPassed,
                            loop_state: loop_clone,
                            round: round_clone,
                        });
                    }
                    if existing_round.verdict == REVIEW_VERDICT_CANNOT_MERGE {
                        tx.rollback().await.ok();
                        return Err(StoreError::Conflict(format!(
                            "head {head_sha} on {task_id} already received cannot_merge in round {}; make new changes/evidence before requesting another review",
                            existing_round.round
                        )));
                    }
                }
            }
        }

        let effective_max_rounds = match (existing.as_ref(), input.max_rounds, input.reset) {
            (Some(_), Some(cap), true) => cap,
            (Some(lp), None, true) => {
                if lp.max_rounds > 0 {
                    lp.max_rounds
                } else {
                    DEFAULT_REVIEW_MAX_ROUNDS
                }
            }
            (Some(lp), Some(cap), false) if lp.max_rounds == 0 => cap,
            (Some(lp), _, false) => lp.max_rounds,
            (None, Some(cap), _) => cap,
            (None, None, _) => DEFAULT_REVIEW_MAX_ROUNDS,
        };

        let next_round: i32 = match &existing {
            Some(lp) => lp.rounds.iter().map(|r| r.round).max().unwrap_or(0) + 1,
            None => 1,
        };

        if existing.is_none() {
            tx.execute(
                "INSERT INTO qm.review_loops ( \
                     task_id, reviewer_role, reviewer_spawned, spawned_reviewers, \
                     max_rounds, state, current_round, last_head_sha, updated_at \
                 ) VALUES ($1, $2, TRUE, ARRAY[$3]::text[], $4, $5, $6, $7, $8)",
                &[
                    &task_id,
                    &reviewer_role,
                    &reviewer_actor,
                    &effective_max_rounds,
                    &REVIEW_STATE_PENDING,
                    &next_round,
                    &head_sha,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.review_loops",
                source,
            })?;
        } else {
            // If --reset is used against an identical head_sha that appeared in a prior cycle,
            // refuse only if the UNIQUE(task_id, head_sha) constraint would collide; otherwise
            // clear escalation fields and advance round cleanly.
            let mut spawned = existing
                .as_ref()
                .map(|lp| lp.spawned_reviewers.clone())
                .unwrap_or_default();
            if !spawned.iter().any(|a| a == &reviewer_actor) {
                spawned.push(reviewer_actor.clone());
            }
            tx.execute(
                "UPDATE qm.review_loops \
                 SET reviewer_role = $2, \
                     reviewer_spawned = TRUE, \
                     spawned_reviewers = $3, \
                     max_rounds = $4, \
                     state = $5, \
                     current_round = $6, \
                     last_head_sha = $7, \
                     escalated_at = NULL, \
                     escalated_why = '', \
                     escalation_reason = '', \
                     updated_at = $8 \
                 WHERE task_id = $1",
                &[
                    &task_id,
                    &reviewer_role,
                    &spawned,
                    &effective_max_rounds,
                    &REVIEW_STATE_PENDING,
                    &next_round,
                    &head_sha,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update qm.review_loops for new round",
                source,
            })?;
        }

        // Handle UNIQUE(task_id, head_sha) if resetting an escalated loop on the same SHA.
        if input.reset {
            let collides = tx
                .query_opt(
                    "SELECT id FROM qm.review_rounds WHERE task_id = $1 AND head_sha = $2",
                    &[&task_id, &head_sha],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "check existing head_sha on review reset",
                    source,
                })?;
            if collides.is_some() {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "head {head_sha} was already reviewed on {task_id}; supply a new commit/evidence head SHA after --reset"
                )));
            }
        }

        tx.execute(
            "INSERT INTO qm.review_rounds ( \
                 task_id, round, head_sha, pr_url, reviewer_role, \
                 requested_at, requested_by \
             ) VALUES ($1, $2, $3, $4, $5, $6, $7)",
            &[
                &task_id,
                &next_round,
                &head_sha,
                &pr_url,
                &reviewer_role,
                &now,
                &requested_by,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.review_rounds",
            source,
        })?;

        // Operational review requests live solely in qm.review_rounds + qm.events (T2.3).
        append_event_tx(
            &tx,
            EVENT_REVIEW_REQUESTED,
            "task",
            &task_id,
            &requested_by,
            &json!({
                "round": next_round,
                "max_rounds": effective_max_rounds,
                "head_sha": head_sha,
                "reviewer_actor": reviewer_actor,
                "reviewer_role": reviewer_role,
                "pr_url": pr_url,
                "reset": input.reset,
            }),
            now,
        )
        .await?;

        tx.execute(
            "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch task updated_at on review request",
            source,
        })?;

        let loop_state = load_review_loop_tx(&tx, &task_id, now)
            .await?
            .expect("review loop was just inserted");
        let round = loop_state
            .rounds
            .iter()
            .find(|r| r.round == next_round)
            .cloned()
            .expect("review round was just inserted");

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit request_review_round transaction",
            source,
        })?;

        Ok(RequestReviewResult {
            outcome: RequestReviewOutcome::Created,
            loop_state,
            round,
        })
    }

    /// Records the single allowed reviewer-asks-before-flagging question in
    /// `qm.messages` for `task_id`'s active pending review round.
    ///
    /// Enforces:
    /// - Active pending review round exists.
    /// - Reviewer actor is distinct from the task's worker/dispatch actor.
    /// - At most ONE `review_question` per review round (backed by DB unique index).
    /// - Mandatory `--flagging` text and default (default: `"I'll flag it as written"`).
    pub async fn ask_review_question(
        &self,
        input: &ReviewAskInput,
    ) -> Result<ReviewAskResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let question = validate_message_text("question", &input.question, MESSAGE_MAX_BODY_CHARS)?;
        let flagging = validate_message_text("flagging", &input.flagging, MESSAGE_MAX_BODY_CHARS)?;
        let default_raw = input
            .default_action
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(REVIEW_QUESTION_DEFAULT_ACTION);
        let default_action =
            validate_message_text("default", default_raw, MESSAGE_MAX_DEFAULT_CHARS)?;
        let within = validate_within_bounds(
            "within",
            input
                .within_seconds
                .unwrap_or(REVIEW_QUESTION_DEFAULT_WITHIN_SECS),
            QUESTION_MIN_WITHIN_SECS,
            REVIEW_QUESTION_MAX_WITHIN_SECS,
        )?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let deadline_at = truncate_to_micros(now + Duration::from_secs(within as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin ask_review_question transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;

        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for review ask",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status, claimed_by FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for review ask",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);
        let claimed_by: String = task_row.get(1);
        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot ask review question on closed task {task_id}"
            )));
        }

        let work_dispatch_actor = load_latest_work_dispatch_actor_tx(&tx, &task_id).await?;
        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        let loop_state = load_review_loop_tx(&tx, &task_id, now).await?;
        let Some(lp) = loop_state else {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "task {task_id} has no active review round; start a review round first"
            )));
        };
        let Some(pending) = lp.pending_round().cloned() else {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "task {task_id} has no pending review round waiting on a verdict (current state: {})",
                lp.state
            )));
        };

        let reviewer_actor = authorize_review_action_with_session(
            &task_id,
            Some(pending.round),
            &input.reviewer_actor,
            &claimed_by,
            work_dispatch_actor.as_deref(),
            session.as_ref(),
        )
        .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;

        let rkey = review_round_key(
            &task_id,
            pending.round,
            &pending.head_sha,
            &pending.requested_at,
        );
        if let Some(existing_q) = fetch_message_by_round_key_tx(&tx, &rkey, now).await? {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "review round {} on {task_id} already used its one question ({}, state={})",
                pending.round, existing_q.id, existing_q.effective_state
            )));
        }

        let msg_id = mint_protocol_id("msg")?;
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_REVIEW_QUESTION,
                state: MSG_STATE_OPEN,
                from_task_id: None,
                from_actor: &reviewer_actor,
                to_task_id: &task_id,
                reply_to_id: None,
                body: &question,
                default_action: &default_action,
                deadline_at: Some(deadline_at),
                lease_resource: "",
                lease_id: "",
                round_key: &rkey,
                metadata: &json!({
                    "flagging": flagging,
                    "round": pending.round,
                    "head_sha": pending.head_sha,
                    "within_seconds": within,
                }),
                now,
            },
        )
        .await?;

        let deadline_str = format_system_time_rfc3339(deadline_at);

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &reviewer_actor,
            &json!({
                "kind": MSG_KIND_REVIEW_QUESTION,
                "to_task_id": task_id,
                "round": pending.round,
                "head_sha": pending.head_sha,
                "round_key": rkey,
                "deadline_at": deadline_str,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit ask_review_question transaction",
            source,
        })?;

        Ok(ReviewAskResult {
            message: msg,
            round: pending.round,
            head_sha: pending.head_sha,
            note_seq: None,
        })
    }

    /// Consumes a reviewer's Phase 3 `EvaluationInput` (`close --eval` shape),
    /// enforces self-review refusal, records the close verdict / verification
    /// event via Phase 3's exact evaluation path, synchronizes any pending
    /// `qm.review_loops` / `qm.review_rounds` row (citing any Part 3
    /// `review_question` exchange beside the verdict), routes failed feedback
    /// to the worker via Part 3 `tell`, and routes unverifiable criteria
    /// strictly to the operator (never auto-attested, never routed to worker).
    pub async fn submit_review_verdict(
        &self,
        input: &ReviewVerdictInput,
    ) -> Result<ReviewVerdictResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim().to_string();
        let expected_head = match input
            .head_sha
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            Some(sha) => Some(require_head_sha(sha)?),
            None => None,
        };
        let mut evaluation = input.evaluation.clone();
        if let Some(ref weak_override) = input.weak_override {
            if evaluation.weak.is_some() {
                return Err(DomainError::InvalidInput(
                    "weak criteria specified both in evaluation JSON and via --weak".to_string(),
                )
                .into());
            }
            evaluation.weak = Some(weak_override.clone());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin submit_review_verdict transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;

        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for review verdict",
                source,
            })?;

        // Settle overdue messages touching this task before checking round question/verdict.
        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        // If a pending round exists, enforce round binding on reviewer session tokens
        // and verify exact head match when --head was supplied.
        let mut pending_round_num = None;
        if let Some(lp) = load_review_loop_tx(&tx, &task_id, now).await? {
            if let Some(pending) = lp.pending_round() {
                pending_round_num = Some(pending.round);
                if let Some(ref want_head) = expected_head {
                    if pending.head_sha != *want_head {
                        tx.rollback().await.ok();
                        return Err(StoreError::Conflict(format!(
                            "pending review round {} on {task_id} is for head {}, not {want_head}",
                            pending.round, pending.head_sha
                        )));
                    }
                }
            }
        }

        if let Some(ref sess) = session {
            let task_claimed: Option<String> = tx
                .query_opt("SELECT claimed_by FROM qm.tasks WHERE id = $1", &[&task_id])
                .await
                .map_err(|source| StoreError::Query {
                    context: "read task claimed_by for session check",
                    source,
                })?
                .map(|r| r.get(0));
            let claimed_by = task_claimed.unwrap_or_default();
            let work_actor = load_latest_work_dispatch_actor_tx(&tx, &task_id).await?;
            let _ = authorize_review_action_with_session(
                &task_id,
                pending_round_num,
                &actor,
                &claimed_by,
                work_actor.as_deref(),
                Some(sess),
            )
            .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;
        }

        let eval_input = EvaluateCloseInput {
            task_id: task_id.clone(),
            actor: actor.clone(),
            reason: input.reason.clone(),
            evaluation,
            session_token: input.session_token.clone(),
            now: Some(now),
        };
        let close_res = evaluate_close_in_tx(&tx, &eval_input, false).await?;

        let sync = sync_pending_review_round_tx(
            &tx,
            &task_id,
            &actor,
            &input.summary,
            &input.later_items,
            &close_res,
            now,
        )
        .await?;

        let loop_state = load_review_loop_tx(&tx, &task_id, now).await?;
        let round = sync.updated_round_num.and_then(|num| {
            loop_state
                .as_ref()
                .and_then(|lp| lp.rounds.iter().find(|r| r.round == num).cloned())
        });

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit submit_review_verdict transaction",
            source,
        })?;

        Ok(ReviewVerdictResult {
            routed_to_operator: close_res.outcome == CloseOutcome::Unverifiable
                && close_res.pending_attestation.is_some(),
            close: close_res,
            loop_state,
            round,
            question: sync.question,
            feedback_message: sync.feedback_message,
        })
    }

    /// Bounces a task back to the worker immediately when deterministic
    /// pre-review conformance gates fail at `head_sha`, without opening or
    /// dispatching an LLM reviewer pane. Sends a `tell` feedback message with
    /// the failed gate summaries and artifact IDs so the worker receives them
    /// via hook/doorbell on its next turn.
    pub async fn record_review_gate_bounce(
        &self,
        task_id: &str,
        head_sha: &str,
        actor: &str,
        failed_gates: &[String],
        artifact_ids: &[String],
        now: Option<SystemTime>,
    ) -> Result<Message, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let head_sha = require_head_sha(head_sha)?;
        let actor = if actor.trim().is_empty() {
            "review-gate"
        } else {
            actor.trim()
        };
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_review_gate_bounce transaction",
                source,
            })?;

        let exists = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for gate bounce",
                source,
            })?;
        let Some(row) = exists else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = row.get(0);
        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot record gate failure on closed task {task_id}"
            )));
        }

        let mut body = format!(
            "Pre-review deterministic gate(s) failed at head {head_sha} (LLM reviewer not dispatched):"
        );
        for g in failed_gates {
            body.push_str("\n- ");
            body.push_str(g.trim());
        }
        if !artifact_ids.is_empty() {
            body.push_str(&format!("\nArtifacts: {}", artifact_ids.join(", ")));
        }

        let msg_id = self.next_protocol_id("msg")?;
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_TELL,
                state: MSG_STATE_OPEN,
                from_task_id: None,
                from_actor: actor,
                to_task_id: &task_id,
                reply_to_id: None,
                body: &body,
                default_action: "",
                deadline_at: None,
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &json!({
                    "source": "review_gate",
                    "head_sha": head_sha,
                    "route_result": ROUTE_RESULT_GATE_FAILED,
                    "failed_gates": failed_gates,
                    "artifact_ids": artifact_ids,
                }),
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            actor,
            &json!({
                "kind": MSG_KIND_TELL,
                "to_task_id": task_id,
                "source": "review_gate",
                "head_sha": head_sha,
                "route_result": ROUTE_RESULT_GATE_FAILED,
            }),
            now,
        )
        .await?;

        tx.execute(
            "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch task updated_at after gate bounce",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_review_gate_bounce transaction",
            source,
        })?;

        Ok(msg)
    }
}

// ---------------------------------------------------------------------------
// Internal helpers shared with close.rs, dispatch.rs (prime), and store.rs (catchup)
// ---------------------------------------------------------------------------

pub(crate) struct ReviewSyncOutcome {
    pub updated_round_num: Option<i32>,
    pub question: Option<qm_core::Message>,
    pub feedback_message: Option<qm_core::Message>,
}

/// Checks that `actor` does not match `claimed_by` or the latest `work`-mode
/// `task.dispatched` event actor on `task_id`.
pub(crate) async fn check_self_review_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    claimed_by: &str,
) -> Result<(), StoreError> {
    let work_dispatch_actor = load_latest_work_dispatch_actor_tx(tx, task_id).await?;
    let has_worker_identity = !claimed_by.trim().is_empty()
        || work_dispatch_actor
            .as_deref()
            .is_some_and(|s| !s.trim().is_empty());
    if !has_worker_identity && actor.trim().is_empty() {
        return Ok(());
    }
    validate_distinct_reviewer_actor(actor, claimed_by, work_dispatch_actor.as_deref())
        .map_err(StoreError::NotAuthorized)?;
    Ok(())
}

/// Returns the actor recorded on the latest `DispatchMode::Work` dispatch
/// projection row for `task_id`, ignoring `DispatchMode::Verify` (reviewer)
/// and `failed` dispatches.
pub(crate) async fn load_latest_work_dispatch_actor_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<String>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT actor \
             FROM qm.task_dispatches \
             WHERE task_id = $1 \
               AND state <> 'failed' \
               AND mode = 'work' \
             ORDER BY event_seq DESC \
             LIMIT 1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read latest work dispatch actor for self-review check",
            source,
        })?;
    Ok(row
        .map(|r| r.get::<_, String>(0))
        .filter(|s| !s.trim().is_empty()))
}

/// Synchronizes an active pending review round inside an existing transaction
/// after `evaluate_close_in_tx` finishes. No-op when `task_id` has no pending
/// review round.
pub(crate) async fn sync_pending_review_round_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    summary_override: &str,
    later_items: &[String],
    close_res: &CloseResult,
    now: SystemTime,
) -> Result<ReviewSyncOutcome, StoreError> {
    let Some(lp) = load_review_loop_tx(tx, task_id, now).await? else {
        return Ok(ReviewSyncOutcome {
            updated_round_num: None,
            question: None,
            feedback_message: None,
        });
    };
    let Some(pending) = lp.pending_round().cloned() else {
        return Ok(ReviewSyncOutcome {
            updated_round_num: None,
            question: None,
            feedback_message: None,
        });
    };

    let rkey = review_round_key(
        task_id,
        pending.round,
        &pending.head_sha,
        &pending.requested_at,
    );
    let question = fetch_message_by_round_key_tx(tx, &rkey, now).await?;

    let mut findings: Vec<ReviewFinding> = Vec::new();
    if let Some(ref eval) = close_res.evaluation {
        for f in &eval.failed_criteria {
            findings.push(ReviewFinding {
                file: f.source.clone(),
                line: None,
                summary: format!("Failed criterion: {}", f.criterion),
                consequence: f.evidence.clone(),
            });
        }
    }
    let findings_text = serde_json::to_string(&findings)
        .map_err(|err| DomainError::InvalidInput(format!("serialize review findings: {err}")))?;
    let clean_later: Vec<String> = later_items
        .iter()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect();

    let (
        round_verdict,
        loop_state,
        route_result,
        escalation_reason,
        escalated_why,
        default_summary,
    ) = match close_res.outcome {
        CloseOutcome::Verified => (
            REVIEW_VERDICT_CAN_MERGE,
            REVIEW_STATE_CAN_MERGE,
            ROUTE_RESULT_VERIFIED_CLOSED,
            "",
            String::new(),
            "all acceptance criteria verified and task closed".to_string(),
        ),
        CloseOutcome::Failed => {
            let cap_hit = lp.max_rounds > 0 && pending.round >= lp.max_rounds;
            if cap_hit {
                (
                    REVIEW_VERDICT_CANNOT_MERGE,
                    REVIEW_STATE_ESCALATED,
                    ROUTE_RESULT_ESCALATED_MAX_ROUNDS,
                    EscalationReason::MaxRoundsReached.as_str(),
                    format!("round cap ({}) reached", lp.max_rounds),
                    format!("{} criterion(ia) failed; round cap reached", findings.len()),
                )
            } else {
                (
                    REVIEW_VERDICT_CANNOT_MERGE,
                    REVIEW_STATE_CHANGES_REQUESTED,
                    ROUTE_RESULT_CHANGES_REQUESTED,
                    "",
                    String::new(),
                    format!("{} criterion(ia) failed", findings.len()),
                )
            }
        }
        CloseOutcome::Unverifiable => {
            if close_res.pending_attestation.is_some() {
                // Routed strictly to the operator (catchup / awaiting attestation),
                // NEVER to the worker, and NEVER auto-attested.
                (
                    "",
                    REVIEW_STATE_ESCALATED,
                    ROUTE_RESULT_AWAITING_ATTESTATION,
                    EscalationReason::AwaitingAttestation.as_str(),
                    ESCALATION_AWAITING_ATTESTATION.to_string(),
                    "unverifiable criteria routed to operator for attestation".to_string(),
                )
            } else {
                (
                    REVIEW_VERDICT_CANNOT_MERGE,
                    REVIEW_STATE_CHANGES_REQUESTED,
                    ROUTE_RESULT_STANDING_FAILURE,
                    "",
                    String::new(),
                    "unverifiable evaluation blocked by standing failure".to_string(),
                )
            }
        }
        CloseOutcome::Weak => (
            "",
            REVIEW_STATE_CHANGES_REQUESTED,
            ROUTE_RESULT_WEAK_CRITERIA,
            "",
            String::new(),
            "acceptance criteria flagged as weak".to_string(),
        ),
        CloseOutcome::Attested => (
            REVIEW_VERDICT_CAN_MERGE,
            REVIEW_STATE_CAN_MERGE,
            ROUTE_RESULT_ATTESTED_CLOSED,
            "",
            String::new(),
            "closed on operator attestation".to_string(),
        ),
        CloseOutcome::Operator => (
            REVIEW_VERDICT_CAN_MERGE,
            REVIEW_STATE_CAN_MERGE,
            ROUTE_RESULT_OPERATOR_CLOSED,
            "",
            String::new(),
            "closed by operator".to_string(),
        ),
    };

    let summary = if summary_override.trim().is_empty() {
        default_summary
    } else {
        summary_override.trim().to_string()
    };

    tx.execute(
        "UPDATE qm.review_rounds \
         SET verdict = $3, \
             summary = $4, \
             findings_json = $5::text::jsonb, \
             later_items = $6, \
             verdict_at = $7, \
             verdict_by = $8, \
             routed_at = $7, \
             route_result = $9 \
         WHERE task_id = $1 AND round = $2",
        &[
            &task_id,
            &pending.round,
            &round_verdict,
            &summary,
            &findings_text,
            &clean_later,
            &now,
            &actor,
            &route_result,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "update qm.review_rounds verdict",
        source,
    })?;

    let passed_sha = if loop_state == REVIEW_STATE_CAN_MERGE {
        pending.head_sha.as_str()
    } else {
        lp.passed_head_sha.as_str()
    };
    let escalated_at = if loop_state == REVIEW_STATE_ESCALATED {
        Some(now)
    } else {
        None
    };

    tx.execute(
        "UPDATE qm.review_loops \
         SET state = $2, \
             passed_head_sha = $3, \
             escalated_at = $4, \
             escalated_why = $5, \
             escalation_reason = $6, \
             updated_at = $7 \
         WHERE task_id = $1",
        &[
            &task_id,
            &loop_state,
            &passed_sha,
            &escalated_at,
            &escalated_why,
            &escalation_reason,
            &now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "update qm.review_loops state after verdict",
        source,
    })?;

    // If round cap hit on a Failed verdict, escalate task to `needs_me`.
    // IMPORTANT: for Unverifiable (awaiting attestation), do NOT flip status to
    // `needs_me`, because Phase 3 `attest_close` requires status open/in_progress;
    // the task surfaces in `catchup` under awaiting operator attestation.
    if route_result == ROUTE_RESULT_ESCALATED_MAX_ROUNDS {
        tx.execute(
            "UPDATE qm.tasks SET status = 'needs_me', updated_at = $2 WHERE id = $1 AND status <> 'closed'",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "escalate task status to needs_me on max_rounds",
            source,
        })?;
        append_event_tx(
            tx,
            EVENT_REVIEW_ESCALATED,
            "task",
            task_id,
            actor,
            &json!({
                "round": pending.round,
                "max_rounds": lp.max_rounds,
                "head_sha": pending.head_sha,
                "why": escalated_why,
            }),
            now,
        )
        .await?;
    } else if route_result == ROUTE_RESULT_AWAITING_ATTESTATION {
        append_event_tx(
            tx,
            EVENT_REVIEW_ESCALATED,
            "task",
            task_id,
            actor,
            &json!({
                "round": pending.round,
                "head_sha": pending.head_sha,
                "why": escalated_why,
                "awaiting_attestation": true,
            }),
            now,
        )
        .await?;
    }

    // Operational review verdicts live solely in qm.review_rounds + qm.events (T2.3).
    // Emit canonical review.verdict event citing the review question when present.
    append_event_tx(
        tx,
        EVENT_REVIEW_VERDICT,
        "task",
        task_id,
        actor,
        &json!({
            "round": pending.round,
            "head_sha": pending.head_sha,
            "outcome": close_res.outcome,
            "verdict": round_verdict,
            "route_result": route_result,
            "summary": summary,
            "findings_count": findings.len(),
            "question_id": question.as_ref().map(|q| q.id.as_str()),
            "question_state": question.as_ref().map(|q| q.effective_state.as_str()),
            "routed_to_operator": route_result == ROUTE_RESULT_AWAITING_ATTESTATION,
        }),
        now,
    )
    .await?;

    // Route failed / weak review feedback to the worker via Part 3 message store.
    // NEVER send an unverifiable/awaiting-attestation outcome to the worker.
    let feedback_message = if matches!(
        route_result,
        ROUTE_RESULT_CHANGES_REQUESTED | ROUTE_RESULT_WEAK_CRITERIA | ROUTE_RESULT_STANDING_FAILURE
    ) {
        let mut feedback_body = format!(
            "Review round {} (head {}, by {actor}): {summary}",
            pending.round, pending.head_sha
        );
        for f in &findings {
            feedback_body.push_str("\n- ");
            feedback_body.push_str(&f.format_line());
        }
        let msg_id = mint_protocol_id("msg")?;
        let msg = insert_message_tx(
            tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_TELL,
                state: MSG_STATE_OPEN,
                from_task_id: None,
                from_actor: actor,
                to_task_id: task_id,
                reply_to_id: question.as_ref().map(|q| q.id.as_str()),
                body: &feedback_body,
                default_action: "",
                deadline_at: None,
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &json!({
                    "source": "review_verdict",
                    "round": pending.round,
                    "head_sha": pending.head_sha,
                    "route_result": route_result,
                }),
                now,
            },
        )
        .await?;
        append_event_tx(
            tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            actor,
            &json!({
                "kind": MSG_KIND_TELL,
                "to_task_id": task_id,
                "source": "review_verdict",
                "round": pending.round,
            }),
            now,
        )
        .await?;
        Some(msg)
    } else {
        None
    };

    Ok(ReviewSyncOutcome {
        updated_round_num: Some(pending.round),
        question,
        feedback_message,
    })
}

/// Marks an attestation-escalated review loop cleanly passed when the operator
/// completes `attest_close`. Matches the structured `escalation_reason` column
/// (`awaiting_attestation`) rather than the prose `escalated_why` text.
pub(crate) async fn mark_review_loop_attested_closed_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    now: SystemTime,
) -> Result<(), StoreError> {
    let awaiting = EscalationReason::AwaitingAttestation.as_str();
    let row = tx
        .query_opt(
            "SELECT current_round, last_head_sha \
             FROM qm.review_loops \
             WHERE task_id = $1 \
               AND state = $2 \
               AND escalation_reason = $3",
            &[&task_id, &REVIEW_STATE_ESCALATED, &awaiting],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check attestation-escalated review loop",
            source,
        })?;
    let Some(row) = row else {
        return Ok(());
    };
    let current_round: i32 = row.get(0);
    let last_head_sha: String = row.get(1);

    tx.execute(
        "UPDATE qm.review_loops \
         SET state = $2, passed_head_sha = $3, escalated_at = NULL, \
             escalated_why = '', escalation_reason = '', updated_at = $4 \
         WHERE task_id = $1",
        &[&task_id, &REVIEW_STATE_CAN_MERGE, &last_head_sha, &now],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "close attestation-escalated review loop",
        source,
    })?;
    tx.execute(
        "UPDATE qm.review_rounds \
         SET verdict = $3, route_result = $4, routed_at = $5 \
         WHERE task_id = $1 AND round = $2",
        &[
            &task_id,
            &current_round,
            &REVIEW_VERDICT_CAN_MERGE,
            &ROUTE_RESULT_ATTESTED_CLOSED,
            &now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "mark review round attested_closed",
        source,
    })?;
    Ok(())
}

/// Closes any open/pending/changes_requested/escalated review loop when an
/// operator closes a task directly (`close_by_operator`), ensuring closed tasks
/// never retain dangling open review loops or unrouted pending rounds.
pub(crate) async fn sync_review_loop_on_operator_close_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    reason: &str,
    now: SystemTime,
) -> Result<(), StoreError> {
    let row = tx
        .query_opt(
            "SELECT state, current_round, last_head_sha \
             FROM qm.review_loops \
             WHERE task_id = $1 \
             FOR UPDATE",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lock review loop for operator close",
            source,
        })?;
    let Some(row) = row else {
        return Ok(());
    };
    let state_raw: String = row.get(0);
    let current_round: i32 = row.get(1);
    let last_head_sha: String = row.get(2);
    let parsed = ReviewLoopStatus::parse(&state_raw)?;
    if matches!(
        parsed,
        ReviewLoopStatus::Uninitialized | ReviewLoopStatus::CanMerge
    ) {
        return Ok(());
    }

    let summary = if reason.trim().is_empty() {
        "closed by operator".to_string()
    } else {
        format!("closed by operator: {}", reason.trim())
    };

    // Settle any unrouted pending round cleanly.
    if current_round > 0 {
        tx.execute(
            "UPDATE qm.review_rounds \
             SET verdict = CASE WHEN verdict = '' THEN $3 ELSE verdict END, \
                 summary = CASE WHEN summary = '' THEN $4 ELSE summary END, \
                 verdict_at = COALESCE(verdict_at, $5), \
                 verdict_by = CASE WHEN verdict_by = '' THEN $6 ELSE verdict_by END, \
                 routed_at = COALESCE(routed_at, $5), \
                 route_result = CASE WHEN route_result = '' THEN $7 ELSE route_result END \
             WHERE task_id = $1 AND round = $2",
            &[
                &task_id,
                &current_round,
                &REVIEW_VERDICT_CAN_MERGE,
                &summary,
                &now,
                &actor,
                &ROUTE_RESULT_OPERATOR_CLOSED,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "settle open review round on operator close",
            source,
        })?;
    }

    tx.execute(
        "UPDATE qm.review_loops \
         SET state = $2, \
             escalated_at = NULL, \
             escalated_why = '', \
             escalation_reason = '', \
             updated_at = $3 \
         WHERE task_id = $1",
        &[&task_id, &REVIEW_STATE_CAN_MERGE, &now],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "close review loop on operator close",
        source,
    })?;

    append_event_tx(
        tx,
        EVENT_REVIEW_VERDICT,
        "task",
        task_id,
        actor,
        &json!({
            "round": current_round,
            "head_sha": last_head_sha,
            "outcome": CloseOutcome::Operator,
            "verdict": REVIEW_VERDICT_CAN_MERGE,
            "route_result": ROUTE_RESULT_OPERATOR_CLOSED,
            "summary": summary,
            "findings_count": 0,
            "routed_to_operator": false,
        }),
        now,
    )
    .await?;

    Ok(())
}

/// Loads all non-closed tasks with an active, non-stale `PendingAttestation`
/// so `catchup` surfaces them prominently for the operator.
///
/// Uses the partial index on `qm.task_verification_state (awaiting_attestation)`
/// and batch-loads notes in a single `ANY($1)` query (eliminating both the
/// `LATERAL` `qm.events` scan and N+1 note reloads).
pub(crate) async fn load_awaiting_attestation_tasks_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<AwaitingAttestationTask>, StoreError> {
    let rows = tx
        .query(
            "SELECT t.id, t.title, t.description, t.acceptance_criteria, \
                    t.status, t.priority, t.repo, t.claimed_by, \
                    v.latest_event_id, v.latest_record_json::text, v.latest_created_at \
             FROM qm.task_verification_state v \
             JOIN qm.tasks t ON t.id = v.task_id \
             WHERE v.awaiting_attestation = TRUE \
               AND t.status <> 'closed' \
             ORDER BY t.priority ASC, v.latest_created_at ASC, t.id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query tasks awaiting operator attestation from projection",
            source,
        })?;

    if rows.is_empty() {
        return Ok(Vec::new());
    }

    let candidate_ids: Vec<String> = rows.iter().map(|r| r.get::<_, String>(0)).collect();
    let note_rows = tx
        .query(
            "SELECT task_id, id, seq, actor, body, created_at \
             FROM qm.task_notes \
             WHERE task_id = ANY($1) \
             ORDER BY task_id ASC, seq ASC, id ASC",
            &[&candidate_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "batch load task notes for awaiting attestation candidates",
            source,
        })?;

    let mut notes_by_task: HashMap<String, Vec<TaskNote>> = HashMap::new();
    for nr in note_rows {
        let tid: String = nr.get(0);
        let created_at: SystemTime = nr.get(5);
        notes_by_task.entry(tid).or_default().push(TaskNote {
            id: nr.get(1),
            seq: nr.get(2),
            actor: nr.get(3),
            body: nr.get(4),
            created_at: format_system_time_rfc3339(created_at),
        });
    }

    let mut out = Vec::new();
    for row in rows {
        let task_id: String = row.get(0);
        let title: String = row.get(1);
        let description: String = row.get(2);
        let acceptance_criteria: String = row.get(3);
        let status_raw: String = row.get(4);
        let status = TaskStatus::parse(&status_raw)?;
        let priority: i32 = row.get(5);
        let repo: Option<String> = row.get(6);
        let claimed_by: String = row.get(7);
        let event_id: String = row.get(8);
        let raw_payload: Option<String> = row.get(9);
        let created_at: SystemTime = row.get(10);

        let Some(raw_payload) = raw_payload else {
            continue;
        };
        let Ok(record) = serde_json::from_str::<EvaluationRecord>(&raw_payload) else {
            continue;
        };
        if !record.awaiting_attestation {
            continue;
        }
        // Re-verify context_digest matches current task state (same rule as Phase 3).
        let criteria = enumerate_criteria(&acceptance_criteria);
        let notes = notes_by_task.remove(&task_id).unwrap_or_default();
        let pointers = load_evidence_pointers_tx(tx, &task_id, &notes).await?;
        let current_ctx = evaluation_context_digest(&title, &description, &criteria, &pointers)?;
        if record.context_digest != current_ctx {
            continue;
        }
        out.push(AwaitingAttestationTask {
            task_id,
            title,
            status,
            priority,
            repo,
            claimed_by,
            pending: PendingAttestation {
                event_id,
                recorded_at: format_system_time_rfc3339(created_at),
                context_digest: record.context_digest,
                passed_criteria: record.passed_criteria,
                blocked_criteria: record.blocked_criteria,
            },
        });
    }
    Ok(out)
}

pub(crate) async fn load_review_loop_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    now: SystemTime,
) -> Result<Option<ReviewLoop>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT task_id, reviewer_task_id, reviewer_role, reviewer_spawned, \
                    spawned_reviewers, pending_resolve_tasks, max_rounds, state, \
                    current_round, last_head_sha, passed_head_sha, notified_head_sha, \
                    skipped_head_sha, skipped_gate, escalated_at, escalated_why, \
                    escalation_reason, updated_at \
             FROM qm.review_loops \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.review_loops row",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };

    let round_rows = tx
        .query(
            "SELECT id, task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role, \
                    matched_security_paths, requested_at, requested_by, verdict, summary, \
                    findings_json::text, later_items, verdict_at, verdict_by, routed_at, route_result \
             FROM qm.review_rounds \
             WHERE task_id = $1 \
             ORDER BY round ASC, id ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.review_rounds rows",
            source,
        })?;

    let mut rounds = Vec::with_capacity(round_rows.len());
    for rr in &round_rows {
        let mut round = scan_review_round(rr)?;
        let rkey = review_round_key(
            &round.task_id,
            round.round,
            &round.head_sha,
            &round.requested_at,
        );
        round.question = fetch_message_by_round_key_tx(tx, &rkey, now).await?;
        rounds.push(round);
    }

    let escalated_at: Option<SystemTime> = row.get(14);
    let escalated_why: String = row.get(15);
    let escalation_reason_raw: String = row.get(16);
    let updated_at: SystemTime = row.get(17);
    let state_raw: String = row.get(7);
    let state = ReviewLoopStatus::parse(&state_raw)?;
    let escalation_reason = EscalationReason::parse_opt(&escalation_reason_raw)?;

    Ok(Some(ReviewLoop {
        task_id: row.get(0),
        reviewer_task_id: row.get(1),
        reviewer_role: row.get(2),
        reviewer_spawned: row.get(3),
        spawned_reviewers: row.get(4),
        pending_resolve_tasks: row.get(5),
        max_rounds: row.get(6),
        state,
        current_round: row.get(8),
        last_head_sha: row.get(9),
        passed_head_sha: row.get(10),
        notified_head_sha: row.get(11),
        skipped_head_sha: row.get(12),
        skipped_gate: row.get(13),
        escalated_at: escalated_at.map(format_system_time_rfc3339),
        escalation_reason,
        escalated_why,
        updated_at: format_system_time_rfc3339(updated_at),
        rounds,
    }))
}

pub(crate) async fn load_review_loop_summaries_tx(
    tx: &Transaction<'_>,
    include_closed: bool,
) -> Result<Vec<ReviewLoopSummary>, StoreError> {
    let sql = if include_closed {
        "SELECT rl.task_id, t.title, t.status, rl.state, rl.current_round, rl.max_rounds, \
                rl.last_head_sha, rl.reviewer_role, rl.escalated_why, rl.escalation_reason, rl.updated_at \
         FROM qm.review_loops rl \
         JOIN qm.tasks t ON t.id = rl.task_id \
         ORDER BY rl.updated_at DESC, rl.task_id ASC"
    } else {
        "SELECT rl.task_id, t.title, t.status, rl.state, rl.current_round, rl.max_rounds, \
                rl.last_head_sha, rl.reviewer_role, rl.escalated_why, rl.escalation_reason, rl.updated_at \
         FROM qm.review_loops rl \
         JOIN qm.tasks t ON t.id = rl.task_id \
         WHERE t.status <> 'closed' \
         ORDER BY rl.updated_at DESC, rl.task_id ASC"
    };
    let rows = tx
        .query(sql, &[])
        .await
        .map_err(|source| StoreError::Query {
            context: "list review loop summaries",
            source,
        })?;
    rows.into_iter()
        .map(|r| {
            let task_status_raw: String = r.get(2);
            let state_raw: String = r.get(3);
            let escalated_why: String = r.get(8);
            let escalation_reason_raw: String = r.get(9);
            let updated_at: SystemTime = r.get(10);
            let task_status = TaskStatus::parse(&task_status_raw)?;
            let state = ReviewLoopStatus::parse(&state_raw)?;
            let escalation_reason = EscalationReason::parse_opt(&escalation_reason_raw)?;
            let awaiting_attestation = state == ReviewLoopStatus::Escalated
                && escalation_reason == Some(EscalationReason::AwaitingAttestation);
            Ok(ReviewLoopSummary {
                task_id: r.get(0),
                task_title: r.get(1),
                task_status,
                state,
                current_round: r.get(4),
                max_rounds: r.get(5),
                last_head_sha: r.get(6),
                reviewer_role: r.get(7),
                escalation_reason,
                escalated_why,
                awaiting_attestation,
                updated_at: format_system_time_rfc3339(updated_at),
            })
        })
        .collect()
}

async fn fetch_review_loop(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
    now: SystemTime,
) -> Result<Option<ReviewLoop>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin fetch_review_loop transaction",
            source,
        })?;
    let exists = tx
        .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&task_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "verify task exists for review_loop",
            source,
        })?;
    if exists.is_none() {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(task_id));
    }
    let lp = load_review_loop_tx(&tx, &task_id, now).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit fetch_review_loop transaction",
        source,
    })?;
    Ok(lp)
}

async fn fetch_review_loop_summaries(
    client: &mut deadpool_postgres::Object,
    include_closed: bool,
) -> Result<Vec<ReviewLoopSummary>, StoreError> {
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_review_loops transaction",
            source,
        })?;
    let out = load_review_loop_summaries_tx(&tx, include_closed).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_review_loops transaction",
        source,
    })?;
    Ok(out)
}

fn scan_review_round(row: &Row) -> Result<ReviewRound, StoreError> {
    let requested_at: SystemTime = row.get(8);
    let verdict_raw: String = row.get(10);
    let verdict = ReviewVerdict::parse(&verdict_raw)?;
    let raw_findings: String = row.get(12);
    let findings: Vec<ReviewFinding> = serde_json::from_str(&raw_findings).unwrap_or_default();
    let verdict_at: Option<SystemTime> = row.get(14);
    let routed_at: Option<SystemTime> = row.get(16);
    Ok(ReviewRound {
        id: row.get(0),
        task_id: row.get(1),
        round: row.get(2),
        head_sha: row.get(3),
        pr_url: row.get(4),
        reviewer_task_id: row.get(5),
        reviewer_role: row.get(6),
        matched_security_paths: row.get(7),
        requested_at: format_system_time_rfc3339(requested_at),
        requested_by: row.get(9),
        verdict,
        summary: row.get(11),
        findings,
        later_items: row.get(13),
        verdict_at: verdict_at.map(format_system_time_rfc3339),
        verdict_by: row.get(15),
        routed_at: routed_at.map(format_system_time_rfc3339),
        route_result: row.get(17),
        question: None,
    })
}

#[allow(dead_code)]
async fn _keep_dispatch_helper_used(tx: &Transaction<'_>, task_id: &str) {
    let _ = load_latest_dispatch_by_mode_tx(tx, task_id, qm_core::DispatchMode::Work).await;
}
