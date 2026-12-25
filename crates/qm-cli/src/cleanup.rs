use std::collections::BTreeSet;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use qm_herdr::{
    canonical_or_clean_path, delete_merged_branch_async, inspect_branch_for_deletion_async,
    inspect_worktree_for_cleanup_async, prune_worktrees_async, remove_clean_merged_worktree_async,
    AgentInfo, BranchDeleteOutcome, BranchMergeStatus, HerdrBackend, HerdrError,
    WorktreeInspection,
};
use qm_store::{
    evaluate_cleanup_worker_teardown, format_grace_duration, is_live_worker_status,
    parse_rfc3339_utc, resolve_repo_path, ActiveDispatch, BranchCleanupAction,
    BranchCleanupOutcome, CleanupEventSummary, CleanupOverallOutcome, CleanupSweepReport,
    CleanupTrigger, ClosedDispatchedTask, DispatchMode, DispatchRecord, DomainError,
    HerdrCleanupAction, HerdrCleanupOutcome, QmConfig, RecordCleanupInput, Store, StoreError,
    TaskCleanupReport, WorkerTeardownDecision, WorktreeCleanupAction, WorktreeCleanupOutcome,
    WorktreePreserveReason, WriteStore, DEFAULT_BASE_BRANCH,
};

use crate::dispatch::CliError;

/// Read-only or write-capable store handle for cleanup execution.
/// `--dry-run` always stays on [`CleanupStore::Read`] so it never requires a
/// write connection or mutates the store.
pub enum CleanupStore<'a> {
    Read(&'a Store),
    Write(&'a WriteStore),
}

impl<'a> CleanupStore<'a> {
    async fn task_detail(&self, task_id: &str) -> Result<qm_store::TaskDetail, StoreError> {
        match self {
            Self::Read(s) => s.task_detail(task_id, 0).await,
            Self::Write(w) => w.task_detail(task_id, 0).await,
        }
    }

    async fn list_dispatches(&self, task_id: &str) -> Result<Vec<DispatchRecord>, StoreError> {
        match self {
            Self::Read(s) => s.list_dispatches(task_id).await,
            Self::Write(w) => w.list_dispatches(task_id).await,
        }
    }

    async fn latest_cleanup_event(
        &self,
        task_id: &str,
    ) -> Result<Option<CleanupEventSummary>, StoreError> {
        match self {
            Self::Read(s) => s.latest_cleanup_event(task_id).await,
            Self::Write(w) => w.latest_cleanup_event(task_id).await,
        }
    }

    async fn list_active_dispatches(&self) -> Result<Vec<ActiveDispatch>, StoreError> {
        match self {
            Self::Read(s) => s.list_active_dispatches().await,
            Self::Write(w) => w.list_active_dispatches().await,
        }
    }

    async fn list_closed_dispatched_tasks(
        &self,
        repo: Option<&str>,
        limit: Option<i64>,
    ) -> Result<Vec<ClosedDispatchedTask>, StoreError> {
        match self {
            Self::Read(s) => s.list_closed_dispatched_tasks(repo, limit).await,
            Self::Write(w) => w.list_closed_dispatched_tasks(repo, limit).await,
        }
    }
}

/// Strictly best-effort post-close cleanup hook called from the CLI layer after
/// a close transaction (`verified`, `attested`, or `operator`) commits.
///
/// Guarantees:
/// - Never fails, blocks, or reopens the close.
/// - Returns `None` when the closed task has no recorded dispatches (leaving
///   never-dispatched tasks silent and avoiding unnecessary Herdr calls).
/// - Records cleanup outcomes (`closed` / `removed` / `preserved` / `skipped` /
///   `failed`) onto the task without altering the task row, verdict, prior
///   notes, or dispatch record.
pub async fn run_post_close_cleanup(
    writer: &WriteStore,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    task_id: &str,
    actor: &str,
) -> Option<TaskCleanupReport> {
    match writer.list_dispatches(task_id).await {
        Ok(dispatches) if dispatches.is_empty() => return None,
        Ok(_) => {}
        Err(err) => {
            return Some(failed_post_close_report(
                task_id,
                format!("failed to load recorded dispatches for cleanup: {err}"),
            ));
        }
    }

    match execute_cleanup_task(
        CleanupStore::Write(writer),
        cfg,
        herdr,
        task_id,
        actor,
        CleanupTrigger::PostClose,
        false,
        None,
        None,
        None,
    )
    .await
    {
        Ok(report) => Some(report),
        Err(err) => Some(failed_post_close_report(
            task_id,
            format!("post-close cleanup error: {err}"),
        )),
    }
}

/// Executes cleanup (or dry-run preview) for a single closed task from its
/// recorded `task.dispatched` event(s).
#[allow(clippy::too_many_arguments)]
pub async fn execute_cleanup_task(
    store: CleanupStore<'_>,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    task_id: &str,
    actor: &str,
    trigger: CleanupTrigger,
    dry_run: bool,
    idle_grace_override: Option<Duration>,
    preloaded_active: Option<&[ActiveDispatch]>,
    preloaded_task: Option<&ClosedDispatchedTask>,
) -> Result<TaskCleanupReport, CliError> {
    let idle_grace = match idle_grace_override {
        Some(d) => d,
        None => cfg.cleanup_idle_grace()?,
    };
    let now = SystemTime::now();

    let (resolved_id, task_title, task_repo, closed_at_str, dispatches, latest_cleanup) =
        if let Some(ct) = preloaded_task {
            (
                ct.task_id.clone(),
                Some(ct.title.clone()),
                ct.repo.clone(),
                ct.closed_at.clone(),
                ct.dispatches.clone(),
                ct.latest_cleanup.clone(),
            )
        } else {
            let detail = store.task_detail(task_id).await?;
            if detail.status != "closed" {
                return Err(StoreError::InvalidTransition(format!(
                    "cannot clean up non-closed task {} (status={}); close the task first",
                    detail.id, detail.status
                ))
                .into());
            }
            let dispatches = store.list_dispatches(&detail.id).await?;
            let latest_cleanup = store.latest_cleanup_event(&detail.id).await?;
            (
                detail.id,
                Some(detail.title),
                detail.repo,
                detail.closed_at,
                dispatches,
                latest_cleanup,
            )
        };
    let closed_at = closed_at_str
        .as_deref()
        .and_then(|s| parse_rfc3339_utc(s).ok());

    if dispatches.is_empty() {
        return Ok(TaskCleanupReport {
            task_id: resolved_id,
            task_title,
            trigger,
            dry_run,
            noop: true,
            record_suppressed: false,
            outcome: CleanupOverallOutcome::NoDispatch,
            dispatch_event_id: None,
            dispatches_evaluated: 0,
            herdr: Vec::new(),
            worktree: WorktreeCleanupOutcome::not_applicable("no dispatch recorded for task"),
            branch: BranchCleanupOutcome::not_applicable("no dispatch recorded for task"),
            event_id: None,
            note_seq: None,
            warnings: Vec::new(),
        });
    }

    let owned_active;
    let active_dispatches: &[ActiveDispatch] = match preloaded_active {
        Some(slice) => slice,
        None => {
            owned_active = store.list_active_dispatches().await?;
            &owned_active
        }
    };
    let other_active: Vec<&ActiveDispatch> = active_dispatches
        .iter()
        .filter(|a| a.task_id != resolved_id)
        .collect();

    let latest_dispatch_event_id = Some(dispatches[0].event_id.clone());
    let dispatches_evaluated = dispatches.len();

    let previously_clean_for_dispatch = latest_cleanup.as_ref().is_some_and(|prev| {
        prev.dispatch_event_id == latest_dispatch_event_id && prev.outcome.is_clean_terminal()
    });
    let previously_herdr_clean_for_dispatch = latest_cleanup.as_ref().is_some_and(|prev| {
        prev.dispatch_event_id == latest_dispatch_event_id
            && prev
                .fingerprint
                .as_ref()
                .is_some_and(|fp| fp.herdr_all_clean)
    });

    // During scheduled/backlog sweeps, skip tasks whose latest dispatch is
    // already terminally clean without re-probing Herdr or git. This keeps
    // sweeps bounded to active candidates and prevents a transient Herdr outage
    // from recording spurious `failed` events onto already-cleaned tasks.
    if trigger == CleanupTrigger::Sweep && previously_clean_for_dispatch {
        return Ok(TaskCleanupReport {
            task_id: resolved_id,
            task_title,
            trigger,
            dry_run,
            noop: true,
            record_suppressed: false,
            outcome: CleanupOverallOutcome::AlreadyClean,
            dispatch_event_id: latest_dispatch_event_id,
            dispatches_evaluated,
            herdr: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::AlreadyGone,
                workspace_id: non_empty_opt(&dispatches[0].workspace_id),
                pane_id: non_empty_opt(&dispatches[0].pane_id),
                agent_name: non_empty_opt(&dispatches[0].agent_name),
                live_agent_status: None,
                shared_workspace: false,
                reason: "already cleaned in prior cleanup".to_string(),
            }],
            worktree: WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::AlreadyGone,
                path: non_empty_opt(&dispatches[0].worktree_path),
                preserve_reason: None,
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: "already cleaned in prior cleanup".to_string(),
            },
            branch: BranchCleanupOutcome {
                action: BranchCleanupAction::AlreadyGone,
                branch: non_empty_opt(&dispatches[0].branch),
                deleted_branches: Vec::new(),
                preserved_branches: Vec::new(),
                reason: "already cleaned in prior cleanup".to_string(),
            },
            event_id: None,
            note_seq: None,
            warnings: Vec::new(),
        });
    }

    // 1. Herdr workspace/pane inspection & teardown under live-worker + shared-workspace rails.
    //    During sweeps, if Herdr was already confirmed clean/closed for this
    //    exact dispatch (e.g. a task whose workspace closed and whose dirty
    //    worktree was preserved), don't re-probe Herdr so transient Herdr
    //    unavailability cannot overwrite its preserved state with a failure.
    let herdr_eval = if trigger == CleanupTrigger::Sweep && previously_herdr_clean_for_dispatch {
        HerdrEvalResult {
            outcomes: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::AlreadyGone,
                workspace_id: non_empty_opt(&dispatches[0].workspace_id),
                pane_id: non_empty_opt(&dispatches[0].pane_id),
                agent_name: non_empty_opt(&dispatches[0].agent_name),
                live_agent_status: None,
                shared_workspace: false,
                reason: "Herdr targets already cleaned in prior cleanup".to_string(),
            }],
            any_live_worker: false,
            any_liveness_check_failed: false,
        }
    } else {
        evaluate_herdr_cleanup(
            &dispatches,
            &other_active,
            herdr,
            closed_at,
            now,
            idle_grace,
            dry_run,
        )
        .await
    };

    // 2. Git worktree & branch inspection / removal under live-worker + dirty/unmerged rails.
    let base_branch = cfg
        .base_branch
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or(DEFAULT_BASE_BRANCH);
    let repo_path_hint = resolve_repo_path(cfg, task_repo.as_deref())
        .ok()
        .map(|(_, path)| path);

    let (worktree, branch) = evaluate_worktree_and_branch_cleanup(
        &dispatches,
        &other_active,
        repo_path_hint.as_deref(),
        base_branch,
        herdr_eval.any_live_worker,
        herdr_eval.any_liveness_check_failed,
        dry_run,
    )
    .await;

    // 2b. Clean up any ephemeral detached read-only `.review-<task>-r*` worktrees (T2.4).
    if !dry_run && !herdr_eval.any_live_worker && !herdr_eval.any_liveness_check_failed {
        if let Some(ref repo_root) = repo_path_hint {
            if repo_root.is_dir() {
                let rr = repo_root.clone();
                let tid = resolved_id.clone();
                if let Ok(Ok(rev_wts)) = tokio::task::spawn_blocking(move || {
                    qm_herdr::list_task_review_worktrees(&rr, &tid)
                })
                .await
                {
                    for rev_wt in rev_wts {
                        let _ = qm_herdr::remove_readonly_review_worktree_async(
                            repo_root.clone(),
                            rev_wt,
                        )
                        .await;
                    }
                }
            }
        }
    }

    let mut report = TaskCleanupReport {
        task_id: resolved_id.clone(),
        task_title,
        trigger,
        dry_run,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Cleaned,
        dispatch_event_id: latest_dispatch_event_id.clone(),
        dispatches_evaluated,
        herdr: herdr_eval.outcomes,
        worktree,
        branch,
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };

    let mutated = report.has_mutation();

    let has_failure = report.has_failure();
    let has_live_skip = report
        .herdr
        .iter()
        .any(|h| h.action == HerdrCleanupAction::SkippedLiveWorker)
        || report.worktree.action == WorktreeCleanupAction::SkippedLiveWorker
        || report.branch.action == BranchCleanupAction::SkippedLiveWorker;
    let has_preserved = report
        .herdr
        .iter()
        .any(|h| h.action == HerdrCleanupAction::SkippedSharedTarget)
        || report.worktree.action == WorktreeCleanupAction::Preserved
        || report.branch.action == BranchCleanupAction::Preserved;
    let all_clean_or_gone = report.herdr.iter().all(|h| h.action.is_clean_or_gone())
        && report.worktree.action.is_clean_or_gone()
        && report.branch.action.is_clean_or_gone();

    if dry_run {
        if !report.has_live_machinery() {
            report.outcome = CleanupOverallOutcome::AlreadyClean;
            report.noop = true;
        } else {
            report.outcome = CleanupOverallOutcome::DryRun;
            report.noop = false;
        }
        return Ok(report);
    }

    if !mutated && all_clean_or_gone && previously_clean_for_dispatch {
        report.outcome = CleanupOverallOutcome::AlreadyClean;
        report.noop = true;
        return Ok(report);
    }

    report.outcome = if has_failure {
        if mutated {
            CleanupOverallOutcome::Partial
        } else {
            CleanupOverallOutcome::Failed
        }
    } else if has_live_skip {
        if mutated {
            CleanupOverallOutcome::Partial
        } else {
            CleanupOverallOutcome::SkippedLiveWorker
        }
    } else if has_preserved {
        CleanupOverallOutcome::Preserved
    } else {
        CleanupOverallOutcome::Cleaned
    };

    let unchanged_from_latest = !mutated
        && latest_cleanup
            .as_ref()
            .is_some_and(|prev| prev.fingerprint.as_ref() == Some(&report.outcome_fingerprint()));

    if unchanged_from_latest {
        report.record_suppressed = true;
    } else if let CleanupStore::Write(writer) = store {
        match writer
            .record_cleanup(&RecordCleanupInput {
                task_id: resolved_id,
                actor: actor.to_string(),
                report: report.clone(),
                now: None,
            })
            .await
        {
            Ok(Some(rec)) => {
                report.event_id = Some(rec.event_id);
                report.note_seq = rec.note_seq;
            }
            Ok(None) => {
                report.record_suppressed = true;
            }
            Err(err) => {
                report
                    .warnings
                    .push(format!("failed to record cleanup outcome in store: {err}"));
            }
        }
    }

    Ok(report)
}

/// Scans closed tasks that have recorded `task.dispatched` events and either
/// lists those with remaining live machinery (`dry_run = true`) or cleans them
/// under the exact same rails as single-task cleanup (`dry_run = false`).
#[allow(clippy::too_many_arguments)]
pub async fn execute_cleanup_sweep(
    store: CleanupStore<'_>,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    repo: Option<&str>,
    limit: Option<i64>,
    actor: &str,
    dry_run: bool,
    idle_grace_override: Option<Duration>,
) -> Result<CleanupSweepReport, CliError> {
    if let Some(lim) = limit {
        if lim < 0 {
            return Err(
                DomainError::InvalidInput("--limit must be non-negative".to_string()).into(),
            );
        }
    }
    let idle_grace = match idle_grace_override {
        Some(d) => d,
        None => cfg.cleanup_idle_grace()?,
    };

    // Guard live sweeps with a dedicated session-level Postgres advisory lock
    // so concurrent hourly timer and manual sweeps never race Herdr/git teardown.
    let sweep_lock = if !dry_run {
        if let CleanupStore::Write(writer) = &store {
            match writer.try_acquire_cleanup_sweep_lock().await? {
                Some(lock) => Some(lock),
                None => {
                    return Ok(CleanupSweepReport {
                        dry_run: false,
                        skipped_locked: true,
                        scanned_closed_tasks: 0,
                        candidates: 0,
                        cleaned: 0,
                        preserved: 0,
                        skipped_live_worker: 0,
                        failed: 0,
                        already_clean: 0,
                        tasks: Vec::new(),
                    });
                }
            }
        } else {
            None
        }
    } else {
        None
    };

    let result =
        execute_cleanup_sweep_body(store, cfg, herdr, repo, limit, actor, dry_run, idle_grace)
            .await;

    if let Some(lock) = sweep_lock {
        lock.release().await;
    }

    result
}

#[allow(clippy::too_many_arguments)]
async fn execute_cleanup_sweep_body(
    store: CleanupStore<'_>,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    repo: Option<&str>,
    limit: Option<i64>,
    actor: &str,
    dry_run: bool,
    idle_grace: Duration,
) -> Result<CleanupSweepReport, CliError> {
    let closed_tasks = store.list_closed_dispatched_tasks(repo, limit).await?;
    let active_dispatches = store.list_active_dispatches().await?;

    let mut sweep = CleanupSweepReport {
        dry_run,
        skipped_locked: false,
        scanned_closed_tasks: closed_tasks.len(),
        candidates: 0,
        cleaned: 0,
        preserved: 0,
        skipped_live_worker: 0,
        failed: 0,
        already_clean: 0,
        tasks: Vec::new(),
    };

    for ct in &closed_tasks {
        let store_ref = match &store {
            CleanupStore::Read(s) => CleanupStore::Read(s),
            CleanupStore::Write(w) => CleanupStore::Write(w),
        };
        let report = execute_cleanup_task(
            store_ref,
            cfg,
            herdr,
            &ct.task_id,
            actor,
            CleanupTrigger::Sweep,
            dry_run,
            Some(idle_grace),
            Some(&active_dispatches),
            Some(ct),
        )
        .await?;

        if dry_run {
            if !report.has_live_machinery() {
                sweep.already_clean += 1;
                continue;
            }
            sweep.candidates += 1;
            if report.has_failure() {
                sweep.failed += 1;
            } else if report
                .herdr
                .iter()
                .any(|h| h.action == HerdrCleanupAction::SkippedLiveWorker)
            {
                sweep.skipped_live_worker += 1;
            } else if report.worktree.action == WorktreeCleanupAction::Preserved
                || report.branch.action == BranchCleanupAction::Preserved
            {
                sweep.preserved += 1;
            }
            sweep.tasks.push(report);
            continue;
        }

        // Live sweep: omit tasks that were clean no-ops with nothing live.
        if report.noop
            || !report.has_live_machinery() && report.outcome == CleanupOverallOutcome::AlreadyClean
        {
            sweep.already_clean += 1;
            continue;
        }

        // For a task whose machinery was already gone on disk/Herdr on its very
        // first sweep pass (no mutations performed, everything AlreadyGone),
        // count it as already_clean while keeping its recorded cleanup event.
        let had_anything_live = report.has_live_machinery();
        if !had_anything_live {
            sweep.already_clean += 1;
            continue;
        }

        sweep.candidates += 1;
        match report.outcome {
            CleanupOverallOutcome::Cleaned => sweep.cleaned += 1,
            CleanupOverallOutcome::Preserved => sweep.preserved += 1,
            CleanupOverallOutcome::SkippedLiveWorker => sweep.skipped_live_worker += 1,
            CleanupOverallOutcome::Failed | CleanupOverallOutcome::Partial => {
                if report.has_failure() {
                    sweep.failed += 1;
                } else if report
                    .herdr
                    .iter()
                    .any(|h| h.action == HerdrCleanupAction::SkippedLiveWorker)
                {
                    sweep.skipped_live_worker += 1;
                } else {
                    sweep.preserved += 1;
                }
            }
            CleanupOverallOutcome::AlreadyClean
            | CleanupOverallOutcome::NoDispatch
            | CleanupOverallOutcome::DryRun => sweep.already_clean += 1,
        }
        sweep.tasks.push(report);
    }

    Ok(sweep)
}

// ---------------------------------------------------------------------------
// Herdr teardown evaluation (live-worker + shared-workspace rails)
// ---------------------------------------------------------------------------

struct HerdrEvalResult {
    outcomes: Vec<HerdrCleanupOutcome>,
    any_live_worker: bool,
    any_liveness_check_failed: bool,
}

#[derive(Debug)]
struct WorkspaceTargetGroup {
    workspace_id: String,
    pane_ids: Vec<String>,
    agent_names: Vec<String>,
}

enum GroupAgentTeardownCheck {
    /// At least one matching agent blocks teardown (either actively
    /// working/blocked/unknown, or idle/done within the closed-task grace window).
    Blocked {
        agent: AgentInfo,
        decision: WorkerTeardownDecision,
    },
    /// All matching agents are either absent, exited/stopped/failed/dead, or
    /// idle/done past the closed-task grace window.
    Eligible {
        /// Any idle/done agents whose grace window expired (`(label, status)`).
        expired_idle_agents: Vec<(String, String)>,
    },
}

async fn evaluate_herdr_cleanup(
    dispatches: &[DispatchRecord],
    other_active: &[&ActiveDispatch],
    herdr: &dyn HerdrBackend,
    closed_at: Option<SystemTime>,
    now: SystemTime,
    idle_grace: Duration,
    dry_run: bool,
) -> HerdrEvalResult {
    let groups = build_workspace_groups(dispatches);
    if groups.is_empty() {
        return HerdrEvalResult {
            outcomes: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::NotApplicable,
                workspace_id: None,
                pane_id: None,
                agent_name: None,
                live_agent_status: None,
                shared_workspace: false,
                reason: "dispatch recorded no Herdr workspace or pane".to_string(),
            }],
            any_live_worker: false,
            any_liveness_check_failed: false,
        };
    }

    let agents = match herdr.list_agents().await {
        Ok(list) => list,
        Err(err) => {
            let outcomes = groups
                .into_iter()
                .map(|g| HerdrCleanupOutcome {
                    action: HerdrCleanupAction::Failed,
                    workspace_id: non_empty_opt(&g.workspace_id),
                    pane_id: g.pane_ids.first().cloned(),
                    agent_name: g.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("herdr liveness check failed: {err}"),
                })
                .collect();
            return HerdrEvalResult {
                outcomes,
                any_live_worker: false,
                any_liveness_check_failed: true,
            };
        }
    };

    let mut outcomes = Vec::new();
    let mut any_live_worker = false;
    let mut any_liveness_check_failed = false;

    for group in groups {
        // 1. Live-worker + idle/done grace-window rail: inspect every matching
        //    agent in the group so an active worker/reviewer always blocks
        //    teardown even if a sibling agent is idle past grace.
        let expired_idle_note = match check_group_agent_teardown(
            &group, &agents, herdr, closed_at, now, idle_grace,
        )
        .await
        {
            Ok(GroupAgentTeardownCheck::Blocked { agent, decision }) => {
                any_live_worker = true;
                let agent_label = agent
                    .name
                    .as_deref()
                    .filter(|s| !s.trim().is_empty())
                    .or_else(|| group.agent_names.first().map(String::as_str))
                    .unwrap_or("worker");
                let pane_label = if agent.pane_id.trim().is_empty() {
                    group
                        .pane_ids
                        .first()
                        .map(String::as_str)
                        .unwrap_or("-")
                        .to_string()
                } else {
                    agent.pane_id.clone()
                };
                let ws_label = if agent.workspace_id.trim().is_empty() {
                    non_empty_opt(&group.workspace_id)
                } else {
                    Some(agent.workspace_id.clone())
                };
                let reason = match decision {
                        WorkerTeardownDecision::BlockedWithinGrace { remaining, grace } => {
                            let grace_str = format_grace_duration(grace);
                            match remaining {
                                Some(rem) => format!(
                                    "live worker {agent_label} (status={}) still attached in pane {pane_label}; waiting for {grace_str} idle grace window ({} remaining)",
                                    agent.agent_status,
                                    format_grace_duration(rem)
                                ),
                                None => format!(
                                    "live worker {agent_label} (status={}) still attached in pane {pane_label}; missing closed_at for {grace_str} idle grace window",
                                    agent.agent_status
                                ),
                            }
                        }
                        _ => format!(
                            "live worker {agent_label} (status={}) still attached in pane {pane_label}; skipping teardown",
                            agent.agent_status
                        ),
                    };
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::SkippedLiveWorker,
                    workspace_id: ws_label,
                    pane_id: Some(pane_label),
                    agent_name: Some(agent_label.to_string()),
                    live_agent_status: Some(agent.agent_status),
                    shared_workspace: false,
                    reason,
                });
                continue;
            }
            Ok(GroupAgentTeardownCheck::Eligible {
                expired_idle_agents,
            }) => format_expired_idle_note(&expired_idle_agents, idle_grace),
            Err(err) => {
                any_liveness_check_failed = true;
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::Failed,
                    workspace_id: non_empty_opt(&group.workspace_id),
                    pane_id: group.pane_ids.first().cloned(),
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("herdr agent.get liveness check failed: {err}"),
                });
                continue;
            }
        };

        // Degenerate dispatch with pane_id only (no workspace_id).
        if group.workspace_id.is_empty() {
            for pane_id in &group.pane_ids {
                let mut outcome = close_single_pane_target(
                    None,
                    pane_id,
                    group.agent_names.first().map(String::as_str),
                    false,
                    other_active,
                    herdr,
                    dry_run,
                )
                .await;
                append_reason_note(&mut outcome, expired_idle_note.as_deref());
                outcomes.push(outcome);
            }
            continue;
        }

        // 2. Determine whether the workspace still exists and whether it is
        //    exclusive to this task or shared with other panes/tasks.
        let ws_id = &group.workspace_id;
        let pane_set: BTreeSet<&str> = group.pane_ids.iter().map(String::as_str).collect();
        let name_set: BTreeSet<&str> = group.agent_names.iter().map(String::as_str).collect();

        let ws_panes = match herdr.list_workspace_panes(ws_id).await {
            Ok(None) => {
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::AlreadyGone,
                    workspace_id: Some(ws_id.clone()),
                    pane_id: group.pane_ids.first().cloned(),
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("workspace {ws_id} already gone"),
                });
                continue;
            }
            Ok(Some(panes)) => Some(panes),
            Err(HerdrError::Rpc { ref code, .. })
                if code == "unknown_method" || code == "method_not_found" =>
            {
                None
            }
            Err(err) => {
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::Failed,
                    workspace_id: Some(ws_id.clone()),
                    pane_id: group.pane_ids.first().cloned(),
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("failed to inspect panes in workspace {ws_id}: {err}"),
                });
                continue;
            }
        };

        let (ws_info, ws_confirmed_missing) = match herdr.get_workspace(ws_id).await {
            Ok(Some(info)) => (Some(info), false),
            Ok(None) => (None, true),
            Err(HerdrError::Rpc { ref code, .. })
                if code == "unknown_method" || code == "method_not_found" =>
            {
                (None, false)
            }
            Err(err) => {
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::Failed,
                    workspace_id: Some(ws_id.clone()),
                    pane_id: group.pane_ids.first().cloned(),
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("failed to inspect workspace {ws_id}: {err}"),
                });
                continue;
            }
        };

        // If `workspace.get` confirmed the workspace does not exist and
        // `pane.list` did not report live panes for it, treat as AlreadyGone.
        if ws_confirmed_missing && ws_panes.as_ref().is_none_or(Vec::is_empty) {
            outcomes.push(HerdrCleanupOutcome {
                action: HerdrCleanupAction::AlreadyGone,
                workspace_id: Some(ws_id.clone()),
                pane_id: group.pane_ids.first().cloned(),
                agent_name: group.agent_names.first().cloned(),
                live_agent_status: None,
                shared_workspace: false,
                reason: format!("workspace {ws_id} already gone"),
            });
            continue;
        }

        let mut shared_reasons: Vec<String> = Vec::new();
        if let Some(other_task) = other_active
            .iter()
            .find(|a| a.dispatch.workspace_id == *ws_id)
        {
            shared_reasons.push(format!(
                "active task {} is dispatched in workspace {ws_id}",
                other_task.task_id
            ));
        }

        if let Some(ref panes) = ws_panes {
            let foreign_panes: Vec<&str> = panes
                .iter()
                .map(|p| p.pane_id.as_str())
                .filter(|pid| !pane_set.contains(pid))
                .collect();
            if !foreign_panes.is_empty() {
                shared_reasons.push(format!(
                    "workspace {ws_id} hosts other pane(s): {}",
                    foreign_panes.join(", ")
                ));
            }
        }

        let foreign_live_agents: Vec<String> = agents
            .iter()
            .filter(|a| {
                a.workspace_id == *ws_id
                    && !pane_set.contains(a.pane_id.as_str())
                    && is_live_worker_status(&a.agent_status)
            })
            .map(|a| {
                a.name
                    .clone()
                    .filter(|s| !s.is_empty())
                    .unwrap_or_else(|| a.pane_id.clone())
            })
            .collect();
        if !foreign_live_agents.is_empty() {
            shared_reasons.push(format!(
                "workspace {ws_id} has other live agent(s): {}",
                foreign_live_agents.join(", ")
            ));
        }

        if let Some(ref ws) = ws_info {
            let expected_max = group.pane_ids.len().max(1);
            if ws.pane_count > expected_max && ws_panes.as_ref().is_none_or(Vec::is_empty) {
                shared_reasons.push(format!(
                    "workspace {ws_id} reports {} panes (more than this task's {expected_max})",
                    ws.pane_count
                ));
            }
            if let Some(ref wt) = ws.worktree {
                if !wt.is_linked_worktree
                    && !ws.label.trim().is_empty()
                    && !name_set.contains(ws.label.trim())
                {
                    shared_reasons.push(format!(
                        "workspace {ws_id} ({}) is attached to a non-linked main repository checkout",
                        ws.label
                    ));
                }
            }
        }

        let is_shared = !shared_reasons.is_empty();

        if is_shared {
            let shared_note = shared_reasons.join("; ");
            if group.pane_ids.is_empty() {
                outcomes.push(HerdrCleanupOutcome {
                    action: HerdrCleanupAction::SkippedSharedTarget,
                    workspace_id: Some(ws_id.clone()),
                    pane_id: None,
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: true,
                    reason: format!(
                        "workspace {ws_id} is shared ({shared_note}) and no specific pane_id was recorded; left workspace open"
                    ),
                });
                continue;
            }

            for pane_id in &group.pane_ids {
                // If pane.list returned the live panes of the workspace and this
                // task's pane is not among them, it's already gone.
                if let Some(ref panes) = ws_panes {
                    if !panes.is_empty() && !panes.iter().any(|p| p.pane_id == *pane_id) {
                        outcomes.push(HerdrCleanupOutcome {
                            action: HerdrCleanupAction::AlreadyGone,
                            workspace_id: Some(ws_id.clone()),
                            pane_id: Some(pane_id.clone()),
                            agent_name: group.agent_names.first().cloned(),
                            live_agent_status: None,
                            shared_workspace: true,
                            reason: format!(
                                "pane {pane_id} already gone in shared workspace {ws_id}"
                            ),
                        });
                        continue;
                    }
                }

                let mut outcome = close_single_pane_target(
                    Some(ws_id.as_str()),
                    pane_id,
                    group.agent_names.first().map(String::as_str),
                    true,
                    other_active,
                    herdr,
                    dry_run,
                )
                .await;
                if matches!(
                    outcome.action,
                    HerdrCleanupAction::PaneClosed | HerdrCleanupAction::WouldClosePane
                ) {
                    outcome.reason = format!("{} ({shared_note})", outcome.reason);
                    append_reason_note(&mut outcome, expired_idle_note.as_deref());
                }
                outcomes.push(outcome);
            }
            continue;
        }

        // Exclusive workspace: close the whole workspace (ending its panes & session).
        if dry_run {
            let mut outcome = HerdrCleanupOutcome {
                action: HerdrCleanupAction::WouldCloseWorkspace,
                workspace_id: Some(ws_id.clone()),
                pane_id: group.pane_ids.first().cloned(),
                agent_name: group.agent_names.first().cloned(),
                live_agent_status: None,
                shared_workspace: false,
                reason: format!("would close exclusive workspace {ws_id}"),
            };
            append_reason_note(&mut outcome, expired_idle_note.as_deref());
            outcomes.push(outcome);
            continue;
        }

        match herdr.close_workspace(ws_id).await {
            Ok(true) => {
                let mut outcome = HerdrCleanupOutcome {
                    action: HerdrCleanupAction::WorkspaceClosed,
                    workspace_id: Some(ws_id.clone()),
                    pane_id: group.pane_ids.first().cloned(),
                    agent_name: group.agent_names.first().cloned(),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: format!("closed workspace {ws_id}"),
                };
                append_reason_note(&mut outcome, expired_idle_note.as_deref());
                outcomes.push(outcome);
            }
            Ok(false) => outcomes.push(HerdrCleanupOutcome {
                action: HerdrCleanupAction::AlreadyGone,
                workspace_id: Some(ws_id.clone()),
                pane_id: group.pane_ids.first().cloned(),
                agent_name: group.agent_names.first().cloned(),
                live_agent_status: None,
                shared_workspace: false,
                reason: format!("workspace {ws_id} already gone"),
            }),
            Err(err) => outcomes.push(HerdrCleanupOutcome {
                action: HerdrCleanupAction::Failed,
                workspace_id: Some(ws_id.clone()),
                pane_id: group.pane_ids.first().cloned(),
                agent_name: group.agent_names.first().cloned(),
                live_agent_status: None,
                shared_workspace: false,
                reason: format!("failed to close workspace {ws_id}: {err}"),
            }),
        }
    }

    HerdrEvalResult {
        outcomes,
        any_live_worker,
        any_liveness_check_failed,
    }
}

fn append_reason_note(outcome: &mut HerdrCleanupOutcome, note: Option<&str>) {
    if let Some(extra) = note.filter(|s| !s.is_empty()) {
        if matches!(
            outcome.action,
            HerdrCleanupAction::WorkspaceClosed
                | HerdrCleanupAction::PaneClosed
                | HerdrCleanupAction::WouldCloseWorkspace
                | HerdrCleanupAction::WouldClosePane
        ) {
            outcome.reason = format!("{} ({extra})", outcome.reason);
        }
    }
}

fn format_expired_idle_note(expired: &[(String, String)], idle_grace: Duration) -> Option<String> {
    if expired.is_empty() {
        return None;
    }
    let grace_str = format_grace_duration(idle_grace);
    let summary: Vec<String> = expired
        .iter()
        .map(|(label, status)| format!("{status} agent {label}"))
        .collect();
    Some(format!(
        "{} past {grace_str} grace window",
        summary.join(", ")
    ))
}

async fn check_group_agent_teardown(
    group: &WorkspaceTargetGroup,
    agents: &[AgentInfo],
    herdr: &dyn HerdrBackend,
    closed_at: Option<SystemTime>,
    now: SystemTime,
    idle_grace: Duration,
) -> Result<GroupAgentTeardownCheck, HerdrError> {
    let pane_set: BTreeSet<&str> = group.pane_ids.iter().map(String::as_str).collect();
    let name_set: BTreeSet<&str> = group.agent_names.iter().map(String::as_str).collect();

    let mut matched: Vec<AgentInfo> = Vec::new();
    let mut seen_keys: BTreeSet<(String, String)> = BTreeSet::new();

    let mut push_unique = |a: AgentInfo| {
        let key = (
            a.pane_id.trim().to_string(),
            a.name.as_deref().unwrap_or("").trim().to_string(),
        );
        if seen_keys.insert(key) {
            matched.push(a);
        }
    };

    for a in agents {
        let name_match = a
            .name
            .as_deref()
            .map(str::trim)
            .is_some_and(|n| !n.is_empty() && name_set.contains(n));
        let pane_match = !a.pane_id.trim().is_empty()
            && pane_set.contains(a.pane_id.as_str())
            && a.agent.is_some();
        if name_match || pane_match {
            push_unique(a.clone());
        }
    }

    // Secondary targeted check via `agent.get` in case a backend reports an
    // agent only on direct lookup.
    for target in group.agent_names.iter().chain(group.pane_ids.iter()) {
        if target.trim().is_empty() {
            continue;
        }
        if let Some(agent) = herdr.get_agent(target).await? {
            push_unique(agent);
        }
    }

    let mut grace_blocker: Option<(AgentInfo, WorkerTeardownDecision)> = None;
    let mut expired_idle_agents: Vec<(String, String)> = Vec::new();

    for agent in matched {
        let decision =
            evaluate_cleanup_worker_teardown(&agent.agent_status, closed_at, now, idle_grace);
        match decision {
            WorkerTeardownDecision::BlockedActive => {
                return Ok(GroupAgentTeardownCheck::Blocked { agent, decision });
            }
            WorkerTeardownDecision::BlockedWithinGrace { .. } => {
                if grace_blocker.is_none() {
                    grace_blocker = Some((agent, decision));
                }
            }
            WorkerTeardownDecision::EligibleIdleGraceExpired { .. } => {
                let label = agent
                    .name
                    .as_deref()
                    .filter(|s| !s.trim().is_empty())
                    .or_else(|| {
                        (!agent.pane_id.trim().is_empty()).then_some(agent.pane_id.as_str())
                    })
                    .unwrap_or("worker")
                    .to_string();
                expired_idle_agents.push((label, agent.agent_status.trim().to_ascii_lowercase()));
            }
            WorkerTeardownDecision::EligibleExited => {}
        }
    }

    if let Some((agent, decision)) = grace_blocker {
        return Ok(GroupAgentTeardownCheck::Blocked { agent, decision });
    }

    Ok(GroupAgentTeardownCheck::Eligible {
        expired_idle_agents,
    })
}

async fn close_single_pane_target(
    workspace_id: Option<&str>,
    pane_id: &str,
    agent_name: Option<&str>,
    shared_workspace: bool,
    other_active: &[&ActiveDispatch],
    herdr: &dyn HerdrBackend,
    dry_run: bool,
) -> HerdrCleanupOutcome {
    if let Some(other) = other_active.iter().find(|a| a.dispatch.pane_id == pane_id) {
        return HerdrCleanupOutcome {
            action: HerdrCleanupAction::SkippedSharedTarget,
            workspace_id: workspace_id.map(ToString::to_string),
            pane_id: Some(pane_id.to_string()),
            agent_name: agent_name.map(ToString::to_string),
            live_agent_status: None,
            shared_workspace,
            reason: format!(
                "pane {pane_id} is bound to active task {}; skipping pane close",
                other.task_id
            ),
        };
    }

    if dry_run {
        return HerdrCleanupOutcome {
            action: HerdrCleanupAction::WouldClosePane,
            workspace_id: workspace_id.map(ToString::to_string),
            pane_id: Some(pane_id.to_string()),
            agent_name: agent_name.map(ToString::to_string),
            live_agent_status: None,
            shared_workspace,
            reason: format!("would close only pane {pane_id} (leaving workspace open)"),
        };
    }

    match herdr.close_pane(pane_id).await {
        Ok(true) => HerdrCleanupOutcome {
            action: HerdrCleanupAction::PaneClosed,
            workspace_id: workspace_id.map(ToString::to_string),
            pane_id: Some(pane_id.to_string()),
            agent_name: agent_name.map(ToString::to_string),
            live_agent_status: None,
            shared_workspace,
            reason: format!("closed pane {pane_id} (left workspace open)"),
        },
        Ok(false) => HerdrCleanupOutcome {
            action: HerdrCleanupAction::AlreadyGone,
            workspace_id: workspace_id.map(ToString::to_string),
            pane_id: Some(pane_id.to_string()),
            agent_name: agent_name.map(ToString::to_string),
            live_agent_status: None,
            shared_workspace,
            reason: format!("pane {pane_id} already gone"),
        },
        Err(err) => HerdrCleanupOutcome {
            action: HerdrCleanupAction::Failed,
            workspace_id: workspace_id.map(ToString::to_string),
            pane_id: Some(pane_id.to_string()),
            agent_name: agent_name.map(ToString::to_string),
            live_agent_status: None,
            shared_workspace,
            reason: format!("failed to close pane {pane_id}: {err}"),
        },
    }
}

fn build_workspace_groups(dispatches: &[DispatchRecord]) -> Vec<WorkspaceTargetGroup> {
    let mut groups: Vec<WorkspaceTargetGroup> = Vec::new();
    for d in dispatches {
        let ws = d.workspace_id.trim().to_string();
        let pane = d.pane_id.trim().to_string();
        let name = d.agent_name.trim().to_string();
        if ws.is_empty() && pane.is_empty() {
            continue;
        }
        if let Some(existing) = groups.iter_mut().find(|g| g.workspace_id == ws) {
            if !pane.is_empty() && !existing.pane_ids.contains(&pane) {
                existing.pane_ids.push(pane);
            }
            if !name.is_empty() && !existing.agent_names.contains(&name) {
                existing.agent_names.push(name);
            }
        } else {
            groups.push(WorkspaceTargetGroup {
                workspace_id: ws,
                pane_ids: if pane.is_empty() {
                    Vec::new()
                } else {
                    vec![pane]
                },
                agent_names: if name.is_empty() {
                    Vec::new()
                } else {
                    vec![name]
                },
            });
        }
    }
    groups
}

// ---------------------------------------------------------------------------
// Git worktree & branch evaluation (dirty/unmerged rail)
// ---------------------------------------------------------------------------

async fn evaluate_worktree_and_branch_cleanup(
    dispatches: &[DispatchRecord],
    other_active: &[&ActiveDispatch],
    repo_path_hint: Option<&Path>,
    base_branch: &str,
    any_live_worker: bool,
    any_liveness_check_failed: bool,
    dry_run: bool,
) -> (WorktreeCleanupOutcome, BranchCleanupOutcome) {
    let primary_dispatch = dispatches
        .iter()
        .find(|d| d.mode == DispatchMode::Work && !d.worktree_path.trim().is_empty())
        .or_else(|| {
            dispatches
                .iter()
                .find(|d| !d.worktree_path.trim().is_empty())
        });

    let Some(wt_dispatch) = primary_dispatch else {
        return (
            WorktreeCleanupOutcome::not_applicable("no worktree recorded on dispatch"),
            BranchCleanupOutcome::not_applicable("no worktree or branch recorded"),
        );
    };

    let wt_path_str = wt_dispatch.worktree_path.trim().to_string();
    let wt_path = PathBuf::from(&wt_path_str);

    let mut candidate_branches: Vec<String> = Vec::new();
    for d in dispatches {
        let b = d.branch.trim();
        if !b.is_empty() && b != "HEAD" && !candidate_branches.iter().any(|x| x == b) {
            candidate_branches.push(b.to_string());
        }
    }
    let primary_branch = candidate_branches.first().cloned();

    // Live-worker rail: worktree is evaluated ONLY once no live agent is attached.
    if any_live_worker {
        return (
            WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::SkippedLiveWorker,
                path: Some(wt_path_str),
                preserve_reason: None,
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: "live worker still attached; worktree evaluation deferred".to_string(),
            },
            BranchCleanupOutcome {
                action: BranchCleanupAction::SkippedLiveWorker,
                branch: primary_branch,
                deleted_branches: Vec::new(),
                preserved_branches: Vec::new(),
                reason: "live worker still attached; branch evaluation deferred".to_string(),
            },
        );
    }

    // Fail-safe rail: if Herdr liveness could not be verified, do not remove
    // the worktree out from under a potentially live worker.
    if any_liveness_check_failed {
        return (
            WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::SkippedHerdrUnverified,
                path: Some(wt_path_str),
                preserve_reason: None,
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: "Herdr liveness check failed; worktree left untouched until liveness can be verified".to_string(),
            },
            BranchCleanupOutcome {
                action: BranchCleanupAction::SkippedHerdrUnverified,
                branch: primary_branch,
                deleted_branches: Vec::new(),
                preserved_branches: Vec::new(),
                reason: "Herdr liveness check failed; branch left untouched".to_string(),
            },
        );
    }

    // Never remove a worktree that another active (non-closed) task shares.
    let wt_canon = canonical_or_clean_path(&wt_path);
    if let Some(other) = other_active.iter().find(|a| {
        !a.dispatch.worktree_path.trim().is_empty()
            && canonical_or_clean_path(Path::new(a.dispatch.worktree_path.trim())) == wt_canon
    }) {
        let reason = format!(
            "preserved at {wt_path_str}: worktree is bound to active task {}",
            other.task_id
        );
        return (
            WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::Preserved,
                path: Some(wt_path_str),
                preserve_reason: Some(WorktreePreserveReason::SharedWithActiveTask),
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: reason.clone(),
            },
            BranchCleanupOutcome {
                action: BranchCleanupAction::Preserved,
                branch: primary_branch,
                deleted_branches: Vec::new(),
                preserved_branches: candidate_branches,
                reason,
            },
        );
    }

    let inspection = match inspect_worktree_for_cleanup_async(
        wt_path.clone(),
        repo_path_hint.map(Path::to_path_buf),
        base_branch.to_string(),
    )
    .await
    {
        Ok(ins) => ins,
        Err(err) => {
            return (
                WorktreeCleanupOutcome {
                    action: WorktreeCleanupAction::Failed,
                    path: Some(wt_path_str),
                    preserve_reason: None,
                    dirty: false,
                    unmerged: false,
                    checked_out_branch: None,
                    main_ref: None,
                    reason: format!("git worktree inspection failed: {err}"),
                },
                BranchCleanupOutcome {
                    action: BranchCleanupAction::Preserved,
                    branch: primary_branch,
                    deleted_branches: Vec::new(),
                    preserved_branches: candidate_branches,
                    reason: "worktree inspection failed; branch preserved".to_string(),
                },
            );
        }
    };

    match inspection {
        WorktreeInspection::CleanMerged {
            repo_root,
            toplevel,
            checked_out_branch,
            main_ref,
            ..
        } => {
            // Put the actually checked-out branch first so it is included even
            // when a worker created a `tj/...` branch different from the initial
            // dispatch branch.
            if let Some(ref b) = checked_out_branch {
                if !b.is_empty() && !candidate_branches.iter().any(|x| x == b) {
                    candidate_branches.insert(0, b.clone());
                }
            }

            if dry_run {
                let wt_out = WorktreeCleanupOutcome {
                    action: WorktreeCleanupAction::WouldRemove,
                    path: Some(wt_path_str),
                    preserve_reason: None,
                    dirty: false,
                    unmerged: false,
                    checked_out_branch: checked_out_branch.clone(),
                    main_ref: Some(main_ref.clone()),
                    reason: format!("clean and merged into {main_ref}; would remove"),
                };
                let br_out = evaluate_branches_dry_run(
                    &repo_root,
                    &candidate_branches,
                    base_branch,
                    Some(&toplevel),
                )
                .await;
                return (wt_out, br_out);
            }

            match remove_clean_merged_worktree_async(repo_root.clone(), toplevel.clone()).await {
                Ok(removed) => {
                    let wt_out = WorktreeCleanupOutcome {
                        action: if removed {
                            WorktreeCleanupAction::Removed
                        } else {
                            WorktreeCleanupAction::AlreadyGone
                        },
                        path: Some(wt_path_str),
                        preserve_reason: None,
                        dirty: false,
                        unmerged: false,
                        checked_out_branch,
                        main_ref: Some(main_ref.clone()),
                        reason: if removed {
                            format!("removed clean worktree merged into {main_ref}")
                        } else {
                            "worktree already gone".to_string()
                        },
                    };
                    let br_out =
                        delete_candidate_branches(&repo_root, &candidate_branches, base_branch)
                            .await;
                    (wt_out, br_out)
                }
                Err(err) => (
                    WorktreeCleanupOutcome {
                        action: WorktreeCleanupAction::Failed,
                        path: Some(wt_path_str),
                        preserve_reason: None,
                        dirty: false,
                        unmerged: false,
                        checked_out_branch,
                        main_ref: Some(main_ref),
                        reason: format!("git worktree remove failed: {err}"),
                    },
                    BranchCleanupOutcome {
                        action: BranchCleanupAction::Preserved,
                        branch: candidate_branches.first().cloned(),
                        deleted_branches: Vec::new(),
                        preserved_branches: candidate_branches,
                        reason: "worktree removal failed; branch preserved".to_string(),
                    },
                ),
            }
        }
        WorktreeInspection::Preserve {
            reason: preserve_reason,
            detail,
            checked_out_branch,
            main_ref,
            dirty,
            unmerged,
            ..
        } => {
            if preserve_reason == WorktreePreserveReason::NotGitWorktree
                && wt_dispatch.mode == DispatchMode::Verify
                && candidate_branches.is_empty()
            {
                return (
                    WorktreeCleanupOutcome::not_applicable(format!(
                        "verify working directory {wt_path_str} is not a git worktree"
                    )),
                    BranchCleanupOutcome::not_applicable("no task branch recorded"),
                );
            }

            if let Some(ref b) = checked_out_branch {
                if !b.is_empty() && !candidate_branches.iter().any(|x| x == b) {
                    candidate_branches.insert(0, b.clone());
                }
            }

            let wt_reason = format!("preserved at {wt_path_str}: {detail}");
            let br_reason = format!(
                "worktree preserved ({}); branch not deleted",
                preserve_reason.as_str()
            );
            (
                WorktreeCleanupOutcome {
                    action: WorktreeCleanupAction::Preserved,
                    path: Some(wt_path_str),
                    preserve_reason: Some(preserve_reason),
                    dirty,
                    unmerged,
                    checked_out_branch,
                    main_ref,
                    reason: wt_reason,
                },
                BranchCleanupOutcome {
                    action: BranchCleanupAction::Preserved,
                    branch: candidate_branches.first().cloned(),
                    deleted_branches: Vec::new(),
                    preserved_branches: candidate_branches,
                    reason: br_reason,
                },
            )
        }
        WorktreeInspection::AlreadyGone {
            repo_root,
            prunable,
        } => {
            let mut pruned = false;
            if prunable && !dry_run {
                if let Some(ref rr) = repo_root {
                    if prune_worktrees_async(rr.clone()).await.is_ok() {
                        pruned = true;
                    }
                }
            }

            let wt_out = WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::AlreadyGone,
                path: Some(wt_path_str),
                preserve_reason: None,
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: if pruned {
                    "worktree already gone (pruned stale git worktree metadata)".to_string()
                } else {
                    "worktree already gone".to_string()
                },
            };

            let br_out = if candidate_branches.is_empty() {
                BranchCleanupOutcome::not_applicable("no task branch recorded")
            } else if let Some(ref rr) = repo_root {
                if dry_run {
                    evaluate_branches_dry_run(rr, &candidate_branches, base_branch, None).await
                } else {
                    delete_candidate_branches(rr, &candidate_branches, base_branch).await
                }
            } else {
                BranchCleanupOutcome {
                    action: BranchCleanupAction::AlreadyGone,
                    branch: primary_branch,
                    deleted_branches: Vec::new(),
                    preserved_branches: Vec::new(),
                    reason: "worktree already gone and repository path unavailable".to_string(),
                }
            };

            (wt_out, br_out)
        }
    }
}

async fn evaluate_branches_dry_run(
    repo_root: &Path,
    branches: &[String],
    base_branch: &str,
    ignoring_worktree: Option<&Path>,
) -> BranchCleanupOutcome {
    if branches.is_empty() {
        return BranchCleanupOutcome::not_applicable("no task branch recorded");
    }

    let mut would_delete = Vec::new();
    let mut preserved = Vec::new();
    let mut reasons = Vec::new();
    let mut had_failure = false;

    for branch in branches {
        match inspect_branch_for_deletion_async(
            repo_root.to_path_buf(),
            branch.clone(),
            base_branch.to_string(),
            ignoring_worktree.map(Path::to_path_buf),
        )
        .await
        {
            Ok(BranchMergeStatus::Merged { main_ref, .. }) => {
                would_delete.push(branch.clone());
                reasons.push(format!("{branch} merged into {main_ref}"));
            }
            Ok(BranchMergeStatus::NotFound) => {}
            Ok(BranchMergeStatus::Protected { reason }) => {
                preserved.push(branch.clone());
                reasons.push(reason);
            }
            Ok(BranchMergeStatus::CheckedOutElsewhere { worktree_path }) => {
                preserved.push(branch.clone());
                reasons.push(format!(
                    "{branch} checked out at {}",
                    worktree_path.display()
                ));
            }
            Ok(BranchMergeStatus::Unmerged {
                ahead_count,
                main_ref,
            }) => {
                preserved.push(branch.clone());
                reasons.push(format!(
                    "{branch} has {ahead_count} unmerged commit(s) vs {main_ref}"
                ));
            }
            Ok(BranchMergeStatus::MainRefUnavailable { detail }) => {
                preserved.push(branch.clone());
                reasons.push(detail);
            }
            Err(err) => {
                had_failure = true;
                reasons.push(format!("branch {branch} check failed: {err}"));
            }
        }
    }

    let action = if had_failure {
        BranchCleanupAction::Failed
    } else if !would_delete.is_empty() {
        BranchCleanupAction::WouldDelete
    } else if !preserved.is_empty() {
        BranchCleanupAction::Preserved
    } else {
        BranchCleanupAction::AlreadyGone
    };

    BranchCleanupOutcome {
        action,
        branch: branches.first().cloned(),
        deleted_branches: would_delete,
        preserved_branches: preserved,
        reason: if reasons.is_empty() {
            "branch already gone".to_string()
        } else {
            reasons.join("; ")
        },
    }
}

async fn delete_candidate_branches(
    repo_root: &Path,
    branches: &[String],
    base_branch: &str,
) -> BranchCleanupOutcome {
    if branches.is_empty() {
        return BranchCleanupOutcome::not_applicable("no task branch recorded");
    }

    let mut deleted = Vec::new();
    let mut preserved = Vec::new();
    let mut reasons = Vec::new();
    let mut had_failure = false;

    for branch in branches {
        match delete_merged_branch_async(
            repo_root.to_path_buf(),
            branch.clone(),
            base_branch.to_string(),
        )
        .await
        {
            Ok(BranchDeleteOutcome::Deleted { main_ref }) => {
                deleted.push(branch.clone());
                reasons.push(format!("deleted {branch} (merged into {main_ref})"));
            }
            Ok(BranchDeleteOutcome::AlreadyGone) => {}
            Ok(BranchDeleteOutcome::Preserved { reason }) => {
                preserved.push(branch.clone());
                reasons.push(reason);
            }
            Err(err) => {
                had_failure = true;
                preserved.push(branch.clone());
                reasons.push(format!("failed to delete branch {branch}: {err}"));
            }
        }
    }

    let action = if had_failure {
        BranchCleanupAction::Failed
    } else if !preserved.is_empty() && deleted.is_empty() {
        BranchCleanupAction::Preserved
    } else if !deleted.is_empty() {
        // If one branch (e.g. checked-out branch) was deleted and another
        // distinct branch had unmerged commits, preserve wins as the conservative
        // status so the caller notices an unmerged branch remains.
        if !preserved.is_empty() {
            BranchCleanupAction::Preserved
        } else {
            BranchCleanupAction::Deleted
        }
    } else {
        BranchCleanupAction::AlreadyGone
    };

    BranchCleanupOutcome {
        action,
        branch: branches.first().cloned(),
        deleted_branches: deleted,
        preserved_branches: preserved,
        reason: if reasons.is_empty() {
            "branch already gone".to_string()
        } else {
            reasons.join("; ")
        },
    }
}

fn failed_post_close_report(task_id: &str, msg: String) -> TaskCleanupReport {
    TaskCleanupReport {
        task_id: task_id.to_string(),
        task_title: None,
        trigger: CleanupTrigger::PostClose,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Failed,
        dispatch_event_id: None,
        dispatches_evaluated: 0,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::Failed,
            workspace_id: None,
            pane_id: None,
            agent_name: None,
            live_agent_status: None,
            shared_workspace: false,
            reason: msg.clone(),
        }],
        worktree: WorktreeCleanupOutcome::not_applicable(
            "skipped after cleanup initialization failure",
        ),
        branch: BranchCleanupOutcome::not_applicable(
            "skipped after cleanup initialization failure",
        ),
        event_id: None,
        note_seq: None,
        warnings: vec![msg],
    }
}

fn non_empty_opt(s: &str) -> Option<String> {
    let trimmed = s.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.to_string())
    }
}

#[cfg(test)]
mod tests {
    use std::fs;
    use std::process::Command;
    use std::sync::{Arc, Mutex};
    use std::time::{SystemTime, UNIX_EPOCH};

    use qm_herdr::{
        prepare_task_worktree, BoxFuture, OpenPaneRequest, OpenedPane, PaneInfo, RunningAgent,
        StartAgentRequest, StartedAgent, WorkspaceInfo, WorkspaceWorktreeInfo,
    };

    use super::*;

    #[derive(Default)]
    struct FakeHerdrState {
        agents: Vec<AgentInfo>,
        workspaces: Vec<WorkspaceInfo>,
        panes: Vec<PaneInfo>,
        closed_workspaces: Vec<String>,
        closed_panes: Vec<String>,
        fail_list_agents: Option<String>,
        fail_close_workspace: Option<String>,
    }

    #[derive(Clone, Default)]
    struct FakeHerdr {
        state: Arc<Mutex<FakeHerdrState>>,
    }

    impl FakeHerdr {
        fn new(state: FakeHerdrState) -> Self {
            Self {
                state: Arc::new(Mutex::new(state)),
            }
        }
    }

    impl HerdrBackend for FakeHerdr {
        fn find_running_agent<'a>(
            &'a self,
            _agent_name: &'a str,
            _recorded_pane_id: Option<&'a str>,
        ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
            Box::pin(async { Ok(None) })
        }

        fn open_or_reuse_pane<'a>(
            &'a self,
            _req: &'a OpenPaneRequest,
        ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
            Box::pin(async { Err(HerdrError::Protocol("unused".to_string())) })
        }

        fn start_agent<'a>(
            &'a self,
            _req: &'a StartAgentRequest,
        ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
            Box::pin(async { Err(HerdrError::Protocol("unused".to_string())) })
        }

        fn prompt_agent<'a>(
            &'a self,
            _target: &'a str,
            _text: &'a str,
        ) -> BoxFuture<'a, Result<(), HerdrError>> {
            Box::pin(async { Ok(()) })
        }

        fn focus_dispatch<'a>(
            &'a self,
            _workspace_id: &'a str,
            _pane_id: &'a str,
            _agent_name: &'a str,
        ) -> BoxFuture<'a, Result<String, HerdrError>> {
            Box::pin(async { Ok("ok".to_string()) })
        }

        fn list_agents<'a>(&'a self) -> BoxFuture<'a, Result<Vec<AgentInfo>, HerdrError>> {
            Box::pin(async move {
                let g = self.state.lock().unwrap();
                if let Some(ref msg) = g.fail_list_agents {
                    return Err(HerdrError::SocketNotFound(PathBuf::from(msg)));
                }
                Ok(g.agents.clone())
            })
        }

        fn get_agent<'a>(
            &'a self,
            target: &'a str,
        ) -> BoxFuture<'a, Result<Option<AgentInfo>, HerdrError>> {
            Box::pin(async move {
                let g = self.state.lock().unwrap();
                if let Some(ref msg) = g.fail_list_agents {
                    return Err(HerdrError::SocketNotFound(PathBuf::from(msg)));
                }
                Ok(g.agents
                    .iter()
                    .find(|a| a.name.as_deref() == Some(target) || a.pane_id == target)
                    .cloned())
            })
        }

        fn get_workspace<'a>(
            &'a self,
            workspace_id: &'a str,
        ) -> BoxFuture<'a, Result<Option<WorkspaceInfo>, HerdrError>> {
            Box::pin(async move {
                let g = self.state.lock().unwrap();
                Ok(g.workspaces
                    .iter()
                    .find(|w| w.workspace_id == workspace_id)
                    .cloned())
            })
        }

        fn list_workspace_panes<'a>(
            &'a self,
            workspace_id: &'a str,
        ) -> BoxFuture<'a, Result<Option<Vec<PaneInfo>>, HerdrError>> {
            Box::pin(async move {
                let g = self.state.lock().unwrap();
                if !g.workspaces.iter().any(|w| w.workspace_id == workspace_id) {
                    return Ok(None);
                }
                Ok(Some(
                    g.panes
                        .iter()
                        .filter(|p| p.workspace_id == workspace_id)
                        .cloned()
                        .collect(),
                ))
            })
        }

        fn close_workspace<'a>(
            &'a self,
            workspace_id: &'a str,
        ) -> BoxFuture<'a, Result<bool, HerdrError>> {
            Box::pin(async move {
                let mut g = self.state.lock().unwrap();
                if let Some(ref msg) = g.fail_close_workspace {
                    return Err(HerdrError::Rpc {
                        method: "workspace.close".to_string(),
                        code: "internal".to_string(),
                        message: msg.clone(),
                    });
                }
                let before = g.workspaces.len();
                g.workspaces.retain(|w| w.workspace_id != workspace_id);
                if g.workspaces.len() == before {
                    return Ok(false);
                }
                g.panes.retain(|p| p.workspace_id != workspace_id);
                g.agents.retain(|a| a.workspace_id != workspace_id);
                g.closed_workspaces.push(workspace_id.to_string());
                Ok(true)
            })
        }

        fn close_pane<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
            Box::pin(async move {
                let mut g = self.state.lock().unwrap();
                let before = g.panes.len();
                g.panes.retain(|p| p.pane_id != pane_id);
                if g.panes.len() == before {
                    return Ok(false);
                }
                g.agents.retain(|a| a.pane_id != pane_id);
                g.closed_panes.push(pane_id.to_string());
                Ok(true)
            })
        }
    }

    fn scratch_dir(tag: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir =
            std::env::temp_dir().join(format!("qm-cleanup-{tag}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn run_git_ok(dir: &Path, args: &[&str]) {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git -C {} {args:?} failed: {}",
            dir.display(),
            String::from_utf8_lossy(&out.stderr)
        );
    }

    fn init_repo(dir: &Path) {
        fs::create_dir_all(dir).unwrap();
        run_git_ok(dir, &["init", "-b", "main"]);
        run_git_ok(dir, &["config", "user.email", "test@example.com"]);
        run_git_ok(dir, &["config", "user.name", "Test User"]);
        fs::write(dir.join("README.md"), "init\n").unwrap();
        run_git_ok(dir, &["add", "README.md"]);
        run_git_ok(dir, &["commit", "-m", "initial"]);
    }

    fn sample_dispatch(
        task_id: &str,
        ws: &str,
        pane: &str,
        wt: &Path,
        branch: &str,
    ) -> DispatchRecord {
        DispatchRecord {
            task_id: task_id.to_string(),
            event_id: "evt-0123456789ab".to_string(),
            dispatched_at: "2026-12-23T00:00:00Z".to_string(),
            actor: "claude".to_string(),
            agent_name: task_id.to_string(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: ws.to_string(),
            pane_id: pane.to_string(),
            tab_id: Some(format!("{ws}:t1")),
            worktree_path: wt.to_string_lossy().to_string(),
            branch: branch.to_string(),
            claim_fencing: 1,
            retries: Default::default(),
        }
    }

    #[tokio::test]
    async fn herdr_cleanup_skips_live_worker_and_defers_worktree() {
        let tmp = scratch_dir("live-worker");
        let repo = tmp.join("repo");
        let wt_root = tmp.join("wts");
        init_repo(&repo);
        let prep = prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-live01", "Live worker")
            .unwrap();

        let herdr = FakeHerdr::new(FakeHerdrState {
            agents: vec![AgentInfo {
                name: Some("t-live01".to_string()),
                agent: Some("claude".to_string()),
                agent_status: "working".to_string(),
                pane_id: "w1:p1".to_string(),
                tab_id: "w1:t1".to_string(),
                workspace_id: "w1".to_string(),
                ..Default::default()
            }],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w1".to_string(),
                label: "t-live01".to_string(),
                pane_count: 1,
                tab_count: 1,
                ..Default::default()
            }],
            panes: vec![PaneInfo {
                pane_id: "w1:p1".to_string(),
                workspace_id: "w1".to_string(),
                tab_id: "w1:t1".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        });

        let dispatches = vec![sample_dispatch(
            "t-live01",
            "w1",
            "w1:p1",
            &prep.path,
            &prep.branch,
        )];
        let heval = evaluate_herdr_cleanup(
            &dispatches,
            &[],
            &herdr,
            Some(SystemTime::UNIX_EPOCH),
            SystemTime::UNIX_EPOCH + Duration::from_secs(7_200),
            Duration::from_secs(3_600),
            false,
        )
        .await;
        assert!(heval.any_live_worker);
        assert_eq!(heval.outcomes.len(), 1);
        assert_eq!(
            heval.outcomes[0].action,
            HerdrCleanupAction::SkippedLiveWorker
        );
        assert_eq!(
            heval.outcomes[0].live_agent_status.as_deref(),
            Some("working")
        );

        let (wt_out, br_out) = evaluate_worktree_and_branch_cleanup(
            &dispatches,
            &[],
            Some(&repo),
            "main",
            heval.any_live_worker,
            heval.any_liveness_check_failed,
            false,
        )
        .await;
        assert_eq!(wt_out.action, WorktreeCleanupAction::SkippedLiveWorker);
        assert_eq!(br_out.action, BranchCleanupAction::SkippedLiveWorker);
        assert!(
            prep.path.exists(),
            "worktree must remain while worker is live"
        );
        assert!(herdr.state.lock().unwrap().closed_workspaces.is_empty());
        assert!(herdr.state.lock().unwrap().closed_panes.is_empty());

        let _ = fs::remove_dir_all(&tmp);
    }

    #[tokio::test]
    async fn herdr_cleanup_closes_only_task_pane_in_shared_workspace() {
        let herdr = FakeHerdr::new(FakeHerdrState {
            agents: vec![AgentInfo {
                name: Some("t-other2".to_string()),
                agent: Some("codex".to_string()),
                agent_status: "idle".to_string(),
                pane_id: "w-shared:p2".to_string(),
                tab_id: "w-shared:t2".to_string(),
                workspace_id: "w-shared".to_string(),
                ..Default::default()
            }],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w-shared".to_string(),
                label: "shared".to_string(),
                pane_count: 2,
                tab_count: 2,
                worktree: Some(WorkspaceWorktreeInfo {
                    is_linked_worktree: false,
                    ..Default::default()
                }),
                ..Default::default()
            }],
            panes: vec![
                PaneInfo {
                    pane_id: "w-shared:p1".to_string(),
                    workspace_id: "w-shared".to_string(),
                    tab_id: "w-shared:t1".to_string(),
                    ..Default::default()
                },
                PaneInfo {
                    pane_id: "w-shared:p2".to_string(),
                    workspace_id: "w-shared".to_string(),
                    tab_id: "w-shared:t2".to_string(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        });

        let dispatches = vec![sample_dispatch(
            "t-done01",
            "w-shared",
            "w-shared:p1",
            Path::new("/tmp/unused"),
            "tj/done",
        )];

        // Dry-run previews pane-only close without mutating Herdr.
        let closed_at = Some(SystemTime::UNIX_EPOCH);
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(7_200);
        let grace = Duration::from_secs(3_600);
        let dry =
            evaluate_herdr_cleanup(&dispatches, &[], &herdr, closed_at, now, grace, true).await;
        assert_eq!(dry.outcomes[0].action, HerdrCleanupAction::WouldClosePane);
        assert!(dry.outcomes[0].shared_workspace);
        assert!(herdr.state.lock().unwrap().closed_panes.is_empty());

        // Real run closes ONLY w-shared:p1 and leaves w-shared + w-shared:p2 intact.
        let live =
            evaluate_herdr_cleanup(&dispatches, &[], &herdr, closed_at, now, grace, false).await;
        assert_eq!(live.outcomes[0].action, HerdrCleanupAction::PaneClosed);
        assert!(live.outcomes[0].shared_workspace);
        let st = herdr.state.lock().unwrap();
        assert!(st.closed_workspaces.is_empty());
        assert_eq!(st.closed_panes, vec!["w-shared:p1"]);
        assert_eq!(st.workspaces.len(), 1);
        assert_eq!(st.panes.len(), 1);
        assert_eq!(st.panes[0].pane_id, "w-shared:p2");
    }

    #[tokio::test]
    async fn herdr_cleanup_closes_exclusive_workspace_and_is_idempotent() {
        let herdr = FakeHerdr::new(FakeHerdrState {
            agents: vec![AgentInfo {
                name: Some("t-ex0001".to_string()),
                agent: Some("claude".to_string()),
                agent_status: "exited".to_string(),
                pane_id: "w5:p1".to_string(),
                tab_id: "w5:t1".to_string(),
                workspace_id: "w5".to_string(),
                ..Default::default()
            }],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w5".to_string(),
                label: "t-ex0001".to_string(),
                pane_count: 1,
                tab_count: 1,
                ..Default::default()
            }],
            panes: vec![PaneInfo {
                pane_id: "w5:p1".to_string(),
                workspace_id: "w5".to_string(),
                tab_id: "w5:t1".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        });

        let dispatches = vec![sample_dispatch(
            "t-ex0001",
            "w5",
            "w5:p1",
            Path::new("/tmp/unused"),
            "tj/ex",
        )];

        let closed_at = Some(SystemTime::UNIX_EPOCH);
        let now = SystemTime::UNIX_EPOCH + Duration::from_secs(7_200);
        let grace = Duration::from_secs(3_600);
        let first =
            evaluate_herdr_cleanup(&dispatches, &[], &herdr, closed_at, now, grace, false).await;
        assert!(!first.any_live_worker);
        assert_eq!(
            first.outcomes[0].action,
            HerdrCleanupAction::WorkspaceClosed
        );
        assert_eq!(herdr.state.lock().unwrap().closed_workspaces, vec!["w5"]);

        // Second run observes already-gone as success without issuing another close.
        let second =
            evaluate_herdr_cleanup(&dispatches, &[], &herdr, closed_at, now, grace, false).await;
        assert_eq!(second.outcomes[0].action, HerdrCleanupAction::AlreadyGone);
        assert_eq!(herdr.state.lock().unwrap().closed_workspaces.len(), 1);
    }

    #[tokio::test]
    async fn worktree_cleanup_preserves_dirty_and_unmerged_and_removes_clean_merged() {
        let tmp = scratch_dir("wt-rails");
        let repo = tmp.join("repo");
        let wt_root = tmp.join("wts");
        init_repo(&repo);

        // Dirty worktree preserved.
        let dirty_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-dirt1", "Dirty").unwrap();
        fs::write(dirty_wt.path.join("untracked.txt"), "keep me\n").unwrap();
        let d_dirty = vec![sample_dispatch(
            "t-dirt1",
            "w1",
            "w1:p1",
            &dirty_wt.path,
            &dirty_wt.branch,
        )];
        let (wt_out, br_out) = evaluate_worktree_and_branch_cleanup(
            &d_dirty,
            &[],
            Some(&repo),
            "main",
            false,
            false,
            false,
        )
        .await;
        assert_eq!(wt_out.action, WorktreeCleanupAction::Preserved);
        assert_eq!(wt_out.preserve_reason, Some(WorktreePreserveReason::Dirty));
        assert_eq!(br_out.action, BranchCleanupAction::Preserved);
        assert!(dirty_wt.path.exists());

        // Unmerged worktree preserved.
        let unm_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-unmr1", "Unmerged").unwrap();
        fs::write(unm_wt.path.join("feat.txt"), "wip\n").unwrap();
        run_git_ok(&unm_wt.path, &["add", "feat.txt"]);
        run_git_ok(&unm_wt.path, &["commit", "-m", "unmerged feature"]);
        let d_unm = vec![sample_dispatch(
            "t-unmr1",
            "w2",
            "w2:p1",
            &unm_wt.path,
            &unm_wt.branch,
        )];
        let (wt_out2, br_out2) = evaluate_worktree_and_branch_cleanup(
            &d_unm,
            &[],
            Some(&repo),
            "main",
            false,
            false,
            false,
        )
        .await;
        assert_eq!(wt_out2.action, WorktreeCleanupAction::Preserved);
        assert_eq!(
            wt_out2.preserve_reason,
            Some(WorktreePreserveReason::Unmerged)
        );
        assert_eq!(br_out2.action, BranchCleanupAction::Preserved);
        assert!(unm_wt.path.exists());

        // Clean + merged worktree: dry-run previews WouldRemove/WouldDelete without touching disk,
        // then live run removes worktree + deletes branch, then second run reports AlreadyGone.
        let clean_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-clnr1", "Clean").unwrap();
        fs::write(clean_wt.path.join("ship.txt"), "done\n").unwrap();
        run_git_ok(&clean_wt.path, &["add", "ship.txt"]);
        run_git_ok(&clean_wt.path, &["commit", "-m", "shipped"]);
        run_git_ok(
            &repo,
            &["merge", "--no-ff", &clean_wt.branch, "-m", "merge"],
        );
        let d_clean = vec![sample_dispatch(
            "t-clnr1",
            "w3",
            "w3:p1",
            &clean_wt.path,
            &clean_wt.branch,
        )];

        let (dry_wt, dry_br) = evaluate_worktree_and_branch_cleanup(
            &d_clean,
            &[],
            Some(&repo),
            "main",
            false,
            false,
            true,
        )
        .await;
        assert_eq!(dry_wt.action, WorktreeCleanupAction::WouldRemove);
        assert_eq!(dry_br.action, BranchCleanupAction::WouldDelete);
        assert!(clean_wt.path.exists(), "dry-run must not remove worktree");

        let (rem_wt, del_br) = evaluate_worktree_and_branch_cleanup(
            &d_clean,
            &[],
            Some(&repo),
            "main",
            false,
            false,
            false,
        )
        .await;
        assert_eq!(rem_wt.action, WorktreeCleanupAction::Removed);
        assert_eq!(del_br.action, BranchCleanupAction::Deleted);
        assert_eq!(del_br.deleted_branches, vec![clean_wt.branch.clone()]);
        assert!(!clean_wt.path.exists());

        let (again_wt, again_br) = evaluate_worktree_and_branch_cleanup(
            &d_clean,
            &[],
            Some(&repo),
            "main",
            false,
            false,
            false,
        )
        .await;
        assert_eq!(again_wt.action, WorktreeCleanupAction::AlreadyGone);
        assert_eq!(again_br.action, BranchCleanupAction::AlreadyGone);

        let _ = fs::remove_dir_all(&tmp);
    }

    #[tokio::test]
    async fn herdr_unreachable_fails_safe_without_touching_worktree() {
        let tmp = scratch_dir("herdr-fail");
        let repo = tmp.join("repo");
        let wt_root = tmp.join("wts");
        init_repo(&repo);
        let clean_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-fail1", "Fail").unwrap();

        let herdr = FakeHerdr::new(FakeHerdrState {
            fail_list_agents: Some("/nonexistent/herdr.sock".to_string()),
            ..Default::default()
        });
        let dispatches = vec![sample_dispatch(
            "t-fail1",
            "w9",
            "w9:p1",
            &clean_wt.path,
            &clean_wt.branch,
        )];

        let heval = evaluate_herdr_cleanup(
            &dispatches,
            &[],
            &herdr,
            Some(SystemTime::UNIX_EPOCH),
            SystemTime::UNIX_EPOCH + Duration::from_secs(7_200),
            Duration::from_secs(3_600),
            false,
        )
        .await;
        assert!(heval.any_liveness_check_failed);
        assert_eq!(heval.outcomes[0].action, HerdrCleanupAction::Failed);

        let (wt_out, br_out) = evaluate_worktree_and_branch_cleanup(
            &dispatches,
            &[],
            Some(&repo),
            "main",
            heval.any_live_worker,
            heval.any_liveness_check_failed,
            false,
        )
        .await;
        assert_eq!(wt_out.action, WorktreeCleanupAction::SkippedHerdrUnverified);
        assert_eq!(br_out.action, BranchCleanupAction::SkippedHerdrUnverified);
        assert!(clean_wt.path.exists());

        let _ = fs::remove_dir_all(&tmp);
    }

    #[tokio::test]
    async fn herdr_cleanup_idle_done_grace_window_protects_active_and_dirty_worktrees() {
        let tmp = scratch_dir("idle-grace");
        let repo = tmp.join("repo");
        let wt_root = tmp.join("wts");
        init_repo(&repo);

        let closed_at = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let grace = Duration::from_secs(3_600);
        let within_grace = closed_at + Duration::from_secs(1_800); // 30m after close
        let past_grace = closed_at + Duration::from_secs(3_660); // 61m after close

        // 1. Idle agent within 1h grace is skipped; past 1h grace closes workspace + removes clean merged worktree.
        let clean_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-grc001", "Grace clean")
                .unwrap();
        let herdr_clean = FakeHerdr::new(FakeHerdrState {
            agents: vec![AgentInfo {
                name: Some("t-grc001".to_string()),
                agent: Some("agy".to_string()),
                agent_status: "idle".to_string(),
                pane_id: "w10:p1".to_string(),
                tab_id: "w10:t1".to_string(),
                workspace_id: "w10".to_string(),
                ..Default::default()
            }],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w10".to_string(),
                label: "t-grc001".to_string(),
                pane_count: 1,
                tab_count: 1,
                ..Default::default()
            }],
            panes: vec![PaneInfo {
                pane_id: "w10:p1".to_string(),
                workspace_id: "w10".to_string(),
                tab_id: "w10:t1".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        });
        let dispatches_clean = vec![sample_dispatch(
            "t-grc001",
            "w10",
            "w10:p1",
            &clean_wt.path,
            &clean_wt.branch,
        )];

        let before = evaluate_herdr_cleanup(
            &dispatches_clean,
            &[],
            &herdr_clean,
            Some(closed_at),
            within_grace,
            grace,
            false,
        )
        .await;
        assert!(before.any_live_worker);
        assert_eq!(
            before.outcomes[0].action,
            HerdrCleanupAction::SkippedLiveWorker
        );
        assert!(before.outcomes[0].reason.contains("1h idle grace window"));
        assert!(before.outcomes[0].reason.contains("30m remaining"));
        assert!(herdr_clean
            .state
            .lock()
            .unwrap()
            .closed_workspaces
            .is_empty());

        let after = evaluate_herdr_cleanup(
            &dispatches_clean,
            &[],
            &herdr_clean,
            Some(closed_at),
            past_grace,
            grace,
            false,
        )
        .await;
        assert!(!after.any_live_worker);
        assert_eq!(
            after.outcomes[0].action,
            HerdrCleanupAction::WorkspaceClosed
        );
        assert!(after.outcomes[0]
            .reason
            .contains("idle agent t-grc001 past 1h grace window"));
        let (wt_clean, br_clean) = evaluate_worktree_and_branch_cleanup(
            &dispatches_clean,
            &[],
            Some(&repo),
            "main",
            after.any_live_worker,
            after.any_liveness_check_failed,
            false,
        )
        .await;
        assert_eq!(wt_clean.action, WorktreeCleanupAction::Removed);
        assert_eq!(br_clean.action, BranchCleanupAction::Deleted);
        assert!(!clean_wt.path.exists());

        // 2. Done agent past 1h grace closes workspace, while dirty worktree stays preserved.
        let dirty_wt =
            prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-grc002", "Grace dirty")
                .unwrap();
        fs::write(dirty_wt.path.join("uncommitted.txt"), "keep\n").unwrap();
        let herdr_dirty = FakeHerdr::new(FakeHerdrState {
            agents: vec![AgentInfo {
                name: Some("t-grc002".to_string()),
                agent: Some("agy".to_string()),
                agent_status: "done".to_string(),
                pane_id: "w11:p1".to_string(),
                tab_id: "w11:t1".to_string(),
                workspace_id: "w11".to_string(),
                ..Default::default()
            }],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w11".to_string(),
                label: "t-grc002".to_string(),
                pane_count: 1,
                tab_count: 1,
                ..Default::default()
            }],
            panes: vec![PaneInfo {
                pane_id: "w11:p1".to_string(),
                workspace_id: "w11".to_string(),
                tab_id: "w11:t1".to_string(),
                ..Default::default()
            }],
            ..Default::default()
        });
        let dispatches_dirty = vec![sample_dispatch(
            "t-grc002",
            "w11",
            "w11:p1",
            &dirty_wt.path,
            &dirty_wt.branch,
        )];
        let after_dirty = evaluate_herdr_cleanup(
            &dispatches_dirty,
            &[],
            &herdr_dirty,
            Some(closed_at),
            past_grace,
            grace,
            false,
        )
        .await;
        assert!(!after_dirty.any_live_worker);
        assert_eq!(
            after_dirty.outcomes[0].action,
            HerdrCleanupAction::WorkspaceClosed
        );
        let (wt_dirty, br_dirty) = evaluate_worktree_and_branch_cleanup(
            &dispatches_dirty,
            &[],
            Some(&repo),
            "main",
            after_dirty.any_live_worker,
            after_dirty.any_liveness_check_failed,
            false,
        )
        .await;
        assert_eq!(wt_dirty.action, WorktreeCleanupAction::Preserved);
        assert_eq!(
            wt_dirty.preserve_reason,
            Some(WorktreePreserveReason::Dirty)
        );
        assert_eq!(br_dirty.action, BranchCleanupAction::Preserved);
        assert!(dirty_wt.path.exists());

        // 3. Multi-agent group: idle worker past grace + working reviewer STILL blocks teardown.
        let mut rev_disp = sample_dispatch(
            "t-grc003",
            "w12",
            "w12:p2",
            Path::new("/tmp/unused"),
            "tj/g3",
        );
        rev_disp.mode = DispatchMode::Verify;
        rev_disp.agent_name = "rev-t-grc003-r1".to_string();
        let dispatches_multi = vec![
            sample_dispatch(
                "t-grc003",
                "w12",
                "w12:p1",
                Path::new("/tmp/unused"),
                "tj/g3",
            ),
            rev_disp,
        ];
        let herdr_multi = FakeHerdr::new(FakeHerdrState {
            agents: vec![
                AgentInfo {
                    name: Some("t-grc003".to_string()),
                    agent: Some("agy".to_string()),
                    agent_status: "idle".to_string(),
                    pane_id: "w12:p1".to_string(),
                    tab_id: "w12:t1".to_string(),
                    workspace_id: "w12".to_string(),
                    ..Default::default()
                },
                AgentInfo {
                    name: Some("rev-t-grc003-r1".to_string()),
                    agent: Some("codex".to_string()),
                    agent_status: "working".to_string(),
                    pane_id: "w12:p2".to_string(),
                    tab_id: "w12:t2".to_string(),
                    workspace_id: "w12".to_string(),
                    ..Default::default()
                },
            ],
            workspaces: vec![WorkspaceInfo {
                workspace_id: "w12".to_string(),
                label: "t-grc003".to_string(),
                pane_count: 2,
                tab_count: 2,
                ..Default::default()
            }],
            panes: vec![
                PaneInfo {
                    pane_id: "w12:p1".to_string(),
                    workspace_id: "w12".to_string(),
                    tab_id: "w12:t1".to_string(),
                    ..Default::default()
                },
                PaneInfo {
                    pane_id: "w12:p2".to_string(),
                    workspace_id: "w12".to_string(),
                    tab_id: "w12:t2".to_string(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        });
        let multi_eval = evaluate_herdr_cleanup(
            &dispatches_multi,
            &[],
            &herdr_multi,
            Some(closed_at),
            past_grace,
            grace,
            false,
        )
        .await;
        assert!(multi_eval.any_live_worker);
        assert_eq!(
            multi_eval.outcomes[0].action,
            HerdrCleanupAction::SkippedLiveWorker
        );
        assert_eq!(
            multi_eval.outcomes[0].live_agent_status.as_deref(),
            Some("working")
        );
        assert!(herdr_multi
            .state
            .lock()
            .unwrap()
            .closed_workspaces
            .is_empty());

        let _ = fs::remove_dir_all(&tmp);
    }

    #[test]
    fn catchup_renderer_surfaces_pending_cleanups_section_when_non_empty() {
        use std::collections::BTreeMap;

        use qm_store::{CatchupData, PendingCleanupTask};

        use crate::render::{render_catchup, render_cleanup_report};

        let empty = CatchupData {
            status_counts: BTreeMap::new(),
            total_non_closed: 0,
            held_count: 0,
            needs_you_count: 0,
            needs_you: vec![],
            awaiting_attestation: vec![],
            other_open_decisions_count: 0,
            other_open_decisions: vec![],
            active_review_loops: vec![],
            active_dispatches: vec![],
            stuck_scheduled_tasks: vec![],
            thrashing_tasks: vec![],
            pending_cleanups_count: 0,
            pending_cleanups: vec![],
            overdue_handoffs: vec![],
            recent_sibling_activity: vec![],
            recently_closed: vec![],
        };
        assert!(!render_catchup(&empty).contains("Pending cleanups"));

        let mut with_pending = empty;
        with_pending.pending_cleanups_count = 2;
        with_pending.pending_cleanups = vec![
            PendingCleanupTask {
                task_id: "t-def001".to_string(),
                title: "Deferred worker session".to_string(),
                repo: Some("demo".to_string()),
                closed_at: Some("2026-12-23T00:51:21Z".to_string()),
                outcome: CleanupOverallOutcome::SkippedLiveWorker,
                cleaned_at: "2026-12-23T00:51:21Z".to_string(),
                event_id: "evt-000000000001".to_string(),
                dispatch_event_id: Some("evt-000000000000".to_string()),
                reason: Some(
                    "live worker t-def001 (status=done) still attached in pane w1:p1; skipping teardown"
                        .to_string(),
                ),
            },
            PendingCleanupTask {
                task_id: "t-fail02".to_string(),
                title: "Failed herdr socket".to_string(),
                repo: Some("demo".to_string()),
                closed_at: Some("2026-12-23T00:40:00Z".to_string()),
                outcome: CleanupOverallOutcome::Failed,
                cleaned_at: "2026-12-23T00:40:01Z".to_string(),
                event_id: "evt-000000000002".to_string(),
                dispatch_event_id: Some("evt-000000000003".to_string()),
                reason: Some("herdr liveness check failed: socket unreachable".to_string()),
            },
        ];

        let rendered = render_catchup(&with_pending);
        assert!(rendered.contains("Pending cleanups (2):"));
        assert!(rendered.contains("t-def001"));
        assert!(rendered.contains("[skipped_live_worker]"));
        assert!(rendered.contains("still attached in pane w1:p1"));
        assert!(rendered.contains("t-fail02"));
        assert!(rendered.contains("[failed]"));

        // Suppressed duplicate report renders cleanly without a fake event id.
        let suppressed_report = TaskCleanupReport {
            task_id: "t-def001".to_string(),
            task_title: Some("Deferred worker session".to_string()),
            trigger: CleanupTrigger::Sweep,
            dry_run: false,
            noop: false,
            record_suppressed: true,
            outcome: CleanupOverallOutcome::SkippedLiveWorker,
            dispatch_event_id: Some("evt-000000000000".to_string()),
            dispatches_evaluated: 1,
            herdr: vec![],
            worktree: WorktreeCleanupOutcome::not_applicable("deferred"),
            branch: BranchCleanupOutcome::not_applicable("deferred"),
            event_id: None,
            note_seq: None,
            warnings: vec![],
        };
        let rendered_rep = render_cleanup_report(&suppressed_report);
        assert!(rendered_rep.contains("unchanged (suppressed duplicate)"));
    }

    #[test]
    fn systemd_cleanup_sweep_units_match_oneshot_hourly_contract() {
        let root = Path::new(env!("CARGO_MANIFEST_DIR"))
            .parent()
            .unwrap()
            .parent()
            .unwrap();
        let service = fs::read_to_string(root.join("systemd/quartermaster-cleanup-sweep.service"))
            .expect("read systemd/quartermaster-cleanup-sweep.service");
        let timer = fs::read_to_string(root.join("systemd/quartermaster-cleanup-sweep.timer"))
            .expect("read systemd/quartermaster-cleanup-sweep.timer");

        assert!(service.contains("Type=oneshot"));
        assert!(service.contains("ExecStart=%h/.local/bin/quartermaster cleanup --sweep"));
        assert!(service.contains("After=quartermaster-postgres.service herdr.service"));

        assert!(timer.contains("OnCalendar=hourly"));
        assert!(timer.contains("Persistent=true"));
        assert!(timer.contains("WantedBy=timers.target"));
    }
}
