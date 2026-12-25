//! CLI adapter wiring [`ReconcileEngine`] (`qm-orchestrator`) to `qm-cli`'s
//! scheduled-task reconciliation, closed-task cleanup, deadline settlement, and
//! Herdr pane metadata sync.

use std::fmt::Write as _;
use std::path::PathBuf;

use qm_herdr::{AgentInfo, BoxFuture, HerdrBackend, ReadinessPolicy};
use qm_orchestrator::{
    ReconcileActionHandler, ReconcileActionKind, ReconcileActionResult, ReconcileActionStatus,
    ReconcileConfig, ReconcileEngine, ReconcilePassReport, ReconcileTrigger, WatchConfig,
};
use qm_store::{
    ActiveDispatch, ActiveScheduledTaskRecord, CleanupOverallOutcome, CleanupTrigger,
    ClosedDispatchedTask, QmConfig, TaskThrashAlert, WriteStore,
};

use crate::cleanup::{execute_cleanup_task, CleanupStore};
use crate::dispatch::CliError;
use crate::schedules::{
    reconcile_single_scheduled_task, ScheduleReconcileAction, ScheduleReconcileRequest,
};

/// Production [`ReconcileActionHandler`] delegating scheduled-task handoff/stuck
/// alerting and closed-task cleanup to `qm-cli`'s existing rail-enforced executors.
pub struct CliReconcileHandler<'a> {
    writer: &'a WriteStore,
    cfg: &'a QmConfig,
    state_dir: PathBuf,
    herdr: &'a dyn HerdrBackend,
    readiness: ReadinessPolicy,
}

impl<'a> CliReconcileHandler<'a> {
    pub fn new(
        writer: &'a WriteStore,
        cfg: &'a QmConfig,
        state_dir: PathBuf,
        herdr: &'a dyn HerdrBackend,
    ) -> Self {
        Self {
            writer,
            cfg,
            state_dir,
            herdr,
            readiness: ReadinessPolicy::from_env(),
        }
    }

    #[allow(dead_code)]
    pub fn with_readiness(mut self, readiness: ReadinessPolicy) -> Self {
        self.readiness = readiness;
        self
    }
}

impl<'a> ReconcileActionHandler for CliReconcileHandler<'a> {
    fn reconcile_scheduled_task<'b>(
        &'b self,
        task: &'b ActiveScheduledTaskRecord,
        thrashing: Option<&'b TaskThrashAlert>,
        _live_agents: &'b [AgentInfo],
        cfg: &'b ReconcileConfig,
    ) -> BoxFuture<'b, Result<ReconcileActionResult, String>> {
        Box::pin(async move {
            let req = ScheduleReconcileRequest {
                dry_run: cfg.dry_run,
                actor: cfg.actor.clone(),
                reviewer_role: cfg.reviewer_role.clone(),
                agent_kind: cfg.agent_kind.clone(),
                model: cfg.model.clone(),
                notes_limit: cfg.notes_limit,
            };
            let item = reconcile_single_scheduled_task(
                self.writer,
                self.cfg,
                &self.state_dir,
                self.herdr,
                &req,
                self.readiness,
                task,
                thrashing,
            )
            .await
            .map_err(|e| e.to_string())?;

            let status = match item.action {
                ScheduleReconcileAction::ReviewStarted | ScheduleReconcileAction::StuckAlerted => {
                    ReconcileActionStatus::Executed
                }
                ScheduleReconcileAction::WouldStartReview
                | ScheduleReconcileAction::WouldAlertStuck => ReconcileActionStatus::WouldExecute,
                ScheduleReconcileAction::AlreadyWorking
                | ScheduleReconcileAction::WaitingForReadiness
                | ScheduleReconcileAction::StuckAlreadyAlerted => ReconcileActionStatus::Noop,
                ScheduleReconcileAction::SkippedNeedsMe => ReconcileActionStatus::Skipped,
            };
            Ok(ReconcileActionResult {
                kind: ReconcileActionKind::ScheduleTask,
                target_id: item.task_id,
                status,
                summary: format!("[{}] {}", item.reason_code, item.summary),
            })
        })
    }

    fn cleanup_closed_task<'b>(
        &'b self,
        task: &'b ClosedDispatchedTask,
        active_dispatches: &'b [ActiveDispatch],
        cfg: &'b ReconcileConfig,
    ) -> BoxFuture<'b, Result<ReconcileActionResult, String>> {
        Box::pin(async move {
            let report = execute_cleanup_task(
                CleanupStore::Write(self.writer),
                self.cfg,
                self.herdr,
                &task.task_id,
                &cfg.actor,
                CleanupTrigger::Sweep,
                cfg.dry_run,
                Some(cfg.idle_grace),
                Some(active_dispatches),
                Some(task),
            )
            .await
            .map_err(|e| e.to_string())?;

            let status = match report.outcome {
                CleanupOverallOutcome::Cleaned | CleanupOverallOutcome::Preserved => {
                    if report.noop {
                        ReconcileActionStatus::Noop
                    } else {
                        ReconcileActionStatus::Executed
                    }
                }
                CleanupOverallOutcome::DryRun => ReconcileActionStatus::WouldExecute,
                CleanupOverallOutcome::AlreadyClean | CleanupOverallOutcome::NoDispatch => {
                    ReconcileActionStatus::Noop
                }
                CleanupOverallOutcome::SkippedLiveWorker => ReconcileActionStatus::Skipped,
                CleanupOverallOutcome::Partial | CleanupOverallOutcome::Failed => {
                    if report.has_failure() {
                        ReconcileActionStatus::Failed
                    } else {
                        ReconcileActionStatus::Skipped
                    }
                }
            };
            Ok(ReconcileActionResult {
                kind: ReconcileActionKind::CleanupTask,
                target_id: report.task_id,
                status,
                summary: format!("outcome={}", report.outcome.as_str()),
            })
        })
    }
}

/// Runs one unified level-triggered reconciliation pass (`quartermaster reconcile --once`).
pub async fn execute_reconcile_once(
    writer: &WriteStore,
    qm_cfg: &QmConfig,
    state_dir: PathBuf,
    herdr: &dyn HerdrBackend,
    cfg: &ReconcileConfig,
) -> Result<ReconcilePassReport, CliError> {
    let mut engine = ReconcileEngine::new();
    let handler = CliReconcileHandler::new(writer, qm_cfg, state_dir, herdr);
    engine
        .run_once(writer, herdr, &handler, cfg, ReconcileTrigger::Once)
        .await
        .map_err(map_orchestrator_err)
}

/// Runs the persistent `LISTEN qm_events` + min-heap deadline loop (`quartermaster reconcile --watch`).
#[allow(clippy::too_many_arguments)]
pub async fn execute_reconcile_watch<F>(
    writer: &WriteStore,
    qm_cfg: &QmConfig,
    state_dir: PathBuf,
    herdr: &dyn HerdrBackend,
    cfg: &ReconcileConfig,
    watch_cfg: &WatchConfig,
    on_pass: F,
) -> Result<Vec<ReconcilePassReport>, CliError>
where
    F: FnMut(&ReconcilePassReport),
{
    let mut engine = ReconcileEngine::new();
    let handler = CliReconcileHandler::new(writer, qm_cfg, state_dir, herdr);
    engine
        .run_watch(writer, herdr, &handler, cfg, watch_cfg, on_pass)
        .await
        .map_err(map_orchestrator_err)
}

fn map_orchestrator_err(err: qm_orchestrator::OrchestratorError) -> CliError {
    match err {
        qm_orchestrator::OrchestratorError::Store(e) => CliError::Store(e),
        qm_orchestrator::OrchestratorError::Herdr(e) => CliError::Herdr(e),
    }
}

/// Renders a concise human-readable summary of one [`ReconcilePassReport`].
pub fn render_reconcile_pass_report(report: &ReconcilePassReport) -> String {
    let mut out = String::new();
    if report.skipped_locked {
        let _ = writeln!(
            out,
            "Reconcile skipped: another reconcile pass holds the advisory lock."
        );
        return out;
    }

    let mode = if report.dry_run { " (dry-run)" } else { "" };
    let trigger = match &report.trigger {
        ReconcileTrigger::Once => "once".to_string(),
        ReconcileTrigger::WatchInitial => "watch:initial".to_string(),
        ReconcileTrigger::EventNotification {
            seq,
            kind,
            entity_id,
        } => format!("event:{seq}:{kind}:{entity_id}"),
        ReconcileTrigger::Deadline { kind, entity_id } => format!("deadline:{kind:?}:{entity_id}"),
        ReconcileTrigger::PollTimer => "poll".to_string(),
    };

    let _ = writeln!(
        out,
        "Reconcile pass{mode} [trigger={trigger}, concurrency={}, herdr={}]: {} planned — {} executed, {} noop, {} skipped, {} timed_out, {} failed",
        report.concurrency,
        if report.herdr_available { "ok" } else { "unavailable" },
        report.planned_actions,
        report.executed,
        report.noops,
        report.skipped,
        report.timed_out,
        report.failed,
    );
    if let Some(ref err) = report.herdr_error {
        let _ = writeln!(out, "  herdr warning: {err}");
    }
    if report.settled_messages > 0
        || report.expired_leases > 0
        || report.panes_synced > 0
        || report.thrashing_detected > 0
    {
        let _ = writeln!(
            out,
            "  details: settled_messages={} expired_leases={} panes_synced={} thrashing_alerts={}",
            report.settled_messages,
            report.expired_leases,
            report.panes_synced,
            report.thrashing_detected,
        );
    }

    for action in &report.actions {
        if action.status == ReconcileActionStatus::Noop {
            continue;
        }
        let _ = writeln!(
            out,
            "  {:<18} {:<16} {:<14} {}",
            format!("{:?}", action.kind),
            action.target_id,
            format!("{:?}", action.status),
            action.summary
        );
    }
    out
}
