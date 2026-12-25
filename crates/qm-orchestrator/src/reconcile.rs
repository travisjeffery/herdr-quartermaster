//! Unified level-triggered `ReconcileEngine` with bounded concurrency,
//! per-action timeouts, min-heap deadline scheduling, and optional PostgreSQL
//! `LISTEN qm_events` `--watch` mode.
//!
//! Architecture:
//! 1. **Observe once per pass** (`observe_snapshot`): fetches a single Herdr
//!    agent snapshot + store snapshot (active scheduled tasks, closed dispatched
//!    tasks, active dispatches, matched live panes, thrashing alerts).
//! 2. **Pure diff** (`compute_reconcile_plan`): computes desired vs observed
//!    `Vec<ReconcileAction>` without I/O, skipping terminally clean tasks,
//!    unchanged pane metadata, and idle-grace tasks whose grace window has not
//!    yet elapsed.
//! 3. **Bounded concurrent execution**: runs independent per-task and per-pane
//!    actions via `futures_util::stream::iter(...).buffer_unordered(concurrency)`
//!    with per-action `tokio::time::timeout`, guarded by a single Postgres
//!    advisory lock (`reconcile_engine`).
//! 4. **Zero-polling `--watch` mode**: subscribes to `LISTEN qm_events` (backed
//!    by `qm.trg_qm_events_notify`) and maintains a `BinaryHeap<Reverse<ScheduledDeadline>>`
//!    of upcoming deadlines (`hold_until`, `claim_expires_at`, message deadlines,
//!    lease expiries, `closed_at + idle_grace`) so passes wake on real events or
//!    exact deadlines instead of polling hourly.

use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap};
use std::time::{Duration, SystemTime};

use futures_util::stream::{self, StreamExt};
use qm_core::{
    build_pane_metadata, format_system_time_rfc3339, parse_rfc3339_utc,
    parse_task_id_from_agent_name, ActiveDispatch, CleanupOverallOutcome, ClosedDispatchedTask,
    DispatchMode, PaneMetadata, PaneMetadataInput, TaskDetail, TaskHold, TaskThrashAlert,
    DEFAULT_PRIME_NOTES_LIMIT, DEFAULT_REVIEWER_ROLE,
};
use qm_herdr::{AgentInfo, BoxFuture, HerdrBackend};
use qm_store::{
    ActiveScheduledTaskRecord, DeadlineKind, EventListener, QmEventNotification, ScheduledDeadline,
    WriteStore,
};
use serde::{Deserialize, Serialize};
use tokio::time::timeout;

use crate::dispatch::OrchestratorError;

/// Default maximum number of reconcile actions executed concurrently per pass.
pub const DEFAULT_RECONCILE_CONCURRENCY: usize = 4;

/// Maximum allowed reconcile concurrency bound.
pub const MAX_RECONCILE_CONCURRENCY: usize = 16;

/// Default per-action timeout so a single slow Herdr/git operation cannot
/// stall or abort an entire reconciliation pass.
pub const DEFAULT_RECONCILE_ACTION_TIMEOUT: Duration = Duration::from_secs(45);

/// Default fallback poll interval in `--watch` mode when no closer deadline or
/// `LISTEN qm_events` notification arrives.
pub const DEFAULT_WATCH_POLL_INTERVAL: Duration = Duration::from_secs(300);

/// Default debounce window for coalescing bursts of `LISTEN qm_events`
/// notifications into a single reconciliation pass.
pub const DEFAULT_WATCH_DEBOUNCE: Duration = Duration::from_millis(150);

/// Configuration for one [`ReconcileEngine`] pass.
#[derive(Debug, Clone)]
pub struct ReconcileConfig {
    pub dry_run: bool,
    pub actor: String,
    pub concurrency: usize,
    pub action_timeout: Duration,
    pub idle_grace: Duration,
    pub reviewer_role: String,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub notes_limit: i64,
}

impl Default for ReconcileConfig {
    fn default() -> Self {
        Self {
            dry_run: false,
            actor: "reconcile".to_string(),
            concurrency: DEFAULT_RECONCILE_CONCURRENCY,
            action_timeout: DEFAULT_RECONCILE_ACTION_TIMEOUT,
            idle_grace: Duration::from_secs(qm_core::DEFAULT_CLEANUP_IDLE_GRACE_SECS),
            reviewer_role: DEFAULT_REVIEWER_ROLE.to_string(),
            agent_kind: None,
            model: None,
            notes_limit: DEFAULT_PRIME_NOTES_LIMIT,
        }
    }
}

impl ReconcileConfig {
    pub fn effective_concurrency(&self) -> usize {
        self.concurrency.clamp(1, MAX_RECONCILE_CONCURRENCY)
    }
}

/// Configuration for `quartermaster reconcile --watch`.
#[derive(Debug, Clone)]
pub struct WatchConfig {
    pub poll_interval: Duration,
    pub debounce: Duration,
    /// Optional cap on total passes (primarily for scripting and deterministic tests).
    pub max_passes: Option<usize>,
}

impl Default for WatchConfig {
    fn default() -> Self {
        Self {
            poll_interval: DEFAULT_WATCH_POLL_INTERVAL,
            debounce: DEFAULT_WATCH_DEBOUNCE,
            max_passes: None,
        }
    }
}

/// Resolved live Herdr pane target paired with its desired [`PaneMetadata`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PaneSyncTarget {
    pub pane_id: String,
    pub task_id: String,
    pub metadata: PaneMetadata,
}

/// Point-in-time observation gathered once per reconciliation pass.
#[derive(Debug, Clone)]
pub struct ReconcileSnapshot {
    pub observed_at: SystemTime,
    pub herdr_available: bool,
    pub herdr_error: Option<String>,
    pub live_agents: Vec<AgentInfo>,
    pub scheduled_tasks: Vec<ActiveScheduledTaskRecord>,
    pub closed_dispatched_tasks: Vec<ClosedDispatchedTask>,
    pub active_dispatches: Vec<ActiveDispatch>,
    pub thrashing_tasks: Vec<TaskThrashAlert>,
    pub pane_targets: Vec<PaneSyncTarget>,
}

/// Pure desired-vs-observed action emitted by [`compute_reconcile_plan`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ReconcileAction {
    SettleExpiredDeadlines,
    ReconcileScheduledTask {
        task: ActiveScheduledTaskRecord,
        thrashing: Option<TaskThrashAlert>,
    },
    CleanupClosedTask {
        task: ClosedDispatchedTask,
    },
    SyncPaneMetadata {
        pane_id: String,
        task_id: String,
        metadata: PaneMetadata,
    },
}

/// Category of an executed (or previewed) reconcile action.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReconcileActionKind {
    SettleDeadlines,
    ScheduleTask,
    CleanupTask,
    SyncPaneMetadata,
}

/// Outcome status of a single reconcile action.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReconcileActionStatus {
    Executed,
    Noop,
    WouldExecute,
    Skipped,
    TimedOut,
    Failed,
}

/// Per-action entry recorded in [`ReconcilePassReport`].
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReconcileActionResult {
    pub kind: ReconcileActionKind,
    pub target_id: String,
    pub status: ReconcileActionStatus,
    pub summary: String,
}

/// What triggered a reconciliation pass in `--once` or `--watch` mode.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReconcileTrigger {
    Once,
    WatchInitial,
    EventNotification {
        seq: i64,
        kind: String,
        entity_id: String,
    },
    Deadline {
        kind: DeadlineKind,
        entity_id: String,
    },
    PollTimer,
}

/// Structured report emitted for one level-triggered reconciliation pass.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReconcilePassReport {
    pub trigger: ReconcileTrigger,
    pub observed_at: String,
    pub dry_run: bool,
    pub locked: bool,
    pub skipped_locked: bool,
    pub herdr_available: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub herdr_error: Option<String>,
    pub concurrency: usize,
    pub planned_actions: usize,
    pub executed: usize,
    pub noops: usize,
    pub skipped: usize,
    pub timed_out: usize,
    pub failed: usize,
    pub settled_messages: usize,
    pub expired_leases: usize,
    pub panes_synced: usize,
    pub thrashing_detected: usize,
    pub actions: Vec<ReconcileActionResult>,
}

/// Pluggable execution seam for task-level reconciliation actions (review start
/// + stuck alerts for scheduled tasks, and closed-task worktree/Herdr cleanup).
///
/// Keeping these behind a trait allows `qm-cli` to reuse its battle-tested
/// `execute_review_start_with_policy` and `execute_cleanup_task` paths while
/// letting `qm-orchestrator` unit tests exercise concurrency, timeouts, and
/// pure diff planning deterministically without a live Herdr or git repo.
pub trait ReconcileActionHandler: Send + Sync {
    fn reconcile_scheduled_task<'a>(
        &'a self,
        task: &'a ActiveScheduledTaskRecord,
        thrashing: Option<&'a TaskThrashAlert>,
        live_agents: &'a [AgentInfo],
        cfg: &'a ReconcileConfig,
    ) -> BoxFuture<'a, Result<ReconcileActionResult, String>>;

    fn cleanup_closed_task<'a>(
        &'a self,
        task: &'a ClosedDispatchedTask,
        active_dispatches: &'a [ActiveDispatch],
        cfg: &'a ReconcileConfig,
    ) -> BoxFuture<'a, Result<ReconcileActionResult, String>>;
}

/// Pure desired-vs-observed planner.
///
/// - Always plans `SettleExpiredDeadlines` (DB-only, safe even when Herdr is down).
/// - Plans `ReconcileScheduledTask` for every active scheduled task, attaching
///   any active `TaskThrashAlert`.
/// - Plans `CleanupClosedTask` only for closed dispatched tasks that are not
///   already terminally clean and not still waiting inside `idle_grace`.
/// - Plans `SyncPaneMetadata` only when a live matched pane's desired metadata
///   differs from `last_synced_panes`.
pub fn compute_reconcile_plan(
    snapshot: &ReconcileSnapshot,
    last_synced_panes: &HashMap<String, PaneMetadata>,
    idle_grace: Duration,
) -> Vec<ReconcileAction> {
    let mut actions = Vec::new();

    // 1. Overdue messages & expired leases are always reconciled (DB-only).
    actions.push(ReconcileAction::SettleExpiredDeadlines);

    // 2. Scheduled task hand-off / stuck & thrash alerting.
    if snapshot.herdr_available {
        let thrash_by_task: HashMap<&str, &TaskThrashAlert> = snapshot
            .thrashing_tasks
            .iter()
            .map(|a| (a.task_id.as_str(), a))
            .collect();
        for task in &snapshot.scheduled_tasks {
            actions.push(ReconcileAction::ReconcileScheduledTask {
                task: task.clone(),
                thrashing: thrash_by_task.get(task.id.as_str()).copied().cloned(),
            });
        }
    }

    // 3. Closed dispatched task cleanup (skip terminally clean & within-grace skipped_live_worker).
    if snapshot.herdr_available {
        for ct in &snapshot.closed_dispatched_tasks {
            let latest_disp_id = ct.dispatches.first().map(|d| d.event_id.as_str());
            if let Some(ref prev) = ct.latest_cleanup {
                if prev.dispatch_event_id.as_deref() == latest_disp_id {
                    if prev.outcome.is_clean_terminal() {
                        continue;
                    }
                    if prev.outcome == CleanupOverallOutcome::SkippedLiveWorker {
                        if let Some(closed_at) = ct
                            .closed_at
                            .as_deref()
                            .and_then(|s| parse_rfc3339_utc(s).ok())
                        {
                            let eligible_at = closed_at + idle_grace;
                            if snapshot.observed_at < eligible_at
                                && has_live_agent_for_dispatches(
                                    &ct.dispatches,
                                    &snapshot.live_agents,
                                )
                            {
                                continue;
                            }
                        }
                    }
                }
            }
            actions.push(ReconcileAction::CleanupClosedTask { task: ct.clone() });
        }
    }

    // 4. Level-triggered pane metadata sync: only diff entries that changed since last sync.
    if snapshot.herdr_available {
        for target in &snapshot.pane_targets {
            if last_synced_panes.get(&target.pane_id) == Some(&target.metadata) {
                continue;
            }
            actions.push(ReconcileAction::SyncPaneMetadata {
                pane_id: target.pane_id.clone(),
                task_id: target.task_id.clone(),
                metadata: target.metadata.clone(),
            });
        }
    }

    actions
}

fn has_live_agent_for_dispatches(
    dispatches: &[qm_core::DispatchRecord],
    live_agents: &[AgentInfo],
) -> bool {
    dispatches.iter().any(|d| {
        live_agents.iter().any(|a| {
            (!d.pane_id.is_empty() && a.pane_id == d.pane_id)
                || (!d.agent_name.is_empty() && a.name.as_deref() == Some(d.agent_name.as_str()))
        })
    })
}

/// Min-heap next-wakeup calculator for `--watch` mode.
///
/// Uses a `BinaryHeap<Reverse<ScheduledDeadline>>` to select the earliest
/// upcoming deadline across holds, claims, messages, leases, and pending
/// cleanup `idle_grace`, bounding the wait to `fallback_interval`.
pub fn compute_next_wakeup(
    deadlines: &[ScheduledDeadline],
    now: SystemTime,
    fallback_interval: Duration,
) -> (Duration, Option<ScheduledDeadline>) {
    let mut heap: BinaryHeap<Reverse<ScheduledDeadline>> =
        deadlines.iter().cloned().map(Reverse).collect();

    let Some(Reverse(earliest)) = heap.pop() else {
        return (fallback_interval, None);
    };

    let wait = match earliest.due_at.duration_since(now) {
        Ok(remaining) => remaining.min(fallback_interval),
        Err(_) => Duration::from_millis(50).min(fallback_interval),
    };
    (wait, Some(earliest))
}

/// Stateful level-triggered reconciliation engine.
///
/// Retains the last-synced [`PaneMetadata`] per pane across `--watch` passes so
/// unchanged live panes are never redundantly updated.
#[derive(Debug, Default)]
pub struct ReconcileEngine {
    last_synced_panes: HashMap<String, PaneMetadata>,
}

impl ReconcileEngine {
    pub fn new() -> Self {
        Self::default()
    }

    /// Executes one full observe -> diff -> bounded-concurrent-act pass.
    pub async fn run_once(
        &mut self,
        writer: &WriteStore,
        herdr: &dyn HerdrBackend,
        handler: &dyn ReconcileActionHandler,
        cfg: &ReconcileConfig,
        trigger: ReconcileTrigger,
    ) -> Result<ReconcilePassReport, OrchestratorError> {
        let now = writer.now();
        let concurrency = cfg.effective_concurrency();

        let lock = if !cfg.dry_run {
            match writer.try_acquire_reconcile_engine_lock().await? {
                Some(l) => Some(l),
                None => {
                    return Ok(ReconcilePassReport {
                        trigger,
                        observed_at: format_system_time_rfc3339(now),
                        dry_run: false,
                        locked: false,
                        skipped_locked: true,
                        herdr_available: false,
                        herdr_error: None,
                        concurrency,
                        planned_actions: 0,
                        executed: 0,
                        noops: 0,
                        skipped: 0,
                        timed_out: 0,
                        failed: 0,
                        settled_messages: 0,
                        expired_leases: 0,
                        panes_synced: 0,
                        thrashing_detected: 0,
                        actions: Vec::new(),
                    });
                }
            }
        } else {
            None
        };

        let result = self
            .run_pass_body(writer, herdr, handler, cfg, trigger, now, lock.is_some())
            .await;

        if let Some(l) = lock {
            l.release().await;
        }
        result
    }

    /// Runs the persistent `--watch` loop driven by PostgreSQL `LISTEN qm_events`
    /// plus the min-heap next-deadline wakeup scheduler.
    pub async fn run_watch<F>(
        &mut self,
        writer: &WriteStore,
        herdr: &dyn HerdrBackend,
        handler: &dyn ReconcileActionHandler,
        cfg: &ReconcileConfig,
        watch_cfg: &WatchConfig,
        mut on_pass: F,
    ) -> Result<Vec<ReconcilePassReport>, OrchestratorError>
    where
        F: FnMut(&ReconcilePassReport),
    {
        let mut listener: Option<EventListener> = writer.listen_events().await.ok();
        let mut reports = Vec::new();
        let mut next_trigger = ReconcileTrigger::WatchInitial;

        loop {
            let report = self
                .run_once(writer, herdr, handler, cfg, next_trigger)
                .await?;
            on_pass(&report);
            reports.push(report);

            if let Some(max) = watch_cfg.max_passes {
                if reports.len() >= max {
                    break;
                }
            }

            // Reconnect LISTEN lazily if previously dropped.
            if listener.is_none() {
                listener = writer.listen_events().await.ok();
            }

            let now = writer.now();
            let deadlines = writer
                .upcoming_reconcile_deadlines(cfg.idle_grace)
                .await
                .unwrap_or_default();
            let (wait_dur, earliest_deadline) =
                compute_next_wakeup(&deadlines, now, watch_cfg.poll_interval);

            enum WakeEvent {
                Notification(QmEventNotification),
                ListenerClosed,
                Timer,
                Shutdown,
            }

            let wake = match listener.as_mut() {
                Some(l) => {
                    tokio::select! {
                        maybe_notif = l.recv() => match maybe_notif {
                            Some(n) => WakeEvent::Notification(n),
                            None => WakeEvent::ListenerClosed,
                        },
                        _ = tokio::time::sleep(wait_dur) => WakeEvent::Timer,
                        _ = tokio::signal::ctrl_c() => WakeEvent::Shutdown,
                    }
                }
                None => {
                    tokio::select! {
                        _ = tokio::time::sleep(wait_dur) => WakeEvent::Timer,
                        _ = tokio::signal::ctrl_c() => WakeEvent::Shutdown,
                    }
                }
            };

            match wake {
                WakeEvent::Shutdown => break,
                WakeEvent::ListenerClosed => {
                    listener = None;
                    next_trigger = ReconcileTrigger::PollTimer;
                }
                WakeEvent::Timer => {
                    next_trigger = match earliest_deadline {
                        Some(d) if d.due_at <= now + wait_dur + Duration::from_millis(50) => {
                            ReconcileTrigger::Deadline {
                                kind: d.kind,
                                entity_id: d.entity_id,
                            }
                        }
                        _ => ReconcileTrigger::PollTimer,
                    };
                }
                WakeEvent::Notification(mut notif) => {
                    // Coalesce burst notifications over the short debounce window.
                    if !watch_cfg.debounce.is_zero() {
                        tokio::time::sleep(watch_cfg.debounce).await;
                        if let Some(l) = listener.as_mut() {
                            while let Some(newer) = l.try_recv() {
                                notif = newer;
                            }
                        }
                    }
                    next_trigger = ReconcileTrigger::EventNotification {
                        seq: notif.seq,
                        kind: notif.kind,
                        entity_id: notif.entity_id,
                    };
                }
            }
        }

        Ok(reports)
    }

    #[allow(clippy::too_many_arguments)]
    async fn run_pass_body(
        &mut self,
        writer: &WriteStore,
        herdr: &dyn HerdrBackend,
        handler: &dyn ReconcileActionHandler,
        cfg: &ReconcileConfig,
        trigger: ReconcileTrigger,
        now: SystemTime,
        locked: bool,
    ) -> Result<ReconcilePassReport, OrchestratorError> {
        let snapshot = observe_snapshot(writer, herdr, now).await?;
        let planned = compute_reconcile_plan(&snapshot, &self.last_synced_panes, cfg.idle_grace);
        let concurrency = cfg.effective_concurrency();
        let planned_actions = planned.len();
        let thrashing_detected = snapshot.thrashing_tasks.len();

        // Separate the single DB-only deadline settlement from the parallel fan-out.
        let mut parallel_actions = Vec::with_capacity(planned.len());
        let mut run_settle = false;
        for action in planned {
            if matches!(action, ReconcileAction::SettleExpiredDeadlines) {
                run_settle = true;
            } else {
                parallel_actions.push(action);
            }
        }

        let mut results: Vec<ReconcileActionResult> = Vec::with_capacity(planned_actions);
        let mut settled_messages = 0usize;
        let mut expired_leases = 0usize;

        if run_settle {
            if cfg.dry_run {
                results.push(ReconcileActionResult {
                    kind: ReconcileActionKind::SettleDeadlines,
                    target_id: "global".to_string(),
                    status: ReconcileActionStatus::WouldExecute,
                    summary: "would settle overdue messages and expire overdue leases".to_string(),
                });
            } else {
                match timeout(cfg.action_timeout, async {
                    let msg_rep = writer.settle_messages(None, Some(now)).await?;
                    let leases = writer.expire_overdue_leases(&cfg.actor, Some(now)).await?;
                    Ok::<_, qm_store::StoreError>((msg_rep, leases))
                })
                .await
                {
                    Ok(Ok((msg_rep, leases))) => {
                        settled_messages = msg_rep.defaulted_ids.len() + msg_rep.expired_ids.len();
                        expired_leases = leases.len();
                        let status = if settled_messages > 0 || expired_leases > 0 {
                            ReconcileActionStatus::Executed
                        } else {
                            ReconcileActionStatus::Noop
                        };
                        results.push(ReconcileActionResult {
                            kind: ReconcileActionKind::SettleDeadlines,
                            target_id: "global".to_string(),
                            status,
                            summary: format!(
                                "settled {settled_messages} overdue message(s), expired {expired_leases} lease(s)"
                            ),
                        });
                    }
                    Ok(Err(err)) => {
                        results.push(ReconcileActionResult {
                            kind: ReconcileActionKind::SettleDeadlines,
                            target_id: "global".to_string(),
                            status: ReconcileActionStatus::Failed,
                            summary: format!("deadline settlement failed: {err}"),
                        });
                    }
                    Err(_) => {
                        results.push(ReconcileActionResult {
                            kind: ReconcileActionKind::SettleDeadlines,
                            target_id: "global".to_string(),
                            status: ReconcileActionStatus::TimedOut,
                            summary: format!(
                                "deadline settlement timed out after {:?}",
                                cfg.action_timeout
                            ),
                        });
                    }
                }
            }
        }

        // Execute independent per-task and per-pane actions with bounded concurrency
        // (`buffer_unordered(concurrency)`) and per-action timeouts.
        let live_agents = &snapshot.live_agents;
        let active_dispatches = &snapshot.active_dispatches;
        let action_timeout = cfg.action_timeout;

        let fanout_outcomes: Vec<(ReconcileActionResult, Option<(String, PaneMetadata)>)> =
            stream::iter(parallel_actions)
                .map(|action| async move {
                    match action {
                        ReconcileAction::SettleExpiredDeadlines => unreachable!(),
                        ReconcileAction::ReconcileScheduledTask { task, thrashing } => {
                            let tid = task.id.clone();
                            let fut = handler.reconcile_scheduled_task(
                                &task,
                                thrashing.as_ref(),
                                live_agents,
                                cfg,
                            );
                            let res = match timeout(action_timeout, fut).await {
                                Ok(Ok(r)) => r,
                                Ok(Err(err)) => ReconcileActionResult {
                                    kind: ReconcileActionKind::ScheduleTask,
                                    target_id: tid,
                                    status: ReconcileActionStatus::Failed,
                                    summary: err,
                                },
                                Err(_) => ReconcileActionResult {
                                    kind: ReconcileActionKind::ScheduleTask,
                                    target_id: tid,
                                    status: ReconcileActionStatus::TimedOut,
                                    summary: format!(
                                        "scheduled task reconcile timed out after {action_timeout:?}"
                                    ),
                                },
                            };
                            (res, None)
                        }
                        ReconcileAction::CleanupClosedTask { task } => {
                            let tid = task.task_id.clone();
                            let fut =
                                handler.cleanup_closed_task(&task, active_dispatches, cfg);
                            let res = match timeout(action_timeout, fut).await {
                                Ok(Ok(r)) => r,
                                Ok(Err(err)) => ReconcileActionResult {
                                    kind: ReconcileActionKind::CleanupTask,
                                    target_id: tid,
                                    status: ReconcileActionStatus::Failed,
                                    summary: err,
                                },
                                Err(_) => ReconcileActionResult {
                                    kind: ReconcileActionKind::CleanupTask,
                                    target_id: tid,
                                    status: ReconcileActionStatus::TimedOut,
                                    summary: format!(
                                        "closed task cleanup timed out after {action_timeout:?}"
                                    ),
                                },
                            };
                            (res, None)
                        }
                        ReconcileAction::SyncPaneMetadata {
                            pane_id,
                            task_id,
                            metadata,
                        } => {
                            if cfg.dry_run {
                                return (
                                    ReconcileActionResult {
                                        kind: ReconcileActionKind::SyncPaneMetadata,
                                        target_id: format!("{pane_id} ({task_id})"),
                                        status: ReconcileActionStatus::WouldExecute,
                                        summary: "would sync Herdr pane metadata".to_string(),
                                    },
                                    None,
                                );
                            }
                            let fut = async {
                                if herdr.is_pane_scrolled(&pane_id).await.unwrap_or(false) {
                                    return Ok(ReconcileActionResult {
                                        kind: ReconcileActionKind::SyncPaneMetadata,
                                        target_id: format!("{pane_id} ({task_id})"),
                                        status: ReconcileActionStatus::Skipped,
                                        summary: "pane viewport is scrolled up".to_string(),
                                    });
                                }
                                herdr.report_pane_metadata(&pane_id, &metadata).await?;
                                Ok::<_, qm_herdr::HerdrError>(ReconcileActionResult {
                                    kind: ReconcileActionKind::SyncPaneMetadata,
                                    target_id: format!("{pane_id} ({task_id})"),
                                    status: ReconcileActionStatus::Executed,
                                    summary: "synced Herdr pane metadata".to_string(),
                                })
                            };
                            match timeout(action_timeout, fut).await {
                                Ok(Ok(r)) => {
                                    let cache_entry = (r.status == ReconcileActionStatus::Executed)
                                        .then_some((pane_id, metadata));
                                    (r, cache_entry)
                                }
                                Ok(Err(err)) => (
                                    ReconcileActionResult {
                                        kind: ReconcileActionKind::SyncPaneMetadata,
                                        target_id: format!("{pane_id} ({task_id})"),
                                        status: ReconcileActionStatus::Failed,
                                        summary: format!("pane metadata sync failed: {err}"),
                                    },
                                    None,
                                ),
                                Err(_) => (
                                    ReconcileActionResult {
                                        kind: ReconcileActionKind::SyncPaneMetadata,
                                        target_id: format!("{pane_id} ({task_id})"),
                                        status: ReconcileActionStatus::TimedOut,
                                        summary: format!(
                                            "pane metadata sync timed out after {action_timeout:?}"
                                        ),
                                    },
                                    None,
                                ),
                            }
                        }
                    }
                })
                .buffer_unordered(concurrency)
                .collect()
                .await;

        let mut panes_synced = 0usize;
        // Prune dead panes from cache so recreated pane IDs always sync cleanly.
        let live_pane_set: std::collections::HashSet<&str> = snapshot
            .live_agents
            .iter()
            .map(|a| a.pane_id.as_str())
            .collect();
        self.last_synced_panes
            .retain(|pane_id, _| live_pane_set.contains(pane_id.as_str()));

        for (res, cache_update) in fanout_outcomes {
            if let Some((pane_id, meta)) = cache_update {
                self.last_synced_panes.insert(pane_id, meta);
                panes_synced += 1;
            }
            results.push(res);
        }

        // Sort deterministically for stable CLI/JSON output.
        results.sort_by(|a, b| {
            (a.kind as u8)
                .cmp(&(b.kind as u8))
                .then_with(|| a.target_id.cmp(&b.target_id))
        });

        let mut executed = 0usize;
        let mut noops = 0usize;
        let mut skipped = 0usize;
        let mut timed_out = 0usize;
        let mut failed = 0usize;
        for r in &results {
            match r.status {
                ReconcileActionStatus::Executed | ReconcileActionStatus::WouldExecute => {
                    executed += 1
                }
                ReconcileActionStatus::Noop => noops += 1,
                ReconcileActionStatus::Skipped => skipped += 1,
                ReconcileActionStatus::TimedOut => timed_out += 1,
                ReconcileActionStatus::Failed => failed += 1,
            }
        }

        Ok(ReconcilePassReport {
            trigger,
            observed_at: format_system_time_rfc3339(now),
            dry_run: cfg.dry_run,
            locked,
            skipped_locked: false,
            herdr_available: snapshot.herdr_available,
            herdr_error: snapshot.herdr_error,
            concurrency,
            planned_actions,
            executed,
            noops,
            skipped,
            timed_out,
            failed,
            settled_messages,
            expired_leases,
            panes_synced,
            thrashing_detected,
            actions: results,
        })
    }
}

/// Captures a single unified observation across Herdr and Postgres for one pass.
pub async fn observe_snapshot(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    now: SystemTime,
) -> Result<ReconcileSnapshot, OrchestratorError> {
    let (herdr_available, herdr_error, live_agents) = match herdr.list_agents().await {
        Ok(agents) => (true, None, agents),
        Err(err) => (false, Some(err.to_string()), Vec::new()),
    };

    let scheduled_tasks = writer.list_active_scheduled_tasks().await?;
    let closed_dispatched_tasks = writer.list_closed_dispatched_tasks(None, None).await?;
    let active_dispatches = writer.list_active_dispatches().await?;
    let thrashing_tasks = writer.list_thrashing_tasks().await?;

    let mut pane_targets = Vec::new();
    if herdr_available && !live_agents.is_empty() {
        let live_pane_ids: Vec<String> = live_agents
            .iter()
            .map(|a| a.pane_id.trim().to_string())
            .filter(|p| !p.is_empty())
            .collect();
        let dispatches = writer.list_dispatches_by_pane_ids(&live_pane_ids).await?;
        type PaneMatchEntry = (String, Option<DispatchMode>, Option<i32>, Option<String>);
        let mut by_pane: HashMap<String, PaneMatchEntry> = HashMap::with_capacity(dispatches.len());
        for d in dispatches {
            let pid = d.pane_id.trim();
            if pid.is_empty() {
                continue;
            }
            let parsed_round =
                parse_task_id_from_agent_name(&d.agent_name).and_then(|p| p.review_round);
            by_pane.insert(
                pid.to_string(),
                (
                    d.task_id,
                    Some(d.mode),
                    parsed_round,
                    (!d.agent_name.trim().is_empty()).then_some(d.agent_name),
                ),
            );
        }

        let mut task_cache: HashMap<String, Option<TaskDetail>> = HashMap::new();
        let mut review_round_cache: HashMap<String, Option<i32>> = HashMap::new();

        for agent in &live_agents {
            let pane_id = agent.pane_id.trim();
            if pane_id.is_empty() {
                continue;
            }
            let agent_name = agent
                .name
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string);

            let matched = by_pane.get(pane_id).cloned().or_else(|| {
                agent_name
                    .as_deref()
                    .and_then(parse_task_id_from_agent_name)
                    .map(|p| (p.task_id, Some(p.mode), p.review_round, agent_name.clone()))
            });
            let Some((task_id, mode, parsed_round, disp_agent)) = matched else {
                continue;
            };

            if !task_cache.contains_key(&task_id) {
                let detail = writer.task_detail(&task_id, 0).await.ok();
                task_cache.insert(task_id.clone(), detail);
            }
            let Some(detail) = task_cache.get(&task_id).and_then(|o| o.as_ref()) else {
                continue;
            };

            let review_round = if mode == Some(DispatchMode::Verify) {
                if parsed_round.is_some() {
                    parsed_round
                } else {
                    if !review_round_cache.contains_key(&detail.id) {
                        let round = writer
                            .review_loop(&detail.id)
                            .await
                            .ok()
                            .flatten()
                            .map(|l| l.current_round)
                            .filter(|&r| r > 0);
                        review_round_cache.insert(detail.id.clone(), round);
                    }
                    review_round_cache.get(&detail.id).copied().flatten()
                }
            } else {
                None
            };

            let display_agent = agent_name
                .as_deref()
                .or(disp_agent.as_deref())
                .or(Some(detail.id.as_str()));
            let metadata = build_pane_metadata(&PaneMetadataInput {
                task_id: &detail.id,
                title: &detail.title,
                status: detail.status.as_str(),
                repo: detail.repo.as_deref(),
                mode,
                is_held: is_hold_active_at(detail.hold.as_ref(), now),
                review_round,
                display_agent,
            });
            pane_targets.push(PaneSyncTarget {
                pane_id: pane_id.to_string(),
                task_id: detail.id.clone(),
                metadata,
            });
        }
    }

    Ok(ReconcileSnapshot {
        observed_at: now,
        herdr_available,
        herdr_error,
        live_agents,
        scheduled_tasks,
        closed_dispatched_tasks,
        active_dispatches,
        thrashing_tasks,
        pane_targets,
    })
}

fn is_hold_active_at(hold: Option<&TaskHold>, now: SystemTime) -> bool {
    let Some(h) = hold else {
        return false;
    };
    match h.until.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        None => true,
        Some(raw) => match parse_rfc3339_utc(raw) {
            Ok(until) => until > now,
            Err(_) => true,
        },
    }
}

#[cfg(test)]
mod tests {
    use std::time::UNIX_EPOCH;

    use qm_core::{CleanupEventSummary, DispatchRecord};

    use super::*;

    fn sample_meta(task_id: &str, status: &str) -> PaneMetadata {
        build_pane_metadata(&PaneMetadataInput {
            task_id,
            title: "Demo",
            status,
            repo: Some("demo"),
            mode: Some(DispatchMode::Work),
            is_held: false,
            review_round: None,
            display_agent: Some(task_id),
        })
    }

    #[test]
    fn compute_reconcile_plan_diffs_panes_and_skips_clean_or_in_grace_tasks() {
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let meta_same = sample_meta("t-same01", "in_progress");
        let meta_changed = sample_meta("t-diff01", "needs_me");

        let mut last_synced = HashMap::new();
        last_synced.insert("w1:p1".to_string(), meta_same.clone());

        let snapshot = ReconcileSnapshot {
            observed_at: t0 + Duration::from_secs(600), // 10m after close (< 1h grace)
            herdr_available: true,
            herdr_error: None,
            live_agents: vec![AgentInfo {
                name: Some("t-grace1".to_string()),
                agent: Some("claude".to_string()),
                agent_status: "idle".to_string(),
                pane_id: "w2:p1".to_string(),
                tab_id: "w2:t1".to_string(),
                workspace_id: "w2".to_string(),
                cwd: None,
                focused: false,
                state_change_seq: 1,
            }],
            scheduled_tasks: vec![ActiveScheduledTaskRecord {
                id: "t-sched1".to_string(),
                title: "Daily".to_string(),
                status: "in_progress".to_string(),
                schedule_name: "daily".to_string(),
                updated_at: format_system_time_rfc3339(t0),
                has_dispatch_failure: false,
            }],
            closed_dispatched_tasks: vec![
                // Terminally clean -> skipped!
                ClosedDispatchedTask {
                    task_id: "t-clean1".to_string(),
                    title: "Clean".to_string(),
                    repo: None,
                    closed_at: Some(format_system_time_rfc3339(t0)),
                    dispatches: vec![DispatchRecord {
                        event_id: "evt-111111111111".to_string(),
                        task_id: "t-clean1".to_string(),
                        mode: DispatchMode::Work,
                        actor: "claude".to_string(),
                        agent_name: "t-clean1".to_string(),
                        agent_kind: "claude".to_string(),
                        model: None,
                        workspace_id: "w9".to_string(),
                        tab_id: None,
                        pane_id: "w9:p1".to_string(),
                        worktree_path: "/tmp/wt1".to_string(),
                        branch: "b1".to_string(),
                        claim_fencing: 1,
                        retries: Default::default(),
                        dispatched_at: format_system_time_rfc3339(t0),
                    }],
                    latest_cleanup: Some(CleanupEventSummary {
                        event_id: "evt-222222222222".to_string(),
                        outcome: CleanupOverallOutcome::Cleaned,
                        dispatch_event_id: Some("evt-111111111111".to_string()),
                        fingerprint: None,
                        actor: "cleanup".to_string(),
                        cleaned_at: format_system_time_rfc3339(t0),
                    }),
                },
                // SkippedLiveWorker within 1h idle_grace with live agent -> skipped!
                ClosedDispatchedTask {
                    task_id: "t-grace1".to_string(),
                    title: "Grace".to_string(),
                    repo: None,
                    closed_at: Some(format_system_time_rfc3339(t0)),
                    dispatches: vec![DispatchRecord {
                        event_id: "evt-333333333333".to_string(),
                        task_id: "t-grace1".to_string(),
                        mode: DispatchMode::Work,
                        actor: "claude".to_string(),
                        agent_name: "t-grace1".to_string(),
                        agent_kind: "claude".to_string(),
                        model: None,
                        workspace_id: "w2".to_string(),
                        tab_id: None,
                        pane_id: "w2:p1".to_string(),
                        worktree_path: "/tmp/wt2".to_string(),
                        branch: "b2".to_string(),
                        claim_fencing: 1,
                        retries: Default::default(),
                        dispatched_at: format_system_time_rfc3339(t0),
                    }],
                    latest_cleanup: Some(CleanupEventSummary {
                        event_id: "evt-444444444444".to_string(),
                        outcome: CleanupOverallOutcome::SkippedLiveWorker,
                        dispatch_event_id: Some("evt-333333333333".to_string()),
                        fingerprint: None,
                        actor: "cleanup".to_string(),
                        cleaned_at: format_system_time_rfc3339(t0),
                    }),
                },
                // Never cleaned -> planned!
                ClosedDispatchedTask {
                    task_id: "t-dirty1".to_string(),
                    title: "Needs cleanup".to_string(),
                    repo: None,
                    closed_at: Some(format_system_time_rfc3339(t0)),
                    dispatches: vec![DispatchRecord {
                        event_id: "evt-555555555555".to_string(),
                        task_id: "t-dirty1".to_string(),
                        mode: DispatchMode::Work,
                        actor: "claude".to_string(),
                        agent_name: "t-dirty1".to_string(),
                        agent_kind: "claude".to_string(),
                        model: None,
                        workspace_id: "w3".to_string(),
                        tab_id: None,
                        pane_id: "w3:p1".to_string(),
                        worktree_path: "/tmp/wt3".to_string(),
                        branch: "b3".to_string(),
                        claim_fencing: 1,
                        retries: Default::default(),
                        dispatched_at: format_system_time_rfc3339(t0),
                    }],
                    latest_cleanup: None,
                },
            ],
            active_dispatches: Vec::new(),
            thrashing_tasks: Vec::new(),
            pane_targets: vec![
                PaneSyncTarget {
                    pane_id: "w1:p1".to_string(),
                    task_id: "t-same01".to_string(),
                    metadata: meta_same,
                },
                PaneSyncTarget {
                    pane_id: "w1:p2".to_string(),
                    task_id: "t-diff01".to_string(),
                    metadata: meta_changed,
                },
            ],
        };

        let plan = compute_reconcile_plan(&snapshot, &last_synced, Duration::from_secs(3600));
        // Should contain: SettleExpiredDeadlines, ReconcileScheduledTask(t-sched1),
        // CleanupClosedTask(t-dirty1), SyncPaneMetadata(w1:p2).
        assert_eq!(plan.len(), 4);
        assert!(matches!(plan[0], ReconcileAction::SettleExpiredDeadlines));
        assert!(matches!(
            &plan[1],
            ReconcileAction::ReconcileScheduledTask { task, .. } if task.id == "t-sched1"
        ));
        assert!(matches!(
            &plan[2],
            ReconcileAction::CleanupClosedTask { task } if task.task_id == "t-dirty1"
        ));
        assert!(matches!(
            &plan[3],
            ReconcileAction::SyncPaneMetadata { pane_id, .. } if pane_id == "w1:p2"
        ));
    }

    #[test]
    fn compute_next_wakeup_selects_earliest_deadline_via_min_heap() {
        let now = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let fallback = Duration::from_secs(300);
        let deadlines = vec![
            ScheduledDeadline {
                due_at: now + Duration::from_secs(180),
                kind: DeadlineKind::HoldExpiry,
                entity_id: "t-hold1".to_string(),
            },
            ScheduledDeadline {
                due_at: now + Duration::from_secs(12),
                kind: DeadlineKind::CleanupIdleGrace,
                entity_id: "t-clean1".to_string(),
            },
            ScheduledDeadline {
                due_at: now + Duration::from_secs(90),
                kind: DeadlineKind::LeaseExpiry,
                entity_id: "lse-0123456789ab".to_string(),
            },
        ];

        let (wait, chosen) = compute_next_wakeup(&deadlines, now, fallback);
        assert_eq!(wait, Duration::from_secs(12));
        assert_eq!(chosen.unwrap().entity_id, "t-clean1");

        // Empty deadlines fall back cleanly.
        let (wait_empty, none) = compute_next_wakeup(&[], now, fallback);
        assert_eq!(wait_empty, fallback);
        assert!(none.is_none());
    }
}
