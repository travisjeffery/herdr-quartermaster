use std::path::Path;
use std::time::SystemTime;

use qm_herdr::{HerdrBackend, HerdrError, ReadinessPolicy};
use qm_store::{
    agent_name_for_task, classify_worker_pane_status,
    has_current_round_ready_for_verification_note, has_current_round_submission, parse_rfc3339_utc,
    reviewer_agent_name_for_task, ActiveScheduledTaskRecord, DispatchMode, DomainError, QmConfig,
    RecordScheduleStuckInput, ReviewLoop, ScheduledPaneState, TaskThrashAlert, WriteStore,
    DEFAULT_REVIEWER_ROLE, REVIEW_STATE_CHANGES_REQUESTED,
};
use serde::Serialize;

use crate::dispatch::CliError;
use crate::review::{execute_review_start_with_policy, ReviewStartOutcome, ReviewStartRequest};

/// Request parameters for `quartermaster-rs schedules reconcile`.
#[derive(Debug, Clone)]
pub struct ScheduleReconcileRequest {
    pub dry_run: bool,
    pub actor: String,
    pub reviewer_role: String,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub notes_limit: i64,
}

/// Action taken (or previewed in `--dry-run`) for one scheduled task.
#[derive(Debug, Clone, Copy, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ScheduleReconcileAction {
    ReviewStarted,
    AlreadyWorking,
    WaitingForReadiness,
    SkippedNeedsMe,
    StuckAlerted,
    StuckAlreadyAlerted,
    WouldStartReview,
    WouldAlertStuck,
}

/// Per-task result emitted by `quartermaster-rs schedules reconcile`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ScheduleReconcileItem {
    pub task_id: String,
    pub schedule_name: String,
    pub task_status: String,
    pub action: ScheduleReconcileAction,
    pub reason_code: String,
    pub summary: String,
    pub alert_recorded: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub review_outcome: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub review_round: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_agent_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_pane_id: Option<String>,
}

/// Top-level structured report returned by `quartermaster-rs schedules reconcile`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ScheduleReconcileReport {
    pub locked: bool,
    pub skipped_locked: bool,
    pub dry_run: bool,
    pub scanned: usize,
    pub reviews_started: usize,
    pub stuck_count: usize,
    pub alerts_recorded: usize,
    pub items: Vec<ScheduleReconcileItem>,
}

/// Runs one in-process reconciliation pass across all non-closed tasks carrying
/// a `schedule:*` label:
///
/// - Guards the entire check-and-start pass with a dedicated session-level
///   PostgreSQL advisory lock so overlapping timer/manual invocations cannot
///   double-start reviews or emit duplicate alerts.
/// - Starts independent reviews in-process via [`execute_review_start_with_policy`]
///   with `allow_idle_worker = true` only when a worker is `idle`/`done`/`exited`
///   and has left a current-round `READY FOR VERIFICATION` note.
/// - Treats reviewer panes that are `idle`/`done`/`blocked`/`exited` without a
///   verdict (or `changes_requested` loops with no active/ready worker) as stuck
///   and emits deduplicated `STUCK ACTIVE:` notes + `schedule.stuck` events.
/// - Surfaces `open` and `blocked` scheduled tasks instead of silently skipping
///   them.
/// - Never closes tasks itself and never writes `schedule.evaluated` events.
pub async fn execute_schedule_reconcile(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ScheduleReconcileRequest,
) -> Result<ScheduleReconcileReport, CliError> {
    execute_schedule_reconcile_with_policy(
        writer,
        cfg,
        state_dir,
        herdr,
        req,
        ReadinessPolicy::from_env(),
    )
    .await
}

/// Variant of [`execute_schedule_reconcile`] accepting an explicit
/// [`ReadinessPolicy`] for deterministic tests.
pub async fn execute_schedule_reconcile_with_policy(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ScheduleReconcileRequest,
    readiness: ReadinessPolicy,
) -> Result<ScheduleReconcileReport, CliError> {
    if req.notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("--notes-limit must be non-negative".to_string()).into(),
        );
    }

    let Some(lock) = writer.try_acquire_reconcile_lock().await? else {
        return Ok(ScheduleReconcileReport {
            locked: false,
            skipped_locked: true,
            dry_run: req.dry_run,
            scanned: 0,
            reviews_started: 0,
            stuck_count: 0,
            alerts_recorded: 0,
            items: Vec::new(),
        });
    };

    let result = reconcile_locked(writer, cfg, state_dir, herdr, req, readiness).await;
    lock.release().await;
    result
}

async fn reconcile_locked(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ScheduleReconcileRequest,
    readiness: ReadinessPolicy,
) -> Result<ScheduleReconcileReport, CliError> {
    let tasks = writer.list_active_scheduled_tasks().await?;
    let thrashing_alerts = writer.list_thrashing_tasks().await.unwrap_or_default();
    let thrash_by_task: std::collections::HashMap<&str, &TaskThrashAlert> = thrashing_alerts
        .iter()
        .map(|a| (a.task_id.as_str(), a))
        .collect();
    let mut items = Vec::with_capacity(tasks.len());
    let mut reviews_started = 0usize;
    let mut stuck_count = 0usize;
    let mut alerts_recorded = 0usize;

    for task in &tasks {
        let thrash = thrash_by_task.get(task.id.as_str()).copied();
        let item = reconcile_single_scheduled_task(
            writer, cfg, state_dir, herdr, req, readiness, task, thrash,
        )
        .await?;
        match item.action {
            ScheduleReconcileAction::ReviewStarted => reviews_started += 1,
            ScheduleReconcileAction::StuckAlerted
            | ScheduleReconcileAction::StuckAlreadyAlerted
            | ScheduleReconcileAction::WouldAlertStuck => stuck_count += 1,
            _ => {}
        }
        if item.alert_recorded {
            alerts_recorded += 1;
        }
        items.push(item);
    }

    Ok(ScheduleReconcileReport {
        locked: true,
        skipped_locked: false,
        dry_run: req.dry_run,
        scanned: tasks.len(),
        reviews_started,
        stuck_count,
        alerts_recorded,
        items,
    })
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn reconcile_single_scheduled_task(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ScheduleReconcileRequest,
    readiness: ReadinessPolicy,
    task: &ActiveScheduledTaskRecord,
    thrashing: Option<&TaskThrashAlert>,
) -> Result<ScheduleReconcileItem, CliError> {
    // 1. Open / blocked / needs_me statuses are handled directly without
    //    assuming a live worker pane.
    match task.status.as_str() {
        "open" => {
            let (reason_code, summary) = if task.has_dispatch_failure {
                (
                    "dispatch_failed_open",
                    "scheduled task is open after dispatch failure",
                )
            } else {
                ("task_open", "scheduled task is open and unclaimed")
            };
            return record_stuck_item(writer, req, task, reason_code, summary, None, None).await;
        }
        "blocked" => {
            return record_stuck_item(
                writer,
                req,
                task,
                "task_blocked",
                "scheduled task is blocked",
                None,
                None,
            )
            .await;
        }
        "needs_me" => {
            return Ok(ScheduleReconcileItem {
                task_id: task.id.clone(),
                schedule_name: task.schedule_name.clone(),
                task_status: task.status.clone(),
                action: ScheduleReconcileAction::SkippedNeedsMe,
                reason_code: "needs_me".to_string(),
                summary: "task is paused awaiting operator decision".to_string(),
                alert_recorded: false,
                review_outcome: None,
                review_round: None,
                reviewer_agent_name: None,
                reviewer_pane_id: None,
            });
        }
        _ => {}
    }

    // 2. Inspect existing review loop before looking at the worker pane so a
    //    wedged reviewer is detected immediately rather than treated as running.
    let review_loop = writer.review_loop(&task.id).await?;
    if let Some(ref lp) = review_loop {
        match lp.typed_state() {
            qm_store::ReviewLoopState::Pending { round: _ } => {
                let pending_round = lp
                    .pending_round()
                    .map(|r| r.round)
                    .unwrap_or(lp.current_round);
                let rev_agent_name = reviewer_agent_name_for_task(&task.id, pending_round);
                let verify_dispatch = writer
                    .latest_dispatch_by_mode(&task.id, DispatchMode::Verify)
                    .await?;
                let verify_pane = verify_dispatch
                    .as_ref()
                    .filter(|d| d.agent_name == rev_agent_name)
                    .map(|d| d.pane_id.as_str());
                let running_rev = herdr
                    .find_running_agent(&rev_agent_name, verify_pane)
                    .await?;
                let pane_state =
                    classify_worker_pane_status(running_rev.as_ref().map(|a| a.status.as_str()));
                return match pane_state {
                    ScheduledPaneState::Working => {
                        if !req.dry_run {
                            let _ = writer
                                .clear_schedule_stuck_if_active(
                                    &task.id,
                                    &req.actor,
                                    "reviewer_working",
                                    None,
                                )
                                .await;
                        }
                        Ok(ScheduleReconcileItem {
                            task_id: task.id.clone(),
                            schedule_name: task.schedule_name.clone(),
                            task_status: task.status.clone(),
                            action: ScheduleReconcileAction::AlreadyWorking,
                            reason_code: "reviewer_working".to_string(),
                            summary: format!("reviewer round {pending_round} is actively working"),
                            alert_recorded: false,
                            review_outcome: None,
                            review_round: Some(pending_round),
                            reviewer_agent_name: running_rev.as_ref().map(|a| a.name.clone()),
                            reviewer_pane_id: running_rev.as_ref().map(|a| a.pane_id.clone()),
                        })
                    }
                    ScheduledPaneState::IdleOrDone => {
                        let status_word = running_rev
                            .as_ref()
                            .map(|a| a.status.trim().to_ascii_lowercase())
                            .unwrap_or_else(|| "idle".to_string());
                        let summary = format!(
                            "reviewer round {pending_round} pane is {status_word} without a verdict"
                        );
                        record_stuck_item(
                            writer,
                            req,
                            task,
                            "reviewer_idle_without_verdict",
                            &summary,
                            Some(pane_state.as_str()),
                            Some(pending_round),
                        )
                        .await
                    }
                    ScheduledPaneState::Blocked => {
                        let summary = format!(
                            "reviewer round {pending_round} pane is blocked without a verdict"
                        );
                        record_stuck_item(
                            writer,
                            req,
                            task,
                            "reviewer_blocked",
                            &summary,
                            Some(pane_state.as_str()),
                            Some(pending_round),
                        )
                        .await
                    }
                    ScheduledPaneState::Exited => {
                        let summary =
                            format!("reviewer round {pending_round} pane exited without a verdict");
                        record_stuck_item(
                            writer,
                            req,
                            task,
                            "reviewer_exited_without_verdict",
                            &summary,
                            Some(pane_state.as_str()),
                            Some(pending_round),
                        )
                        .await
                    }
                    ScheduledPaneState::Unknown => {
                        let summary = format!(
                            "reviewer round {pending_round} pane status is unclassified/unknown without a verdict"
                        );
                        record_stuck_item(
                            writer,
                            req,
                            task,
                            "reviewer_status_unknown",
                            &summary,
                            Some(pane_state.as_str()),
                            Some(pending_round),
                        )
                        .await
                    }
                };
            }
            qm_store::ReviewLoopState::Escalated { round, reason } => {
                let (reason_code, summary) = match reason {
                    qm_store::EscalationReason::AwaitingAttestation => (
                        "awaiting_attestation",
                        "review routed to operator for attestation",
                    ),
                    qm_store::EscalationReason::MaxRoundsReached
                    | qm_store::EscalationReason::Other => (
                        "review_escalated",
                        "review loop escalated for operator attention",
                    ),
                };
                return record_stuck_item(
                    writer,
                    req,
                    task,
                    reason_code,
                    summary,
                    None,
                    Some(round),
                )
                .await;
            }
            qm_store::ReviewLoopState::CanMerge { round } => {
                return record_stuck_item(
                    writer,
                    req,
                    task,
                    "review_passed_unclosed",
                    "review passed but scheduled task is still non-closed",
                    None,
                    Some(round),
                )
                .await;
            }
            qm_store::ReviewLoopState::ChangesRequested { .. }
            | qm_store::ReviewLoopState::Uninitialized => {
                // Handled below: allow a fresh review round only if the worker
                // posted a new current-round READY FOR VERIFICATION note after
                // the latest verdict; otherwise treat as stalled.
            }
        }
    }

    // 3. Inspect worker pane state and current-round readiness note.
    let work_dispatch = writer
        .latest_dispatch_by_mode(&task.id, DispatchMode::Work)
        .await?;
    let worker_agent_name = work_dispatch
        .as_ref()
        .map(|d| d.agent_name.clone())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| agent_name_for_task(&task.id));
    let work_pane = work_dispatch.as_ref().map(|d| d.pane_id.as_str());
    let running_worker = herdr
        .find_running_agent(&worker_agent_name, work_pane)
        .await?;
    let worker_state =
        classify_worker_pane_status(running_worker.as_ref().map(|a| a.status.as_str()));

    let latest_work_dispatch_at: Option<SystemTime> = work_dispatch
        .as_ref()
        .and_then(|d| parse_rfc3339_utc(&d.dispatched_at).ok());
    let latest_verdict_at: Option<SystemTime> = latest_review_verdict_at(review_loop.as_ref());
    let in_changes_requested = review_loop
        .as_ref()
        .is_some_and(|lp| lp.state == REVIEW_STATE_CHANGES_REQUESTED);

    match worker_state {
        ScheduledPaneState::Working => {
            // Even when Herdr reports `working`, surface a hook-detected
            // stall/thrash loop immediately instead of hiding infinite loops.
            if let Some(alert) = thrashing {
                let summary = format!("worker thrashing detected: {}", alert.summary);
                return record_stuck_item(
                    writer,
                    req,
                    task,
                    "worker_thrashing",
                    &summary,
                    Some(worker_state.as_str()),
                    review_loop.as_ref().map(|l| l.current_round),
                )
                .await;
            }
            if !req.dry_run {
                let _ = writer
                    .clear_schedule_stuck_if_active(&task.id, &req.actor, "worker_working", None)
                    .await;
            }
            return Ok(ScheduleReconcileItem {
                task_id: task.id.clone(),
                schedule_name: task.schedule_name.clone(),
                task_status: task.status.clone(),
                action: ScheduleReconcileAction::AlreadyWorking,
                reason_code: "worker_working".to_string(),
                summary: "worker pane is actively working".to_string(),
                alert_recorded: false,
                review_outcome: None,
                review_round: review_loop.as_ref().map(|l| l.current_round),
                reviewer_agent_name: None,
                reviewer_pane_id: None,
            });
        }
        ScheduledPaneState::Blocked => {
            return record_stuck_item(
                writer,
                req,
                task,
                "worker_blocked",
                "worker pane is blocked",
                Some(worker_state.as_str()),
                review_loop.as_ref().map(|l| l.current_round),
            )
            .await;
        }
        ScheduledPaneState::Unknown => {
            return record_stuck_item(
                writer,
                req,
                task,
                "worker_status_unknown",
                "worker pane status is unclassified/unknown",
                Some(worker_state.as_str()),
                review_loop.as_ref().map(|l| l.current_round),
            )
            .await;
        }
        ScheduledPaneState::IdleOrDone | ScheduledPaneState::Exited => {
            // Prefer first-class typed submissions (`quartermaster submit`, T2.4),
            // falling back to current-round `READY FOR VERIFICATION` notes for
            // backward compatibility with legacy workers.
            let latest_submission = writer.latest_submission(&task.id).await?;
            let is_ready = if has_current_round_submission(
                latest_submission.as_ref(),
                latest_work_dispatch_at,
                latest_verdict_at,
            ) {
                true
            } else {
                let notes = writer.list_notes(&task.id).await?;
                has_current_round_ready_for_verification_note(
                    &notes,
                    latest_work_dispatch_at,
                    latest_verdict_at,
                )
            };
            if !is_ready {
                if in_changes_requested {
                    let round = review_loop.as_ref().map(|l| l.current_round);
                    let summary = "review requested changes and no worker is active or ready";
                    return record_stuck_item(
                        writer,
                        req,
                        task,
                        "changes_requested_stalled",
                        summary,
                        Some(worker_state.as_str()),
                        round,
                    )
                    .await;
                }
                if worker_state == ScheduledPaneState::Exited {
                    let (reason_code, summary) = if work_dispatch.is_none() {
                        (
                            "no_work_dispatch",
                            "in_progress scheduled task has no recorded work dispatch or live pane",
                        )
                    } else {
                        (
                            "worker_exited_without_readiness",
                            "worker pane exited without a current-round readiness note",
                        )
                    };
                    return record_stuck_item(
                        writer,
                        req,
                        task,
                        reason_code,
                        summary,
                        Some(worker_state.as_str()),
                        review_loop.as_ref().map(|l| l.current_round),
                    )
                    .await;
                }
                // Idle/done without a current-round readiness note: never use
                // dispatch-time elapsed grace to spawn a premature reviewer.
                return Ok(ScheduleReconcileItem {
                    task_id: task.id.clone(),
                    schedule_name: task.schedule_name.clone(),
                    task_status: task.status.clone(),
                    action: ScheduleReconcileAction::WaitingForReadiness,
                    reason_code: "worker_idle_no_readiness".to_string(),
                    summary: "worker pane is idle without a current-round readiness note"
                        .to_string(),
                    alert_recorded: false,
                    review_outcome: None,
                    review_round: review_loop.as_ref().map(|l| l.current_round),
                    reviewer_agent_name: None,
                    reviewer_pane_id: None,
                });
            }
        }
    }

    // 4. Current-round readiness confirmed and worker is idle/done/exited.
    if req.dry_run {
        return Ok(ScheduleReconcileItem {
            task_id: task.id.clone(),
            schedule_name: task.schedule_name.clone(),
            task_status: task.status.clone(),
            action: ScheduleReconcileAction::WouldStartReview,
            reason_code: "ready_for_review".to_string(),
            summary: "would start independent review in-process".to_string(),
            alert_recorded: false,
            review_outcome: None,
            review_round: review_loop.as_ref().map(|l| l.current_round + 1),
            reviewer_agent_name: None,
            reviewer_pane_id: None,
        });
    }

    let reviewer_role = if req.reviewer_role.trim().is_empty() {
        DEFAULT_REVIEWER_ROLE.to_string()
    } else {
        req.reviewer_role.trim().to_string()
    };

    let review_res = execute_review_start_with_policy(
        writer,
        cfg,
        state_dir,
        herdr,
        &ReviewStartRequest {
            task_id: task.id.clone(),
            head_sha: None,
            pr_url: String::new(),
            reviewer_role,
            reviewer_actor: None,
            agent_kind: req.agent_kind.clone(),
            model: req.model.clone(),
            max_rounds: None,
            reset: false,
            no_dispatch: false,
            focus: false,
            notes_limit: req.notes_limit,
            requested_by: req.actor.clone(),
            allow_idle_worker: true,
            skip_gates: false,
            session_token: None,
        },
        readiness,
    )
    .await;

    match review_res {
        Ok(out) => match out.outcome {
            ReviewStartOutcome::Dispatched => {
                let _ = writer
                    .clear_schedule_stuck_if_active(&task.id, &req.actor, "review_started", None)
                    .await;
                Ok(ScheduleReconcileItem {
                    task_id: task.id.clone(),
                    schedule_name: task.schedule_name.clone(),
                    task_status: task.status.clone(),
                    action: ScheduleReconcileAction::ReviewStarted,
                    reason_code: "review_started".to_string(),
                    summary: "independent review started".to_string(),
                    alert_recorded: false,
                    review_outcome: Some("dispatched".to_string()),
                    review_round: out.round,
                    reviewer_agent_name: out.agent_name,
                    reviewer_pane_id: out.pane_id,
                })
            }
            ReviewStartOutcome::WorkerRunning => Ok(ScheduleReconcileItem {
                task_id: task.id.clone(),
                schedule_name: task.schedule_name.clone(),
                task_status: task.status.clone(),
                action: ScheduleReconcileAction::AlreadyWorking,
                reason_code: "worker_working".to_string(),
                summary: "worker resumed working before review start".to_string(),
                alert_recorded: false,
                review_outcome: Some("worker_running".to_string()),
                review_round: out.round,
                reviewer_agent_name: None,
                reviewer_pane_id: None,
            }),
            ReviewStartOutcome::GateFailed => {
                let detail = out
                    .gate_results
                    .as_ref()
                    .map(|g| g.failed_gates.join("; "))
                    .filter(|s| !s.is_empty())
                    .unwrap_or_else(|| {
                        "deterministic pre-review conformance gate failed".to_string()
                    });
                record_stuck_item(
                    writer,
                    req,
                    task,
                    "review_gate_failed",
                    &detail,
                    None,
                    out.round,
                )
                .await
            }
            ReviewStartOutcome::ReviewerAlreadyRunning => {
                let rev_state = classify_worker_pane_status(
                    out.live_reviewer.as_ref().map(|a| a.status.as_str()),
                );
                if rev_state == ScheduledPaneState::Working {
                    Ok(ScheduleReconcileItem {
                        task_id: task.id.clone(),
                        schedule_name: task.schedule_name.clone(),
                        task_status: task.status.clone(),
                        action: ScheduleReconcileAction::AlreadyWorking,
                        reason_code: "reviewer_working".to_string(),
                        summary: "independent reviewer is actively working".to_string(),
                        alert_recorded: false,
                        review_outcome: Some("reviewer_already_running".to_string()),
                        review_round: out.round,
                        reviewer_agent_name: out.agent_name,
                        reviewer_pane_id: out.pane_id,
                    })
                } else {
                    record_stuck_item(
                        writer,
                        req,
                        task,
                        "reviewer_idle_without_verdict",
                        "reviewer pane is not working without a verdict",
                        Some(rev_state.as_str()),
                        out.round,
                    )
                    .await
                }
            }
            ReviewStartOutcome::AlreadyPassed => {
                record_stuck_item(
                    writer,
                    req,
                    task,
                    "review_passed_unclosed",
                    "review already passed but scheduled task is still non-closed",
                    Some(worker_state.as_str()),
                    out.round,
                )
                .await
            }
            ReviewStartOutcome::Recorded => Ok(ScheduleReconcileItem {
                task_id: task.id.clone(),
                schedule_name: task.schedule_name.clone(),
                task_status: task.status.clone(),
                action: ScheduleReconcileAction::ReviewStarted,
                reason_code: "review_recorded".to_string(),
                summary: "review round recorded".to_string(),
                alert_recorded: false,
                review_outcome: Some("recorded".to_string()),
                review_round: out.round,
                reviewer_agent_name: None,
                reviewer_pane_id: None,
            }),
        },
        Err(CliError::Herdr(err @ HerdrError::SocketNotFound(_))) => Err(CliError::Herdr(err)),
        Err(_err) => {
            // Keep alert notes strictly free of raw error output or pointers.
            record_stuck_item(
                writer,
                req,
                task,
                "review_start_failed",
                "failed to start independent review for ready scheduled task",
                Some(worker_state.as_str()),
                review_loop.as_ref().map(|l| l.current_round),
            )
            .await
        }
    }
}

async fn record_stuck_item(
    writer: &WriteStore,
    req: &ScheduleReconcileRequest,
    task: &ActiveScheduledTaskRecord,
    reason_code: &str,
    summary: &str,
    pane_state: Option<&str>,
    review_round: Option<i32>,
) -> Result<ScheduleReconcileItem, CliError> {
    if req.dry_run {
        return Ok(ScheduleReconcileItem {
            task_id: task.id.clone(),
            schedule_name: task.schedule_name.clone(),
            task_status: task.status.clone(),
            action: ScheduleReconcileAction::WouldAlertStuck,
            reason_code: reason_code.to_string(),
            summary: summary.to_string(),
            alert_recorded: false,
            review_outcome: None,
            review_round,
            reviewer_agent_name: None,
            reviewer_pane_id: None,
        });
    }

    let recorded = writer
        .record_schedule_stuck_transition(&RecordScheduleStuckInput {
            task_id: task.id.clone(),
            schedule_name: task.schedule_name.clone(),
            reason_code: reason_code.to_string(),
            summary: summary.to_string(),
            pane_state: pane_state.map(ToString::to_string),
            review_round,
            actor: req.actor.clone(),
            now: None,
        })
        .await?;

    Ok(ScheduleReconcileItem {
        task_id: task.id.clone(),
        schedule_name: task.schedule_name.clone(),
        task_status: task.status.clone(),
        action: if recorded {
            ScheduleReconcileAction::StuckAlerted
        } else {
            ScheduleReconcileAction::StuckAlreadyAlerted
        },
        reason_code: reason_code.to_string(),
        summary: summary.to_string(),
        alert_recorded: recorded,
        review_outcome: None,
        review_round,
        reviewer_agent_name: None,
        reviewer_pane_id: None,
    })
}

fn latest_review_verdict_at(review_loop: Option<&ReviewLoop>) -> Option<SystemTime> {
    review_loop?
        .rounds
        .iter()
        .filter_map(|r| r.verdict_at.as_deref())
        .filter_map(|ts| parse_rfc3339_utc(ts).ok())
        .max()
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::fs;
    use std::path::PathBuf;
    use std::sync::{Arc, Mutex};
    use std::time::{Duration, UNIX_EPOCH};

    use qm_herdr::{
        AgentInfo, BoxFuture, OpenPaneRequest, OpenedPane, RunningAgent, StartAgentRequest,
        StartedAgent,
    };
    use qm_store::{
        clean_posix_path, run_migrations, CatchupData, ClaimTaskInput, ConnectConfig,
        CreateTaskInput, CriterionEvaluation, CriterionStatus, EvaluationInput,
        RecordDispatchInput, RequestReviewInput, ReviewVerdictInput, ScheduleEntry, Store,
        StuckScheduledTask, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
        EVENT_SCHEDULE_EVALUATED, EVENT_SCHEDULE_STUCK, EVENT_SCHEDULE_STUCK_CLEARED,
        STUCK_ACTIVE_NOTE_PREFIX,
    };
    use tokio_postgres::{Config as PgConfig, NoTls};

    use super::*;
    use crate::render::{render_catchup, render_schedule_reconcile, render_schedules};

    const RECONCILE_TEST_DB: &str = "quartermaster_v1_sched_reconcile_test";
    const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
    const RECONCILE_TEST_LOCK_KEY: i64 = 0x514d_5631_5352_4543;

    #[derive(Default)]
    struct FakeHerdrState {
        agents: BTreeMap<String, RunningAgent>,
        open_calls: Vec<String>,
        start_calls: Vec<String>,
        prompt_calls: Vec<String>,
    }

    #[derive(Clone, Default)]
    struct FakeHerdr {
        state: Arc<Mutex<FakeHerdrState>>,
    }

    impl FakeHerdr {
        fn set_agent(&self, name: &str, status: &str, pane_id: &str) {
            self.state.lock().unwrap().agents.insert(
                name.to_string(),
                RunningAgent {
                    name: name.to_string(),
                    agent_kind: "claude".to_string(),
                    status: status.to_string(),
                    workspace_id: "w1".to_string(),
                    tab_id: "w1:t1".to_string(),
                    pane_id: pane_id.to_string(),
                    cwd: None,
                },
            );
        }

        fn remove_agent(&self, name: &str) {
            self.state.lock().unwrap().agents.remove(name);
        }
    }

    impl HerdrBackend for FakeHerdr {
        fn find_running_agent<'a>(
            &'a self,
            agent_name: &'a str,
            recorded_pane_id: Option<&'a str>,
        ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
            let name = agent_name.to_string();
            let pane = recorded_pane_id.map(ToString::to_string);
            Box::pin(async move {
                let g = self.state.lock().unwrap();
                if let Some(a) = g.agents.get(&name) {
                    return Ok(Some(a.clone()));
                }
                if let Some(ref pid) = pane {
                    if let Some(a) = g.agents.values().find(|a| &a.pane_id == pid) {
                        return Ok(Some(a.clone()));
                    }
                }
                Ok(None)
            })
        }

        fn open_or_reuse_pane<'a>(
            &'a self,
            req: &'a OpenPaneRequest,
        ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
            let agent_name = req.agent_name.clone();
            Box::pin(async move {
                let mut g = self.state.lock().unwrap();
                g.open_calls.push(agent_name.clone());
                let idx = g.open_calls.len();
                let pane_id = format!("w1:p{idx}");
                g.agents.insert(
                    agent_name.clone(),
                    RunningAgent {
                        name: agent_name.clone(),
                        agent_kind: "claude".to_string(),
                        status: "working".to_string(),
                        workspace_id: "w1".to_string(),
                        tab_id: "w1:t1".to_string(),
                        pane_id: pane_id.clone(),
                        cwd: Some(req.worktree_path.clone()),
                    },
                );
                Ok(OpenedPane {
                    workspace_id: "w1".to_string(),
                    pane_id,
                    tab_id: Some("w1:t1".to_string()),
                    reused_workspace: false,
                })
            })
        }

        fn start_agent<'a>(
            &'a self,
            req: &'a StartAgentRequest,
        ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
            let name = req.agent_name.clone();
            let kind = req.kind.clone();
            let pane_id = req.pane_id.clone();
            let argv = req.args.clone();
            Box::pin(async move {
                let mut g = self.state.lock().unwrap();
                g.start_calls.push(name.clone());
                Ok(StartedAgent {
                    agent: AgentInfo {
                        name: Some(name),
                        agent: Some(kind),
                        agent_status: "idle".to_string(),
                        pane_id,
                        tab_id: "w1:t1".to_string(),
                        workspace_id: "w1".to_string(),
                        ..Default::default()
                    },
                    argv,
                })
            })
        }

        fn prompt_agent<'a>(
            &'a self,
            target: &'a str,
            _text: &'a str,
        ) -> BoxFuture<'a, Result<(), HerdrError>> {
            let target = target.to_string();
            Box::pin(async move {
                self.state.lock().unwrap().prompt_calls.push(target);
                Ok(())
            })
        }

        fn focus_dispatch<'a>(
            &'a self,
            _workspace_id: &'a str,
            _pane_id: &'a str,
            _agent_name: &'a str,
        ) -> BoxFuture<'a, Result<String, HerdrError>> {
            Box::pin(async { Ok("ok".to_string()) })
        }
    }

    fn temp_dir(tag: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "qm-cli-sched-reconcile-{tag}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn scratch_socket_or_skip(test_name: &str) -> Option<(String, String)> {
        let host = match std::env::var("QM_PG_SOCKET") {
            Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
            _ => {
                eprintln!(
                    "skipping {test_name}: QM_PG_SOCKET not set (refusing default live socket {DEFAULT_PG_SOCKET})"
                );
                return None;
            }
        };
        assert_ne!(
            clean_posix_path(&host),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "tests must never target the live postgres socket"
        );
        let user = std::env::var("QM_PG_USER")
            .ok()
            .filter(|v| !v.trim().is_empty())
            .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
        Some((host, user))
    }

    async fn setup_test_db(host: &str, user: &str) -> Option<(WriteStore, Store)> {
        assert_ne!(RECONCILE_TEST_DB, DEFAULT_PG_DB);
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(host);
        pg_cfg.dbname("postgres");
        pg_cfg.user(user);
        let (client, conn) = pg_cfg.connect(NoTls).await.ok()?;
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });

        client
            .execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
            .await
            .unwrap();
        let exists = client
            .query_opt(
                "SELECT 1 FROM pg_database WHERE datname = $1",
                &[&RECONCILE_TEST_DB],
            )
            .await
            .unwrap();
        if exists.is_none() {
            client
                .batch_execute(&format!("CREATE DATABASE {RECONCILE_TEST_DB}"))
                .await
                .unwrap();
        }
        client
            .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
            .await
            .unwrap();
        drop(client);
        let _ = driver.await;

        let connect_cfg = ConnectConfig::new(host, RECONCILE_TEST_DB, user);
        {
            let mut db_cfg = PgConfig::new();
            db_cfg.host(host);
            db_cfg.dbname(RECONCILE_TEST_DB);
            db_cfg.user(user);
            let (mut c, conn) = db_cfg.connect(NoTls).await.unwrap();
            let db_driver = tokio::spawn(async move {
                let _ = conn.await;
            });
            run_migrations(&mut c).await.unwrap();
            c.execute("SELECT pg_advisory_lock($1)", &[&RECONCILE_TEST_LOCK_KEY])
                .await
                .unwrap();
            c.batch_execute(
                "TRUNCATE TABLE qm.review_rounds, qm.review_loops, qm.messages, qm.decisions, \
                 qm.close_verdicts, qm.leases, qm.task_dependencies, qm.task_labels, qm.task_notes, \
                 qm.tasks, qm.schedule_runs, qm.events RESTART IDENTITY CASCADE",
            )
            .await
            .unwrap();
            let _ = c
                .execute("SELECT pg_advisory_unlock($1)", &[&RECONCILE_TEST_LOCK_KEY])
                .await;
            drop(c);
            let _ = db_driver.await;
        }
        let writer = WriteStore::connect(connect_cfg.clone()).await.unwrap();
        let store = Store::connect(connect_cfg).await.unwrap();
        Some((writer, store))
    }

    fn test_config() -> QmConfig {
        let raw = r#"
[store]
[agent]
worker = "claude"
[roles.reviewer]
agent = "claude"
worktree = false
"#;
        QmConfig::parse_str(raw).unwrap()
    }

    fn fast_policy() -> ReadinessPolicy {
        ReadinessPolicy {
            initial_backoff: Duration::from_millis(5),
            max_backoff: Duration::from_millis(10),
            timeout: Duration::from_millis(200),
        }
    }

    fn reconcile_req(dry_run: bool) -> ScheduleReconcileRequest {
        ScheduleReconcileRequest {
            dry_run,
            actor: "schedule-reconcile".to_string(),
            reviewer_role: DEFAULT_REVIEWER_ROLE.to_string(),
            agent_kind: None,
            model: None,
            notes_limit: 20,
        }
    }

    #[test]
    fn systemd_schedule_reconcile_units_match_oneshot_contract() {
        let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../..");
        let svc = fs::read_to_string(root.join("systemd/quartermaster-schedule-reconcile.service"))
            .unwrap();
        let timer = fs::read_to_string(root.join("systemd/quartermaster-schedule-reconcile.timer"))
            .unwrap();

        assert!(svc.contains("Type=oneshot"));
        assert!(svc.contains("ExecStart=%h/.local/bin/quartermaster schedules reconcile"));
        assert!(svc.contains("KillMode=process"));
        assert!(timer.contains("OnCalendar=*:0/5"));
        assert!(timer.contains("Persistent=true"));
        assert!(timer.contains("WantedBy=timers.target"));
    }

    #[test]
    fn render_catchup_and_schedules_surface_stuck_scheduled_tasks() {
        let stuck = StuckScheduledTask {
            task_id: "t-stk111".to_string(),
            schedule_name: "daily-sweep".to_string(),
            title: "Daily sweep".to_string(),
            status: qm_store::TaskStatus::InProgress,
            reason_code: "reviewer_idle_without_verdict".to_string(),
            summary: "reviewer round 1 pane is idle without a verdict".to_string(),
            detected_at: "2026-12-24T22:00:00Z".to_string(),
            event_id: "ev-1".to_string(),
        };
        let catchup = CatchupData {
            status_counts: BTreeMap::from([("in_progress".to_string(), 1)]),
            total_non_closed: 1,
            held_count: 0,
            needs_you_count: 0,
            needs_you: Vec::new(),
            awaiting_attestation: Vec::new(),
            other_open_decisions_count: 0,
            other_open_decisions: Vec::new(),
            active_review_loops: Vec::new(),
            active_dispatches: Vec::new(),
            stuck_scheduled_tasks: vec![stuck.clone()],
            thrashing_tasks: Vec::new(),
            pending_cleanups_count: 0,
            pending_cleanups: Vec::new(),
            overdue_handoffs: Vec::new(),
            recent_sibling_activity: Vec::new(),
            recently_closed: Vec::new(),
        };
        let catchup_txt = render_catchup(&catchup);
        assert!(catchup_txt.contains("Stuck scheduled tasks (1):"));
        assert!(catchup_txt.contains("t-stk111"));
        assert!(catchup_txt.contains("reviewer_idle_without_verdict"));
        assert!(catchup_txt.contains("daily-sweep"));

        let entries = vec![ScheduleEntry {
            name: "daily-sweep".to_string(),
            configured: true,
            file_path: Some("/tmp/daily-sweep.md".to_string()),
            title: Some("Daily sweep".to_string()),
            last_eval_at: Some("2026-12-24T21:00:00Z".to_string()),
            last_outcome: Some("skipped_active".to_string()),
            last_task_id: Some("t-stk111".to_string()),
            stuck_tasks: vec![stuck],
        }];
        let sched_txt = render_schedules(&entries);
        assert!(sched_txt.contains("Stuck scheduled tasks (1):"));
        assert!(sched_txt.contains("t-stk111"));
        assert!(sched_txt.contains("reviewer_idle_without_verdict"));

        let catchup_json = serde_json::to_value(&catchup).unwrap();
        assert_eq!(
            catchup_json["stuck_scheduled_tasks"][0]["reason_code"],
            "reviewer_idle_without_verdict"
        );
        let sched_json = serde_json::to_value(&entries).unwrap();
        assert_eq!(
            sched_json[0]["stuck_tasks"][0]["reason_code"],
            "reviewer_idle_without_verdict"
        );

        let skipped = ScheduleReconcileReport {
            locked: false,
            skipped_locked: true,
            dry_run: false,
            scanned: 0,
            reviews_started: 0,
            stuck_count: 0,
            alerts_recorded: 0,
            items: Vec::new(),
        };
        assert!(render_schedule_reconcile(&skipped).contains("advisory lock"));
    }

    #[tokio::test]
    async fn reconcile_end_to_end_covers_handoff_rewedge_dedup_open_blocked_and_locking() {
        let Some((host, user)) =
            scratch_socket_or_skip("reconcile_end_to_end_covers_handoff_rewedge")
        else {
            return;
        };
        let Some((writer, store)) = setup_test_db(&host, &user).await else {
            eprintln!("skipping: could not connect to test postgres at {host}");
            return;
        };
        let tmp = temp_dir("e2e");
        let state_dir = tmp.join("state");
        fs::create_dir_all(&state_dir).unwrap();
        let cfg = test_config();
        let herdr = FakeHerdr::default();

        // 1. Finished scheduled worker (idle) with current-round READY FOR VERIFICATION note -> starts review.
        let t_ready = writer
            .create_task(&CreateTaskInput {
                title: "Ready sweep".to_string(),
                description: "Sweep done.".to_string(),
                design: String::new(),
                acceptance_criteria: "Checks recorded.".to_string(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:ready-sweep".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:ready-sweep".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        let claim = writer
            .claim_for_dispatch(&ClaimTaskInput {
                task_id: t_ready.id.clone(),
                actor: "claude".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        let ready_dir = state_dir.join("roles").join(&t_ready.id);
        fs::create_dir_all(&ready_dir).unwrap();
        let work_t = UNIX_EPOCH + Duration::from_secs(1_766_570_000);
        writer
            .record_dispatch(&RecordDispatchInput {
                task_id: t_ready.id.clone(),
                actor: "claude".to_string(),
                agent_name: agent_name_for_task(&t_ready.id),
                agent_kind: "claude".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w1".to_string(),
                pane_id: "w1:p-ready".to_string(),
                tab_id: Some("w1:t1".to_string()),
                worktree_path: ready_dir.display().to_string(),
                branch: String::new(),
                claim_fencing: claim.fencing,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: Some(work_t),
            })
            .await
            .unwrap();
        writer
            .add_note(
                &t_ready.id,
                "claude",
                "READY FOR VERIFICATION: sweep checks recorded",
            )
            .await
            .unwrap();
        herdr.set_agent(&agent_name_for_task(&t_ready.id), "idle", "w1:p-ready");

        // 2. Actively working worker -> left alone.
        let t_working = writer
            .create_task(&CreateTaskInput {
                title: "Working sweep".to_string(),
                description: "Still running.".to_string(),
                design: String::new(),
                acceptance_criteria: String::new(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:working-sweep".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:working-sweep".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        writer
            .claim_for_dispatch(&ClaimTaskInput {
                task_id: t_working.id.clone(),
                actor: "claude".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        herdr.set_agent(&agent_name_for_task(&t_working.id), "working", "w1:p-work");

        // 3. Idle worker with stale readiness note (older than latest dispatch) -> left alone, NO premature review.
        let t_stale = writer
            .create_task(&CreateTaskInput {
                title: "Stale note sweep".to_string(),
                description: "Old readiness note.".to_string(),
                design: String::new(),
                acceptance_criteria: String::new(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:stale-sweep".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:stale-sweep".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        let stale_claim = writer
            .claim_for_dispatch(&ClaimTaskInput {
                task_id: t_stale.id.clone(),
                actor: "claude".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        writer
            .add_note(
                &t_stale.id,
                "claude",
                "READY FOR VERIFICATION: from prior round",
            )
            .await
            .unwrap();
        let stale_dir = state_dir.join("roles").join(&t_stale.id);
        fs::create_dir_all(&stale_dir).unwrap();
        let later_dispatch = SystemTime::now() + Duration::from_secs(60);
        writer
            .record_dispatch(&RecordDispatchInput {
                task_id: t_stale.id.clone(),
                actor: "claude".to_string(),
                agent_name: agent_name_for_task(&t_stale.id),
                agent_kind: "claude".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w1".to_string(),
                pane_id: "w1:p-stale".to_string(),
                tab_id: Some("w1:t1".to_string()),
                worktree_path: stale_dir.display().to_string(),
                branch: String::new(),
                claim_fencing: stale_claim.fencing,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: Some(later_dispatch),
            })
            .await
            .unwrap();
        herdr.set_agent(&agent_name_for_task(&t_stale.id), "idle", "w1:p-stale");

        // 4. Reviewer re-wedge: pending review loop with idle reviewer pane -> stuck alert.
        let t_rewedge = writer
            .create_task(&CreateTaskInput {
                title: "Wedged reviewer".to_string(),
                description: "Reviewer stalled.".to_string(),
                design: String::new(),
                acceptance_criteria: "Done.".to_string(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:wedged-rev".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:wedged-rev".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        let rw_claim = writer
            .claim_for_dispatch(&ClaimTaskInput {
                task_id: t_rewedge.id.clone(),
                actor: "claude".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        let rw_round = writer
            .request_review_round(&RequestReviewInput {
                task_id: t_rewedge.id.clone(),
                head_sha: "a".repeat(40),
                pr_url: String::new(),
                reviewer_role: "reviewer".to_string(),
                reviewer_actor: "reviewer:claude:r1".to_string(),
                requested_by: "schedule-reconcile".to_string(),
                max_rounds: None,
                reset: false,
                session_token: None,
                now: None,
            })
            .await
            .unwrap();
        let rw_rev_name = reviewer_agent_name_for_task(&t_rewedge.id, rw_round.round.round);
        writer
            .record_dispatch(&RecordDispatchInput {
                task_id: t_rewedge.id.clone(),
                actor: "reviewer:claude:r1".to_string(),
                agent_name: rw_rev_name.clone(),
                agent_kind: "claude".to_string(),
                model: None,
                mode: DispatchMode::Verify,
                workspace_id: "w1".to_string(),
                pane_id: "w1:p-rev-idle".to_string(),
                tab_id: Some("w1:t1".to_string()),
                worktree_path: state_dir.display().to_string(),
                branch: String::new(),
                claim_fencing: rw_claim.fencing,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            })
            .await
            .unwrap();
        herdr.set_agent(&rw_rev_name, "idle", "w1:p-rev-idle");

        // 5. Open task (failed dispatch) and blocked task -> surfaced as stuck.
        let t_open = writer
            .create_task(&CreateTaskInput {
                title: "Open failed dispatch".to_string(),
                description: "Left open.".to_string(),
                design: String::new(),
                acceptance_criteria: String::new(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:open-sched".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:open-sched".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        let t_blocked = writer
            .create_task(&CreateTaskInput {
                title: "Blocked sweep".to_string(),
                description: "Blocked.".to_string(),
                design: String::new(),
                acceptance_criteria: String::new(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:blocked-sched".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:blocked-sched".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        writer
            .set_status(&t_blocked.id, "blocked", "operator")
            .await
            .unwrap();

        // 6. changes_requested loop with idle worker & no new readiness note -> stuck alert.
        let t_chg = writer
            .create_task(&CreateTaskInput {
                title: "Changes requested stalled".to_string(),
                description: "Needs fix.".to_string(),
                design: String::new(),
                acceptance_criteria: "Fix it.".to_string(),
                issue_type: None,
                task_kind: None,
                priority: Some(3),
                repo: None,
                parent: None,
                claimed_by: None,
                labels: vec!["schedule:chg-sched".to_string()],
                blocked_by: Vec::new(),
                actor: "schedule:chg-sched".to_string(),
                explicit_id: None,
            })
            .await
            .unwrap();
        let chg_claim = writer
            .claim_for_dispatch(&ClaimTaskInput {
                task_id: t_chg.id.clone(),
                actor: "claude".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        writer
            .record_dispatch(&RecordDispatchInput {
                task_id: t_chg.id.clone(),
                actor: "claude".to_string(),
                agent_name: agent_name_for_task(&t_chg.id),
                agent_kind: "claude".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w1".to_string(),
                pane_id: "w1:p-chg".to_string(),
                tab_id: Some("w1:t1".to_string()),
                worktree_path: state_dir.display().to_string(),
                branch: String::new(),
                claim_fencing: chg_claim.fencing,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: Some(work_t),
            })
            .await
            .unwrap();
        writer
            .add_note(
                &t_chg.id,
                "claude",
                "READY FOR VERIFICATION: round 1 attempt",
            )
            .await
            .unwrap();
        writer
            .request_review_round(&RequestReviewInput {
                task_id: t_chg.id.clone(),
                head_sha: "b".repeat(40),
                pr_url: String::new(),
                reviewer_role: "reviewer".to_string(),
                reviewer_actor: "reviewer:claude:r1".to_string(),
                requested_by: "schedule-reconcile".to_string(),
                max_rounds: None,
                reset: false,
                session_token: None,
                now: None,
            })
            .await
            .unwrap();
        writer
            .submit_review_verdict(&ReviewVerdictInput {
                task_id: t_chg.id.clone(),
                actor: "reviewer:claude:r1".to_string(),
                head_sha: Some("b".repeat(40)),
                summary: "Needs follow-up".to_string(),
                later_items: Vec::new(),
                reason: "Fix it first".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![CriterionEvaluation {
                        criterion: "Fix it.".to_string(),
                        status: CriterionStatus::Failed,
                        evidence: "Still broken".to_string(),
                        source: "test".to_string(),
                        blocked_by: String::new(),
                    }],
                    weak: None,
                },
                weak_override: None,
                session_token: None,
                now: Some(SystemTime::now() + Duration::from_secs(30)),
            })
            .await
            .unwrap();
        herdr.set_agent(&agent_name_for_task(&t_chg.id), "done", "w1:p-chg");

        // Pre-check: overlapping advisory lock prevents double execution.
        let held_lock = writer
            .try_acquire_reconcile_lock()
            .await
            .unwrap()
            .expect("should acquire lock");
        let skipped_report = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert!(skipped_report.skipped_locked);
        assert!(!skipped_report.locked);
        assert_eq!(skipped_report.reviews_started, 0);
        held_lock.release().await;

        // First real reconcile tick.
        let r1 = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert!(r1.locked);
        assert!(!r1.skipped_locked);
        assert_eq!(r1.reviews_started, 1);
        assert_eq!(r1.alerts_recorded, 4);

        let by_id = |report: &ScheduleReconcileReport, id: &str| {
            report
                .items
                .iter()
                .find(|i| i.task_id == id)
                .unwrap()
                .clone()
        };
        assert_eq!(
            by_id(&r1, &t_ready.id).action,
            ScheduleReconcileAction::ReviewStarted
        );
        assert_eq!(
            by_id(&r1, &t_working.id).action,
            ScheduleReconcileAction::AlreadyWorking
        );
        assert_eq!(
            by_id(&r1, &t_stale.id).action,
            ScheduleReconcileAction::WaitingForReadiness
        );
        assert_eq!(
            by_id(&r1, &t_rewedge.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(
            by_id(&r1, &t_rewedge.id).reason_code,
            "reviewer_idle_without_verdict"
        );
        assert_eq!(
            by_id(&r1, &t_open.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(by_id(&r1, &t_open.id).reason_code, "task_open");
        assert_eq!(
            by_id(&r1, &t_blocked.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(by_id(&r1, &t_blocked.id).reason_code, "task_blocked");
        assert_eq!(
            by_id(&r1, &t_chg.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(
            by_id(&r1, &t_chg.id).reason_code,
            "changes_requested_stalled"
        );

        // No task was closed by the reconciler (no self-review).
        assert_eq!(
            store.task_detail(&t_ready.id, 5).await.unwrap().status,
            "in_progress"
        );

        // Second tick: stuck alerts are deduplicated and the newly launched
        // reviewer for t_ready is actively working (not double-started).
        let r2 = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert_eq!(r2.reviews_started, 0);
        assert_eq!(r2.alerts_recorded, 0);
        assert_eq!(
            by_id(&r2, &t_ready.id).action,
            ScheduleReconcileAction::AlreadyWorking
        );
        assert_eq!(
            by_id(&r2, &t_rewedge.id).action,
            ScheduleReconcileAction::StuckAlreadyAlerted
        );
        assert_eq!(
            by_id(&r2, &t_open.id).action,
            ScheduleReconcileAction::StuckAlreadyAlerted
        );

        // Verify zero STUCK ACTIVE notes in qm.task_notes (decoupled from engineering notes),
        // 1 schedule.stuck event on t_rewedge, active schedule alert projection,
        // and no schedule.evaluated events.
        let rw_notes = store.list_notes(&t_rewedge.id).await.unwrap();
        let stuck_notes: Vec<_> = rw_notes
            .iter()
            .filter(|n| n.body.starts_with(STUCK_ACTIVE_NOTE_PREFIX))
            .collect();
        assert_eq!(stuck_notes.len(), 0);
        let rw_detail = store.task_detail(&t_rewedge.id, 10).await.unwrap();
        let rw_alert = rw_detail
            .active_schedule_alert
            .expect("t_rewedge must have an active schedule alert projection");
        assert!(!rw_alert.summary.contains("PR:"));
        assert!(!rw_alert.summary.contains("RUN:"));
        assert!(!rw_alert.summary.contains("RAN:"));

        let rw_events = store
            .list_events(0, Some("task"), Some(&t_rewedge.id), 50)
            .await
            .unwrap();
        assert_eq!(
            rw_events
                .iter()
                .filter(|e| e.kind == EVENT_SCHEDULE_STUCK)
                .count(),
            1
        );
        assert_eq!(
            store
                .list_events(0, Some("schedule"), None, 50)
                .await
                .unwrap()
                .iter()
                .filter(|e| e.kind == EVENT_SCHEDULE_EVALUATED)
                .count(),
            0
        );

        // Verify catchup and schedules surface the stuck tasks.
        let catchup = store.catchup().await.unwrap();
        let catchup_ids: Vec<_> = catchup
            .stuck_scheduled_tasks
            .iter()
            .map(|s| s.task_id.as_str())
            .collect();
        assert!(catchup_ids.contains(&t_rewedge.id.as_str()));
        assert!(catchup_ids.contains(&t_open.id.as_str()));
        assert!(catchup_ids.contains(&t_blocked.id.as_str()));
        assert!(catchup_ids.contains(&t_chg.id.as_str()));
        assert!(!catchup_ids.contains(&t_ready.id.as_str()));
        assert!(!catchup_ids.contains(&t_working.id.as_str()));

        let schedules = store.list_schedules(&tmp.join("schedules")).await.unwrap();
        assert!(schedules.iter().any(|e| {
            e.name == "wedged-rev"
                && e.stuck_tasks.iter().any(|s| {
                    s.task_id == t_rewedge.id && s.reason_code == "reviewer_idle_without_verdict"
                })
        }));

        // Reviewer resumes working -> stuck alert is cleared.
        herdr.set_agent(&rw_rev_name, "working", "w1:p-rev-idle");
        let r3 = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert_eq!(
            by_id(&r3, &t_rewedge.id).action,
            ScheduleReconcileAction::AlreadyWorking
        );
        let rw_events_after = store
            .list_events(0, Some("task"), Some(&t_rewedge.id), 50)
            .await
            .unwrap();
        assert_eq!(
            rw_events_after
                .iter()
                .filter(|e| e.kind == EVENT_SCHEDULE_STUCK_CLEARED)
                .count(),
            1
        );

        // Reviewer exits without verdict -> stuck alert transitions cleanly.
        herdr.remove_agent(&rw_rev_name);
        let r4 = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert_eq!(
            by_id(&r4, &t_rewedge.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(
            by_id(&r4, &t_rewedge.id).reason_code,
            "reviewer_exited_without_verdict"
        );

        // Unclassified "unknown" Herdr status must NEVER be treated as Working
        // or clear stuck alerts (for either reviewer or worker panes).
        herdr.set_agent(&rw_rev_name, "unknown", "w1:p-rev-idle");
        herdr.set_agent(&agent_name_for_task(&t_working.id), "unknown", "w1:p-work");
        let r5 = execute_schedule_reconcile_with_policy(
            &writer,
            &cfg,
            &state_dir,
            &herdr,
            &reconcile_req(false),
            fast_policy(),
        )
        .await
        .unwrap();
        assert_eq!(
            by_id(&r5, &t_rewedge.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(
            by_id(&r5, &t_rewedge.id).reason_code,
            "reviewer_status_unknown"
        );
        assert_eq!(
            by_id(&r5, &t_working.id).action,
            ScheduleReconcileAction::StuckAlerted
        );
        assert_eq!(
            by_id(&r5, &t_working.id).reason_code,
            "worker_status_unknown"
        );

        let _ = fs::remove_dir_all(&tmp);
    }
}
