use std::time::SystemTime;

use qm_core::{
    advisory_lock_id, authorize_attest_with_session, authorize_operator_close_with_session,
    authorize_review_action_with_session, criteria_digest, enumerate_criteria, evaluate_criteria,
    evaluation_context_digest, format_system_time_rfc3339, is_valid_verdict_id, mint_protocol_id,
    require_task_id, transition_task, truncate_to_micros, validate_attestation,
    validate_criterion_artifact_bindings, validate_weak_criteria, AttestCloseInput, CloseOutcome,
    CloseResult, CloseVerdict, CriterionEvaluation, CriterionStatus, DomainError,
    EvaluateCloseInput, EvaluationOutcome, EvaluationRecord, OperatorCloseInput,
    PendingAttestation, StoreSideEffect, TaskAggregate, TaskCommand, TaskEvaluationEntry, TaskNote,
    TaskStatus, TaskVerificationState, VerdictKind, WeakCriteriaCloseInput, EVENT_TASK_CLOSED,
    EVENT_VERIFY_FAILED, EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK, VERDICT_KIND_ATTESTED,
    VERDICT_KIND_OPERATOR, VERDICT_KIND_VERIFIED,
};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::messages::settle_messages_on_task_close_tx;
use crate::projections::{
    mark_task_dispatches_closed_tx, upsert_verification_state_tx, UpsertVerificationProjection,
};
use crate::review::{
    check_self_review_tx, load_latest_work_dispatch_actor_tx, mark_review_loop_attested_closed_tx,
    sync_pending_review_round_tx, sync_review_loop_on_operator_close_tx,
};
use crate::store::{load_task_dag_tx, Store};
use crate::submit::{
    load_evidence_artifacts_tx, load_evidence_pointers_tx, resolve_required_session_tx,
};
use crate::write::{
    append_event_with_seq_tx, load_task_aggregate_for_update_tx, persist_task_aggregate_tx,
    release_task_leases_on_close_tx, WriteStore,
};

const VERIFICATION_EVENT_KINDS: &[&str] = &[
    EVENT_VERIFY_FAILED,
    EVENT_VERIFY_UNVERIFIABLE,
    EVENT_VERIFY_WEAK,
    EVENT_TASK_CLOSED,
];

impl Store {
    /// Reads one close verdict by its `vrd-<12 hex>` identifier.
    pub async fn get_verdict(&self, verdict_id: &str) -> Result<CloseVerdict, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verdict(&mut client, verdict_id).await
    }

    /// Lists all close verdicts recorded for `task_id`, newest first.
    pub async fn list_verdicts(&self, task_id: &str) -> Result<Vec<CloseVerdict>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verdicts(&mut client, task_id).await
    }

    /// Reads the complete verification, evaluation, pending-attestation, and
    /// close-verdict state for `task_id` in one consistent snapshot.
    pub async fn task_verification_state(
        &self,
        task_id: &str,
    ) -> Result<TaskVerificationState, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verification_state(&mut client, task_id).await
    }
}

impl WriteStore {
    /// Reads one close verdict by ID (convenience helper for callers with a writer).
    pub async fn get_verdict(&self, verdict_id: &str) -> Result<CloseVerdict, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verdict(&mut client, verdict_id).await
    }

    /// Lists all close verdicts recorded for `task_id`, newest first.
    pub async fn list_verdicts(&self, task_id: &str) -> Result<Vec<CloseVerdict>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verdicts(&mut client, task_id).await
    }

    /// Reads the complete verification and verdict state for `task_id`.
    pub async fn task_verification_state(
        &self,
        task_id: &str,
    ) -> Result<TaskVerificationState, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_verification_state(&mut client, task_id).await
    }

    /// Runs deterministic verification evaluation against the task's acceptance
    /// criteria and applies the #518 outcome rules atomically:
    ///
    /// - All passed (not weak): records a `verified` close verdict, closes the
    ///   task, appends a `VERIFY: pass` note and `task.closed` event.
    /// - Any failed: refuses close, records `task.verify_failed` event +
    ///   `VERIFY: fail` note, keeps the task open.
    /// - Weak criteria (none failed): refuses close, records `task.verify_weak`
    ///   event + `VERIFY: weak criteria` note, spends no failure.
    /// - Some/all blocked (none failed, not weak): refuses close, credits
    ///   passed criteria, records `task.verify_unverifiable` event + note, and
    ///   marks awaiting attestation unless a standing failed verdict holds for
    ///   the exact same criteria + evidence context.
    pub async fn evaluate_close(
        &self,
        input: &EvaluateCloseInput,
    ) -> Result<CloseResult, StoreError> {
        self.evaluate_close_with_options(input, false).await
    }

    /// Variant of [`Self::evaluate_close`] that optionally requires every
    /// `passed` criterion's `source` to cite a verified passing evidence
    /// artifact (`art-<12 hex>`) recorded in `qm.evidence_artifacts`.
    pub async fn evaluate_close_with_options(
        &self,
        input: &EvaluateCloseInput,
        require_artifact_sources: bool,
    ) -> Result<CloseResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin evaluate_close transaction",
                source,
            })?;

        // Lock ordering matches add_note: task_notes advisory lock before qm.tasks row lock.
        lock_task_notes_tx(&tx, &task_id).await?;
        let mut effective_input = input.clone();
        effective_input.now = Some(now);
        let result = evaluate_close_in_tx(&tx, &effective_input, require_artifact_sources).await?;
        let _ = sync_pending_review_round_tx(&tx, &task_id, &actor, "", &[], &result, now).await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit evaluate_close transaction",
            source,
        })?;

        Ok(result)
    }

    /// Records a standalone weak-criteria finding on a non-closed task with
    /// explicit acceptance criteria. Spends no failure and leaves the task open.
    pub async fn record_weak_criteria(
        &self,
        input: &WeakCriteriaCloseInput,
    ) -> Result<CloseResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim().to_string();
        let reason = input.reason.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_weak_criteria transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;

        lock_task_notes_tx(&tx, &task_id).await?;
        let task = lock_task_for_close_tx(&tx, &task_id).await?;

        if let Some(ref sess) = session {
            let work_actor = load_latest_work_dispatch_actor_tx(&tx, &task_id).await?;
            let _ = authorize_review_action_with_session(
                &task_id,
                None,
                &actor,
                task.agg.claim.holder(),
                work_actor.as_deref(),
                Some(sess),
            )
            .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;
        }

        if task.agg.status == TaskStatus::Closed {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "task {task_id} is already closed"
            )));
        }

        let criteria_set = enumerate_criteria(&task.acceptance_criteria);
        let weak = validate_weak_criteria(&criteria_set, &input.weak)?;
        let notes = load_task_notes_asc_tx(&tx, &task_id).await?;
        let pointers = load_evidence_pointers_tx(&tx, &task_id, &notes).await?;
        let crit_digest = criteria_digest(&criteria_set)?;
        let ctx_digest =
            evaluation_context_digest(&task.title, &task.description, &criteria_set, &pointers)?;

        let record = EvaluationRecord {
            outcome: EvaluationOutcome::Weak,
            derived: criteria_set.derived,
            criteria_digest: crit_digest,
            context_digest: ctx_digest,
            criteria: Vec::new(),
            passed_criteria: Vec::new(),
            failed_criteria: Vec::new(),
            blocked_criteria: Vec::new(),
            weak: Some(weak.clone()),
            reason: reason.clone(),
            awaiting_attestation: false,
            blocked_by_failure_event_id: None,
            bound_artifacts: Vec::new(),
        };
        let payload = serialize_eval_record(&record)?;
        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_VERIFY_WEAK,
            "task",
            &task_id,
            &actor,
            &payload,
            now,
        )
        .await?;
        upsert_verification_state_tx(
            &tx,
            UpsertVerificationProjection {
                task_id: &task_id,
                event_seq,
                event_id: &event_id,
                event_kind: EVENT_VERIFY_WEAK,
                actor: &actor,
                created_at: now,
                record_json: Some(&payload),
                context_digest: Some(&record.context_digest),
                awaiting_attestation: false,
            },
        )
        .await?;
        touch_task_updated_tx(&tx, &task_id, now).await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_weak_criteria transaction",
            source,
        })?;

        Ok(CloseResult {
            task_id,
            closed: false,
            outcome: CloseOutcome::Weak,
            status: task.agg.status,
            verdict: None,
            evaluation: Some(record),
            pending_attestation: None,
            event_id: Some(event_id),
            note_seq: None,
            unblocked_task_ids: Vec::new(),
            open_child_ids: Vec::new(),
        })
    }

    /// Closes a task via attestation (`kind = "attested"`) against a recorded
    /// unverifiable evaluation for the exact same criteria + evidence context.
    ///
    /// Refuses worker-context callers (`QUARTERMASTER_TASK`), already-closed or
    /// non-open/in_progress tasks, missing/superseded/stale hand-offs, standing
    /// failures, and any attestation that does not match the blocked criteria
    /// exactly 1:1 with non-empty evidence and source.
    pub async fn attest_close(&self, input: &AttestCloseInput) -> Result<CloseResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        authorize_attest_with_session(&task_id, input.caller_worker_task.as_deref(), None)
            .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;
        let actor = input.actor.trim().to_string();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput(
                "attestation requires a non-empty actor".to_string(),
            )
            .into());
        }
        let reason = input.reason.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin attest_close transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;
        authorize_attest_with_session(
            &task_id,
            input.caller_worker_task.as_deref(),
            session.as_ref(),
        )
        .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;

        lock_task_notes_tx(&tx, &task_id).await?;
        let task = lock_task_for_close_tx(&tx, &task_id).await?;

        if task.agg.status == TaskStatus::Closed {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "task {task_id} is already closed"
            )));
        }
        if !matches!(task.agg.status, TaskStatus::Open | TaskStatus::InProgress) {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "task {task_id} is {}; attested close requires status open or in_progress",
                task.agg.status
            )));
        }

        let latest = load_latest_verification_event_tx(&tx, &task_id).await?;
        let Some(latest) = latest else {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "task {task_id} has no prior unverifiable evaluation; run a verification evaluation first"
            )));
        };

        match latest.kind.as_str() {
            EVENT_VERIFY_FAILED => {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "task {task_id}'s latest evaluation ({}) failed on evidence and cannot be overridden by attestation",
                    latest.event_id
                )));
            }
            EVENT_VERIFY_WEAK => {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "task {task_id}'s latest evaluation ({}) flagged the criteria as weak; strengthen criteria and run a fresh evaluation",
                    latest.event_id
                )));
            }
            EVENT_TASK_CLOSED => {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "task {task_id} has no unverifiable evaluation since its last close ({}); run a fresh evaluation",
                    latest.event_id
                )));
            }
            EVENT_VERIFY_UNVERIFIABLE => {}
            other => {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "unexpected latest verification event {other:?} on {task_id}"
                )));
            }
        }

        let record: EvaluationRecord = serde_json::from_value(latest.payload).map_err(|err| {
            DomainError::InvalidInput(format!("corrupt evaluation record payload: {err}"))
        })?;

        if !record.awaiting_attestation {
            tx.rollback().await.ok();
            let detail = match &record.blocked_by_failure_event_id {
                Some(fail_id) => format!(
                    "unverifiable evaluation {} did not arm attestation because failed verdict {fail_id} still stands for this criteria/evidence context",
                    latest.event_id
                ),
                None => format!(
                    "unverifiable evaluation {} is not awaiting attestation",
                    latest.event_id
                ),
            };
            return Err(StoreError::Conflict(detail));
        }

        let criteria_set = enumerate_criteria(&task.acceptance_criteria);
        let notes = load_task_notes_asc_tx(&tx, &task_id).await?;
        let pointers = load_evidence_pointers_tx(&tx, &task_id, &notes).await?;
        let current_ctx_digest =
            evaluation_context_digest(&task.title, &task.description, &criteria_set, &pointers)?;
        if record.context_digest != current_ctx_digest {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "task {task_id}'s criteria or evidence pointers changed since unverifiable evaluation {}; a fresh evaluation is required",
                latest.event_id
            )));
        }

        if let Some(fail_id) =
            find_standing_failure_for_context_tx(&tx, &task_id, &current_ctx_digest).await?
        {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "failed verdict {fail_id} stands for task {task_id}'s current criteria/evidence context and cannot be overridden by attestation"
            )));
        }

        let attested = validate_attestation(
            &input.attestation,
            &record.passed_criteria,
            &record.blocked_criteria,
        )?;
        let task_artifacts = load_evidence_artifacts_tx(&tx, &task_id, None, 1000).await?;
        let attest_eval_view: Vec<CriterionEvaluation> = attested
            .iter()
            .map(|a| CriterionEvaluation {
                criterion: a.criterion.clone(),
                status: CriterionStatus::Passed,
                evidence: a.evidence.clone(),
                source: a.source.clone(),
                blocked_by: String::new(),
            })
            .collect();
        let bound_artifacts =
            validate_criterion_artifact_bindings(&attest_eval_view, &task_artifacts, false)?;

        let verdict_id = mint_protocol_id("vrd")?;
        let blocked_checks: Vec<Value> = record
            .blocked_criteria
            .iter()
            .map(|b| {
                json!({
                    "criterion": b.criterion,
                    "blocked_by": b.blocked_by,
                })
            })
            .collect();
        let mut evidence = json!({
            "derived": record.derived,
            "criteria_digest": record.criteria_digest,
            "context_digest": record.context_digest,
            "unverifiable_event_id": latest.event_id,
            "passed_criteria": record.passed_criteria,
            "blocked_checks": blocked_checks,
            "attested_criteria": attested,
        });
        if !bound_artifacts.is_empty() {
            evidence["bound_artifacts"] = json!(bound_artifacts);
        }

        let verdict = insert_close_verdict_tx(
            &tx,
            &verdict_id,
            &task_id,
            VERDICT_KIND_ATTESTED,
            &actor,
            &reason,
            &evidence,
            now,
        )
        .await?;
        let close_tr = transition_task(
            &task.agg,
            TaskCommand::Close {
                verdict_kind: VerdictKind::Attested,
                verdict_id: verdict.id.clone(),
                actor: actor.clone(),
                reason: reason.clone(),
            },
            now,
        )?;
        persist_task_aggregate_tx(&tx, &close_tr.next, now, true).await?;

        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_CLOSED,
            "task",
            &task_id,
            &actor,
            &json!({
                "verdict_id": verdict.id,
                "kind": VERDICT_KIND_ATTESTED,
                "reason": reason,
                "derived": record.derived,
                "unverifiable_event_id": latest.event_id,
                "passed_count": record.passed_criteria.len(),
                "attested_count": attested.len(),
            }),
            now,
        )
        .await?;
        execute_close_side_effects_tx(&tx, &task_id, &actor, &reason, &close_tr.side_effects, now)
            .await?;
        upsert_verification_state_tx(
            &tx,
            UpsertVerificationProjection {
                task_id: &task_id,
                event_seq,
                event_id: &event_id,
                event_kind: EVENT_TASK_CLOSED,
                actor: &actor,
                created_at: now,
                record_json: None,
                context_digest: None,
                awaiting_attestation: false,
            },
        )
        .await?;

        let cascade = load_task_dag_tx(&tx, now, Some(&task_id))
            .await?
            .unblock_cascade(&task_id);

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit attest_close transaction",
            source,
        })?;

        Ok(CloseResult {
            task_id,
            closed: true,
            outcome: CloseOutcome::Attested,
            status: TaskStatus::Closed,
            verdict: Some(verdict),
            evaluation: None,
            pending_attestation: None,
            event_id: Some(event_id),
            note_seq: None,
            unblocked_task_ids: cascade.unblocked_task_ids,
            open_child_ids: cascade.open_child_ids,
        })
    }

    /// Closes a task directly as an operator (`kind = "operator"`). Requires no
    /// evaluation or attestation, but enforces non-empty `actor` and `reason`
    /// and executes the full cross-entity close invariants (advisory lock order,
    /// clearing claims & holds, closing open review loops, settling open
    /// messages, releasing active leases, and detaching live dispatches).
    pub async fn close_by_operator(
        &self,
        input: &OperatorCloseInput,
    ) -> Result<CloseResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim().to_string();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput(
                "operator close requires a non-empty actor".to_string(),
            )
            .into());
        }
        let reason = input.reason.trim().to_string();
        if reason.is_empty() {
            return Err(DomainError::InvalidInput(
                "operator close requires a non-empty reason".to_string(),
            )
            .into());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin close_by_operator transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;
        authorize_operator_close_with_session(&task_id, session.as_ref())
            .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;

        // Match add_note / evaluate_close / attest_close lock ordering.
        lock_task_notes_tx(&tx, &task_id).await?;
        let task = lock_task_for_close_tx(&tx, &task_id).await?;
        if task.agg.status == TaskStatus::Closed {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "task {task_id} is already closed"
            )));
        }

        let verdict_id = mint_protocol_id("vrd")?;
        let evidence = json!({ "mode": "operator" });
        let verdict = insert_close_verdict_tx(
            &tx,
            &verdict_id,
            &task_id,
            VERDICT_KIND_OPERATOR,
            &actor,
            &reason,
            &evidence,
            now,
        )
        .await?;
        let close_tr = transition_task(
            &task.agg,
            TaskCommand::Close {
                verdict_kind: VerdictKind::Operator,
                verdict_id: verdict.id.clone(),
                actor: actor.clone(),
                reason: reason.clone(),
            },
            now,
        )?;
        persist_task_aggregate_tx(&tx, &close_tr.next, now, true).await?;

        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_CLOSED,
            "task",
            &task_id,
            &actor,
            &json!({
                "verdict_id": verdict.id,
                "kind": VERDICT_KIND_OPERATOR,
                "reason": reason,
            }),
            now,
        )
        .await?;
        execute_close_side_effects_tx(&tx, &task_id, &actor, &reason, &close_tr.side_effects, now)
            .await?;
        upsert_verification_state_tx(
            &tx,
            UpsertVerificationProjection {
                task_id: &task_id,
                event_seq,
                event_id: &event_id,
                event_kind: EVENT_TASK_CLOSED,
                actor: &actor,
                created_at: now,
                record_json: None,
                context_digest: None,
                awaiting_attestation: false,
            },
        )
        .await?;

        let cascade = load_task_dag_tx(&tx, now, Some(&task_id))
            .await?
            .unblock_cascade(&task_id);

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit close_by_operator transaction",
            source,
        })?;

        Ok(CloseResult {
            task_id,
            closed: true,
            outcome: CloseOutcome::Operator,
            status: TaskStatus::Closed,
            verdict: Some(verdict),
            evaluation: None,
            pending_attestation: None,
            event_id: Some(event_id),
            note_seq: None,
            unblocked_task_ids: cascade.unblocked_task_ids,
            open_child_ids: cascade.open_child_ids,
        })
    }
}

// ---------------------------------------------------------------------------
// Read helpers shared by Store, WriteStore, and fetch_task_detail
// ---------------------------------------------------------------------------

pub(crate) async fn fetch_verdict(
    client: &mut deadpool_postgres::Object,
    verdict_id: &str,
) -> Result<CloseVerdict, StoreError> {
    let verdict_id = verdict_id.trim();
    if !is_valid_verdict_id(verdict_id) {
        return Err(DomainError::InvalidInput(format!(
            "verdict id {verdict_id:?} must match ^vrd-[0-9a-f]{{12}}$"
        ))
        .into());
    }
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let row = tx
        .query_opt(
            "SELECT id, task_id, kind, actor, reason, evidence::text, verified_at \
             FROM qm.close_verdicts \
             WHERE id = $1",
            &[&verdict_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read close verdict",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    let Some(row) = row else {
        return Err(StoreError::NotFound(format!("verdict {verdict_id}")));
    };
    scan_close_verdict(&row)
}

pub(crate) async fn fetch_verdicts(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<Vec<CloseVerdict>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT id, task_id, kind, actor, reason, evidence::text, verified_at \
             FROM qm.close_verdicts \
             WHERE task_id = $1 \
             ORDER BY verified_at DESC, id DESC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list close verdicts",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    rows.iter().map(scan_close_verdict).collect()
}

pub(crate) async fn fetch_verification_state(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<TaskVerificationState, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin verification state transaction",
            source,
        })?;

    let task_row = tx
        .query_opt(
            "SELECT title, description, acceptance_criteria, status, close_verdict_id \
             FROM qm.tasks WHERE id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task for verification state",
            source,
        })?;
    let Some(task_row) = task_row else {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(task_id));
    };

    let title: String = task_row.get(0);
    let description: String = task_row.get(1);
    let acceptance_criteria: String = task_row.get(2);
    let status_raw: String = task_row.get(3);
    let status = TaskStatus::parse(&status_raw)?;
    let close_verdict_id: Option<String> = task_row.get(4);

    let criteria = enumerate_criteria(&acceptance_criteria);
    let notes = load_task_notes_asc_tx(&tx, &task_id).await?;
    let pointers = load_evidence_pointers_tx(&tx, &task_id, &notes).await?;
    let context_digest = evaluation_context_digest(&title, &description, &criteria, &pointers)?;

    let verdict_rows = tx
        .query(
            "SELECT id, task_id, kind, actor, reason, evidence::text, verified_at \
             FROM qm.close_verdicts \
             WHERE task_id = $1 \
             ORDER BY verified_at DESC, id DESC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task close verdicts",
            source,
        })?;
    let mut verdicts = Vec::with_capacity(verdict_rows.len());
    for row in &verdict_rows {
        verdicts.push(scan_close_verdict(row)?);
    }

    let close_verdict = match &close_verdict_id {
        Some(vid) => verdicts.iter().find(|v| v.id == *vid).cloned(),
        None => None,
    };

    let event_rows = tx
        .query(
            "SELECT seq, event_id, kind, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = $1 \
               AND kind = ANY($2) \
             ORDER BY seq DESC",
            &[&task_id, &VERIFICATION_EVENT_KINDS],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read verification events",
            source,
        })?;

    let mut latest_raw_kind: Option<String> = None;
    let mut evaluation_history = Vec::new();
    for row in &event_rows {
        let kind: String = row.get(2);
        if latest_raw_kind.is_none() {
            latest_raw_kind = Some(kind.clone());
        }
        if kind == EVENT_TASK_CLOSED {
            continue;
        }
        evaluation_history.push(scan_evaluation_entry(row)?);
    }

    let latest_evaluation = evaluation_history.first().cloned();
    let pending_attestation = if status != "closed"
        && latest_raw_kind.as_deref() == Some(EVENT_VERIFY_UNVERIFIABLE)
    {
        latest_evaluation.as_ref().and_then(|entry| {
            if entry.record.awaiting_attestation && entry.record.context_digest == context_digest {
                Some(PendingAttestation {
                    event_id: entry.event_id.clone(),
                    recorded_at: entry.created_at.clone(),
                    context_digest: entry.record.context_digest.clone(),
                    passed_criteria: entry.record.passed_criteria.clone(),
                    blocked_criteria: entry.record.blocked_criteria.clone(),
                })
            } else {
                None
            }
        })
    } else {
        None
    };

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit verification state transaction",
        source,
    })?;

    Ok(TaskVerificationState {
        task_id,
        status,
        criteria,
        context_digest,
        close_verdict,
        verdicts,
        latest_evaluation,
        pending_attestation,
        evaluation_history,
    })
}

/// Loads close verdict + latest evaluation + pending attestation inside an
/// existing read-only snapshot transaction (used by `fetch_task_detail` and
/// `fetch_task_prime_data`).
///
/// Reads from `qm.task_verification_state` (PK lookup, no `qm.events` scan).
/// When `precomputed_context_digest` is supplied (as in `prime`), skips
/// reloading notes entirely.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn load_task_detail_verification_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    title: &str,
    description: &str,
    acceptance_criteria: &str,
    status: &str,
    close_verdict_id: Option<&str>,
    precomputed_context_digest: Option<&str>,
) -> Result<
    (
        Option<CloseVerdict>,
        Option<TaskEvaluationEntry>,
        Option<PendingAttestation>,
    ),
    StoreError,
> {
    let close_verdict = match close_verdict_id {
        Some(vid) => {
            let row = tx
                .query_opt(
                    "SELECT id, task_id, kind, actor, reason, evidence::text, verified_at \
                     FROM qm.close_verdicts WHERE id = $1",
                    &[&vid],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "read task close verdict",
                    source,
                })?;
            match row {
                Some(r) => Some(scan_close_verdict(&r)?),
                None => None,
            }
        }
        None => None,
    };

    let latest_row = tx
        .query_opt(
            "SELECT latest_event_seq, latest_event_id, latest_event_kind, \
                    latest_actor, latest_record_json::text, latest_created_at \
             FROM qm.task_verification_state \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.task_verification_state projection",
            source,
        })?;

    let Some(latest_row) = latest_row else {
        return Ok((close_verdict, None, None));
    };
    let latest_kind: String = latest_row.get(2);
    if latest_kind == EVENT_TASK_CLOSED {
        return Ok((close_verdict, None, None));
    }
    let raw_payload: Option<String> = latest_row.get(4);
    let Some(raw_payload) = raw_payload else {
        return Ok((close_verdict, None, None));
    };
    let record: EvaluationRecord = serde_json::from_str(&raw_payload).map_err(|err| {
        DomainError::InvalidInput(format!(
            "corrupt verification projection record json: {err}"
        ))
    })?;
    let created_at: SystemTime = latest_row.get(5);
    let latest_eval = TaskEvaluationEntry {
        seq: latest_row.get(0),
        event_id: latest_row.get(1),
        kind: latest_kind.clone(),
        actor: latest_row.get(3),
        created_at: format_system_time_rfc3339(created_at),
        record,
    };

    let pending_attestation = if status != "closed"
        && latest_kind == EVENT_VERIFY_UNVERIFIABLE
        && latest_eval.record.awaiting_attestation
    {
        let current_ctx = match precomputed_context_digest {
            Some(ctx) => ctx.to_string(),
            None => {
                let criteria = enumerate_criteria(acceptance_criteria);
                let notes = load_task_notes_asc_tx(tx, task_id).await?;
                let pointers = load_evidence_pointers_tx(tx, task_id, &notes).await?;
                evaluation_context_digest(title, description, &criteria, &pointers)?
            }
        };
        if latest_eval.record.context_digest == current_ctx {
            Some(PendingAttestation {
                event_id: latest_eval.event_id.clone(),
                recorded_at: latest_eval.created_at.clone(),
                context_digest: latest_eval.record.context_digest.clone(),
                passed_criteria: latest_eval.record.passed_criteria.clone(),
                blocked_criteria: latest_eval.record.blocked_criteria.clone(),
            })
        } else {
            None
        }
    } else {
        None
    };

    Ok((close_verdict, Some(latest_eval), pending_attestation))
}

/// Core transactional implementation of Phase 3 verification evaluation,
/// shared by `WriteStore::evaluate_close` and `WriteStore::submit_review_verdict`
/// so there is one evaluation store and zero divergence.
///
/// Enforces self-review refusal against the task's `claimed_by` and latest
/// `work`-mode dispatch actor.
pub(crate) async fn evaluate_close_in_tx(
    tx: &Transaction<'_>,
    input: &EvaluateCloseInput,
    require_artifact_sources: bool,
) -> Result<CloseResult, StoreError> {
    let task_id = require_task_id(&input.task_id, "task id")?;
    let actor = input.actor.trim().to_string();
    let reason = input.reason.trim().to_string();
    let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

    let task = lock_task_for_close_tx(tx, &task_id).await?;
    if task.agg.status == TaskStatus::Closed {
        return Err(StoreError::InvalidTransition(format!(
            "task {task_id} is already closed"
        )));
    }

    // Refuse self-review: enforce both session token binding (if present) and
    // distinct reviewer actor against worker claim / work dispatch actor.
    let session = resolve_required_session_tx(tx, input.session_token.as_deref()).await?;
    if let Some(ref sess) = session {
        let work_actor = load_latest_work_dispatch_actor_tx(tx, &task_id).await?;
        let _ = authorize_review_action_with_session(
            &task_id,
            None,
            &actor,
            task.agg.claim.holder(),
            work_actor.as_deref(),
            Some(sess),
        )
        .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;
    } else {
        check_self_review_tx(tx, &task_id, &actor, task.agg.claim.holder()).await?;
    }

    let criteria_set = enumerate_criteria(&task.acceptance_criteria);
    let validated = evaluate_criteria(&criteria_set, &input.evaluation)?;
    let task_artifacts = load_evidence_artifacts_tx(tx, &task_id, None, 1000).await?;
    let bound_artifacts = validate_criterion_artifact_bindings(
        &validated.criteria,
        &task_artifacts,
        require_artifact_sources,
    )?;
    let notes = load_task_notes_asc_tx(tx, &task_id).await?;
    let pointers = load_evidence_pointers_tx(tx, &task_id, &notes).await?;
    let crit_digest = criteria_digest(&criteria_set)?;
    let ctx_digest =
        evaluation_context_digest(&task.title, &task.description, &criteria_set, &pointers)?;

    let result = match validated.outcome {
        EvaluationOutcome::Passed => {
            let verdict_id = mint_protocol_id("vrd")?;
            let mut evidence = json!({
                "derived": validated.derived,
                "criteria_digest": crit_digest,
                "context_digest": ctx_digest,
                "criteria": validated.criteria,
            });
            if !bound_artifacts.is_empty() {
                evidence["bound_artifacts"] = json!(bound_artifacts);
            }
            let verdict = insert_close_verdict_tx(
                tx,
                &verdict_id,
                &task_id,
                VERDICT_KIND_VERIFIED,
                &actor,
                &reason,
                &evidence,
                now,
            )
            .await?;
            let close_tr = transition_task(
                &task.agg,
                TaskCommand::Close {
                    verdict_kind: VerdictKind::Verified,
                    verdict_id: verdict.id.clone(),
                    actor: actor.clone(),
                    reason: reason.clone(),
                },
                now,
            )?;
            persist_task_aggregate_tx(tx, &close_tr.next, now, true).await?;

            let (event_id, event_seq) = append_event_with_seq_tx(
                tx,
                EVENT_TASK_CLOSED,
                "task",
                &task_id,
                &actor,
                &json!({
                    "verdict_id": verdict.id,
                    "kind": VERDICT_KIND_VERIFIED,
                    "reason": reason,
                    "derived": validated.derived,
                    "criteria_count": validated.passed.len(),
                    "criteria_digest": crit_digest,
                    "context_digest": ctx_digest,
                }),
                now,
            )
            .await?;
            execute_close_side_effects_tx(
                tx,
                &task_id,
                &actor,
                &reason,
                &close_tr.side_effects,
                now,
            )
            .await?;
            upsert_verification_state_tx(
                tx,
                UpsertVerificationProjection {
                    task_id: &task_id,
                    event_seq,
                    event_id: &event_id,
                    event_kind: EVENT_TASK_CLOSED,
                    actor: &actor,
                    created_at: now,
                    record_json: None,
                    context_digest: Some(&ctx_digest),
                    awaiting_attestation: false,
                },
            )
            .await?;

            let cascade = load_task_dag_tx(tx, now, Some(&task_id))
                .await?
                .unblock_cascade(&task_id);

            CloseResult {
                task_id: task_id.clone(),
                closed: true,
                outcome: CloseOutcome::Verified,
                status: TaskStatus::Closed,
                verdict: Some(verdict),
                evaluation: None,
                pending_attestation: None,
                event_id: Some(event_id),
                note_seq: None,
                unblocked_task_ids: cascade.unblocked_task_ids,
                open_child_ids: cascade.open_child_ids,
            }
        }
        EvaluationOutcome::Failed => {
            let record = EvaluationRecord {
                outcome: EvaluationOutcome::Failed,
                derived: validated.derived,
                criteria_digest: crit_digest,
                context_digest: ctx_digest,
                criteria: validated.criteria.clone(),
                passed_criteria: validated.passed.clone(),
                failed_criteria: validated.failed.clone(),
                blocked_criteria: validated.blocked.clone(),
                weak: validated.weak.clone(),
                reason: reason.clone(),
                awaiting_attestation: false,
                blocked_by_failure_event_id: None,
                bound_artifacts: bound_artifacts.clone(),
            };
            let payload = serialize_eval_record(&record)?;
            let (event_id, event_seq) = append_event_with_seq_tx(
                tx,
                EVENT_VERIFY_FAILED,
                "task",
                &task_id,
                &actor,
                &payload,
                now,
            )
            .await?;
            upsert_verification_state_tx(
                tx,
                UpsertVerificationProjection {
                    task_id: &task_id,
                    event_seq,
                    event_id: &event_id,
                    event_kind: EVENT_VERIFY_FAILED,
                    actor: &actor,
                    created_at: now,
                    record_json: Some(&payload),
                    context_digest: Some(&record.context_digest),
                    awaiting_attestation: false,
                },
            )
            .await?;
            touch_task_updated_tx(tx, &task_id, now).await?;

            CloseResult {
                task_id: task_id.clone(),
                closed: false,
                outcome: CloseOutcome::Failed,
                status: task.agg.status,
                verdict: None,
                evaluation: Some(record),
                pending_attestation: None,
                event_id: Some(event_id),
                note_seq: None,
                unblocked_task_ids: Vec::new(),
                open_child_ids: Vec::new(),
            }
        }
        EvaluationOutcome::Weak => {
            let weak = validated
                .weak
                .clone()
                .expect("Weak outcome guarantees weak criteria metadata");
            let record = EvaluationRecord {
                outcome: EvaluationOutcome::Weak,
                derived: validated.derived,
                criteria_digest: crit_digest,
                context_digest: ctx_digest,
                criteria: validated.criteria,
                passed_criteria: validated.passed,
                failed_criteria: Vec::new(),
                blocked_criteria: validated.blocked,
                weak: Some(weak.clone()),
                reason: reason.clone(),
                awaiting_attestation: false,
                blocked_by_failure_event_id: None,
                bound_artifacts: bound_artifacts.clone(),
            };
            let payload = serialize_eval_record(&record)?;
            let (event_id, event_seq) = append_event_with_seq_tx(
                tx,
                EVENT_VERIFY_WEAK,
                "task",
                &task_id,
                &actor,
                &payload,
                now,
            )
            .await?;
            upsert_verification_state_tx(
                tx,
                UpsertVerificationProjection {
                    task_id: &task_id,
                    event_seq,
                    event_id: &event_id,
                    event_kind: EVENT_VERIFY_WEAK,
                    actor: &actor,
                    created_at: now,
                    record_json: Some(&payload),
                    context_digest: Some(&record.context_digest),
                    awaiting_attestation: false,
                },
            )
            .await?;
            touch_task_updated_tx(tx, &task_id, now).await?;

            CloseResult {
                task_id: task_id.clone(),
                closed: false,
                outcome: CloseOutcome::Weak,
                status: task.agg.status,
                verdict: None,
                evaluation: Some(record),
                pending_attestation: None,
                event_id: Some(event_id),
                note_seq: None,
                unblocked_task_ids: Vec::new(),
                open_child_ids: Vec::new(),
            }
        }
        EvaluationOutcome::Unverifiable => {
            // "Couldn't verify" never outranks a standing failed verdict
            // for the same criteria + evidence context.
            let standing_failure =
                find_standing_failure_for_context_tx(tx, &task_id, &ctx_digest).await?;
            let awaiting_attestation = standing_failure.is_none();

            let record = EvaluationRecord {
                outcome: EvaluationOutcome::Unverifiable,
                derived: validated.derived,
                criteria_digest: crit_digest,
                context_digest: ctx_digest.clone(),
                criteria: validated.criteria,
                passed_criteria: validated.passed.clone(),
                failed_criteria: Vec::new(),
                blocked_criteria: validated.blocked.clone(),
                weak: None,
                reason: reason.clone(),
                awaiting_attestation,
                blocked_by_failure_event_id: standing_failure.clone(),
                bound_artifacts,
            };
            let payload = serialize_eval_record(&record)?;
            let (event_id, event_seq) = append_event_with_seq_tx(
                tx,
                EVENT_VERIFY_UNVERIFIABLE,
                "task",
                &task_id,
                &actor,
                &payload,
                now,
            )
            .await?;
            upsert_verification_state_tx(
                tx,
                UpsertVerificationProjection {
                    task_id: &task_id,
                    event_seq,
                    event_id: &event_id,
                    event_kind: EVENT_VERIFY_UNVERIFIABLE,
                    actor: &actor,
                    created_at: now,
                    record_json: Some(&payload),
                    context_digest: Some(&record.context_digest),
                    awaiting_attestation,
                },
            )
            .await?;
            touch_task_updated_tx(tx, &task_id, now).await?;

            let pending = if awaiting_attestation {
                Some(PendingAttestation {
                    event_id: event_id.clone(),
                    recorded_at: format_system_time_rfc3339(now),
                    context_digest: ctx_digest,
                    passed_criteria: validated.passed,
                    blocked_criteria: validated.blocked,
                })
            } else {
                None
            };

            CloseResult {
                task_id: task_id.clone(),
                closed: false,
                outcome: CloseOutcome::Unverifiable,
                status: task.agg.status,
                verdict: None,
                evaluation: Some(record),
                pending_attestation: pending,
                event_id: Some(event_id),
                note_seq: None,
                unblocked_task_ids: Vec::new(),
                open_child_ids: Vec::new(),
            }
        }
    };

    Ok(result)
}

// ---------------------------------------------------------------------------
// Internal transaction helpers
// ---------------------------------------------------------------------------

struct LockedTaskForClose {
    title: String,
    description: String,
    acceptance_criteria: String,
    agg: TaskAggregate,
}

struct RawVerificationEvent {
    event_id: String,
    kind: String,
    payload: Value,
}

async fn execute_close_side_effects_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    reason: &str,
    side_effects: &[StoreSideEffect],
    now: SystemTime,
) -> Result<(), StoreError> {
    for effect in side_effects {
        match effect {
            StoreSideEffect::MarkDispatchesClosed => {
                mark_task_dispatches_closed_tx(tx, task_id, now).await?;
            }
            StoreSideEffect::SyncReviewLoopOnClose { verdict_kind } => match verdict_kind {
                VerdictKind::Attested => {
                    mark_review_loop_attested_closed_tx(tx, task_id, now).await?;
                }
                VerdictKind::Operator => {
                    sync_review_loop_on_operator_close_tx(tx, task_id, actor, reason, now).await?;
                }
                VerdictKind::Verified | VerdictKind::LegacyImport => {}
            },
            StoreSideEffect::SettleMessagesOnClose => {
                settle_messages_on_task_close_tx(tx, task_id, actor, now).await?;
            }
            StoreSideEffect::ReleaseTaskLeasesOnClose => {
                release_task_leases_on_close_tx(tx, task_id, actor, now).await?;
            }
        }
    }
    Ok(())
}

async fn lock_task_notes_tx(tx: &Transaction<'_>, task_id: &str) -> Result<(), StoreError> {
    let lock_id = advisory_lock_id("task_notes", task_id);
    tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "acquire task_notes advisory lock",
            source,
        })?;
    Ok(())
}

async fn lock_task_for_close_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<LockedTaskForClose, StoreError> {
    let agg = load_task_aggregate_for_update_tx(tx, task_id).await?;
    let row = tx
        .query_one(
            "SELECT title, description, acceptance_criteria \
             FROM qm.tasks WHERE id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read locked task metadata for close",
            source,
        })?;
    Ok(LockedTaskForClose {
        title: row.get(0),
        description: row.get(1),
        acceptance_criteria: row.get(2),
        agg,
    })
}

pub(crate) async fn load_task_notes_asc_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Vec<TaskNote>, StoreError> {
    let rows = tx
        .query(
            "SELECT id, seq, actor, body, created_at \
             FROM qm.task_notes \
             WHERE task_id = $1 \
             ORDER BY seq ASC, id ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load task notes for verification",
            source,
        })?;
    Ok(rows
        .into_iter()
        .map(|r| {
            let created_at: SystemTime = r.get(4);
            TaskNote {
                id: r.get(0),
                seq: r.get(1),
                actor: r.get(2),
                body: r.get(3),
                created_at: format_system_time_rfc3339(created_at),
            }
        })
        .collect())
}

async fn load_latest_verification_event_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<RawVerificationEvent>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT latest_event_id, latest_event_kind, latest_record_json::text \
             FROM qm.task_verification_state \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load latest verification state projection",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };
    let raw_payload: Option<String> = row.get(2);
    let payload: Value = match raw_payload {
        Some(raw) => serde_json::from_str(&raw).map_err(|err| {
            DomainError::InvalidInput(format!(
                "corrupt verification projection record json: {err}"
            ))
        })?,
        None => Value::Null,
    };
    Ok(Some(RawVerificationEvent {
        event_id: row.get(0),
        kind: row.get(1),
        payload,
    }))
}

async fn find_standing_failure_for_context_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    context_digest: &str,
) -> Result<Option<String>, StoreError> {
    // O(1) fast path via materialized qm.task_verification_state projection.
    let proj = tx
        .query_opt(
            "SELECT standing_failure_event_id, standing_failure_digest \
             FROM qm.task_verification_state \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check standing failure in verification projection",
            source,
        })?;
    match proj {
        None => return Ok(None),
        Some(row) => {
            let sf_id: Option<String> = row.get(0);
            let sf_digest: Option<String> = row.get(1);
            if sf_id.is_none() {
                return Ok(None);
            }
            if sf_digest.as_deref() == Some(context_digest) {
                return Ok(sf_id);
            }
        }
    }

    // Fallback when a standing failure exists for a different digest (e.g.
    // criteria changed and later reverted back to an earlier failed context).
    let last_closed_seq: i64 = tx
        .query_one(
            "SELECT COALESCE(MAX(seq), 0) \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = $1 \
               AND kind = $2",
            &[&task_id, &EVENT_TASK_CLOSED],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "find last task.closed seq",
            source,
        })?
        .get(0);

    let row = tx
        .query_opt(
            "SELECT event_id \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = $1 \
               AND kind = $2 \
               AND seq > $3 \
               AND payload->>'context_digest' = $4 \
             ORDER BY seq DESC \
             LIMIT 1",
            &[
                &task_id,
                &EVENT_VERIFY_FAILED,
                &last_closed_seq,
                &context_digest,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check standing failed verdict for context",
            source,
        })?;
    Ok(row.map(|r| r.get(0)))
}

#[allow(clippy::too_many_arguments)]
async fn insert_close_verdict_tx(
    tx: &Transaction<'_>,
    verdict_id: &str,
    task_id: &str,
    kind: &str,
    actor: &str,
    reason: &str,
    evidence: &Value,
    verified_at: SystemTime,
) -> Result<CloseVerdict, StoreError> {
    let evidence_text = serde_json::to_string(evidence)
        .map_err(|err| DomainError::InvalidInput(format!("serialize verdict evidence: {err}")))?;
    let row = tx
        .query_one(
            "INSERT INTO qm.close_verdicts \
                 (id, task_id, kind, actor, reason, evidence, verified_at) \
             VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7) \
             RETURNING id, task_id, kind, actor, reason, evidence::text, verified_at",
            &[
                &verdict_id,
                &task_id,
                &kind,
                &actor,
                &reason,
                &evidence_text,
                &verified_at,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.close_verdicts",
            source,
        })?;
    scan_close_verdict(&row)
}

async fn touch_task_updated_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    at: SystemTime,
) -> Result<(), StoreError> {
    tx.execute(
        "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
        &[&task_id, &at],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "touch task updated_at",
        source,
    })?;
    Ok(())
}

fn serialize_eval_record(record: &EvaluationRecord) -> Result<Value, StoreError> {
    serde_json::to_value(record).map_err(|err| {
        DomainError::InvalidInput(format!("serialize evaluation record: {err}")).into()
    })
}

fn scan_close_verdict(row: &Row) -> Result<CloseVerdict, StoreError> {
    let kind_raw: String = row.get(2);
    let kind = VerdictKind::parse(&kind_raw)?;
    let raw_evidence: String = row.get(5);
    let evidence: Value = serde_json::from_str(&raw_evidence).map_err(|err| {
        DomainError::InvalidInput(format!("corrupt close verdict evidence json: {err}"))
    })?;
    let verified_at: SystemTime = row.get(6);
    Ok(CloseVerdict {
        id: row.get(0),
        task_id: row.get(1),
        kind,
        actor: row.get(3),
        reason: row.get(4),
        evidence,
        verified_at: format_system_time_rfc3339(verified_at),
    })
}

fn scan_evaluation_entry(row: &Row) -> Result<TaskEvaluationEntry, StoreError> {
    let raw_payload: String = row.get(4);
    let record: EvaluationRecord = serde_json::from_str(&raw_payload).map_err(|err| {
        DomainError::InvalidInput(format!("corrupt evaluation event payload json: {err}"))
    })?;
    let created_at: SystemTime = row.get(5);
    Ok(TaskEvaluationEntry {
        seq: row.get(0),
        event_id: row.get(1),
        kind: row.get(2),
        actor: row.get(3),
        created_at: format_system_time_rfc3339(created_at),
        record,
    })
}
