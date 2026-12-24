use std::collections::HashMap;
use std::fmt::Write as _;
use std::time::{Duration, SystemTime};

use qm_herdr::{
    AgentViewStatus, HerdrBackend, HerdrSocketClient, SocketHerdrBackend, HERDR_PANE_ID_ENV,
};
use qm_store::{
    build_pane_metadata, parse_rfc3339_utc, parse_task_id_from_agent_name, DispatchMode,
    DomainError, PaneMetadata, PaneMetadataInput, PrimeData, Store, StoreError, TaskDetail,
    TaskHold, WriteStore, HERDR_METADATA_SOURCE, TOKEN_QM_STATE,
};
use serde::Serialize;

use crate::dispatch::CliError;

/// Short RPC timeout for opportunistic best-effort metadata refreshes during
/// `prime`, `status`, `hold`, and `close` so CLI latency never degrades when
/// Herdr is unavailable or slow.
pub const BEST_EFFORT_METADATA_TIMEOUT: Duration = Duration::from_millis(500);

/// Returns true if `hold` is currently active as of `now` (no `until` or
/// `until > now`).
pub fn is_task_hold_active(hold: Option<&TaskHold>, now: SystemTime) -> bool {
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

/// Builds a [`PaneMetadata`] payload from a [`TaskDetail`].
pub fn pane_metadata_from_task_detail(
    detail: &TaskDetail,
    mode: Option<DispatchMode>,
    review_round: Option<i32>,
    display_agent: Option<&str>,
) -> PaneMetadata {
    build_pane_metadata(&PaneMetadataInput {
        task_id: &detail.id,
        title: &detail.title,
        status: &detail.status,
        repo: detail.repo.as_deref(),
        mode,
        is_held: is_task_hold_active(detail.hold.as_ref(), SystemTime::now()),
        review_round,
        display_agent,
    })
}

/// Builds a [`PaneMetadata`] payload from a [`PrimeData`] snapshot.
pub fn pane_metadata_from_prime_data(
    data: &PrimeData,
    mode: Option<DispatchMode>,
    review_round: Option<i32>,
    display_agent: Option<&str>,
) -> PaneMetadata {
    build_pane_metadata(&PaneMetadataInput {
        task_id: &data.id,
        title: &data.title,
        status: &data.status,
        repo: data.repo.as_deref(),
        mode,
        is_held: data.hold_active,
        review_round,
        display_agent,
    })
}

/// Reports display-only metadata to `pane_id` best-effort, swallowing all
/// Herdr errors so core dispatch/lifecycle operations never fail on UI metadata.
pub async fn report_pane_metadata_best_effort(
    herdr: &dyn HerdrBackend,
    pane_id: &str,
    metadata: &PaneMetadata,
) {
    let trimmed = pane_id.trim();
    if trimmed.is_empty() {
        return;
    }
    let _ = herdr.report_pane_metadata(trimmed, metadata).await;
}

/// Best-effort refresh for the calling Herdr pane (`$HERDR_PANE_ID`) when
/// `quartermaster prime` runs inside a task's own worker/reviewer session
/// (`$QUARTERMASTER_TASK == data.id`). Never writes to stdout or stderr.
pub async fn refresh_prime_pane_best_effort(
    herdr_socket_override: Option<&str>,
    data: &PrimeData,
    verify_flag: bool,
) {
    let Some(pane_id) = std::env::var(HERDR_PANE_ID_ENV)
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
    else {
        return;
    };

    let review_round = std::env::var("QUARTERMASTER_REVIEW_ROUND")
        .ok()
        .and_then(|s| s.trim().parse::<i32>().ok())
        .filter(|&r| r > 0);
    let mode = if verify_flag || review_round.is_some() {
        Some(DispatchMode::Verify)
    } else {
        Some(DispatchMode::Work)
    };

    let client = HerdrSocketClient::from_env(herdr_socket_override)
        .with_timeout(BEST_EFFORT_METADATA_TIMEOUT);
    let herdr = SocketHerdrBackend::new(client);

    if herdr.is_pane_scrolled(&pane_id).await.unwrap_or(false) {
        return;
    }

    let meta = pane_metadata_from_prime_data(data, mode, review_round, None);
    let _ = herdr.report_pane_metadata(&pane_id, &meta).await;
}

/// Best-effort refresh of all recorded Herdr dispatch panes for `task_id`
/// after a lifecycle write (`status`, `hold set/clear`, `close`, or
/// `review verdict`). Never fails the primary command.
pub async fn refresh_task_panes_best_effort(
    writer: &WriteStore,
    herdr_socket_override: Option<&str>,
    task_id: &str,
) {
    let Ok(dispatches) = writer.list_dispatches(task_id).await else {
        return;
    };
    if dispatches.is_empty() {
        return;
    }
    let Ok(detail) = writer.task_detail(task_id, 0).await else {
        return;
    };

    let client = HerdrSocketClient::from_env(herdr_socket_override)
        .with_timeout(BEST_EFFORT_METADATA_TIMEOUT);
    let herdr = SocketHerdrBackend::new(client);
    refresh_task_panes_with_backend(writer, &herdr, &detail, &dispatches).await;
}

/// Same as [`refresh_task_panes_best_effort`] using an explicit [`HerdrBackend`].
pub async fn refresh_task_panes_with_backend(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    detail: &TaskDetail,
    dispatches: &[qm_store::DispatchRecord],
) {
    if dispatches.is_empty() {
        return;
    }
    // `list_dispatches` is ordered oldest -> newest; keep the latest record per pane_id.
    let mut latest_by_pane: HashMap<&str, &qm_store::DispatchRecord> = HashMap::new();
    for d in dispatches {
        let pid = d.pane_id.trim();
        if !pid.is_empty() {
            latest_by_pane.insert(pid, d);
        }
    }

    let mut review_round_cache: Option<Option<i32>> = None;
    for (pane_id, disp) in latest_by_pane {
        if herdr.is_pane_scrolled(pane_id).await.unwrap_or(false) {
            continue;
        }
        let parsed_round =
            parse_task_id_from_agent_name(&disp.agent_name).and_then(|p| p.review_round);
        let review_round = if disp.mode == DispatchMode::Verify {
            if parsed_round.is_some() {
                parsed_round
            } else {
                if review_round_cache.is_none() {
                    let round = writer
                        .review_loop(&detail.id)
                        .await
                        .ok()
                        .flatten()
                        .map(|l| l.current_round)
                        .filter(|&r| r > 0);
                    review_round_cache = Some(round);
                }
                review_round_cache.flatten()
            }
        } else {
            None
        };

        let display_agent =
            (!disp.agent_name.trim().is_empty()).then_some(disp.agent_name.as_str());
        let meta =
            pane_metadata_from_task_detail(detail, Some(disp.mode), review_round, display_agent);
        let _ = herdr.report_pane_metadata(pane_id, &meta).await;
    }
}

/// Action taken for one matched live Herdr pane during `quartermaster herdr sync`.
#[derive(Debug, Clone, Copy, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum HerdrSyncPaneAction {
    Updated,
    WouldUpdate,
    SkippedScrolled,
    SkippedTaskNotFound,
    Failed,
}

/// Per-pane outcome recorded in [`HerdrSyncReport`].
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct HerdrSyncPaneEntry {
    pub pane_id: String,
    pub task_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub state: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub action: HerdrSyncPaneAction,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

/// Structured output returned by `quartermaster herdr sync [--dry-run]`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct HerdrSyncReport {
    pub dry_run: bool,
    pub total_agents: usize,
    pub matched: usize,
    pub unmatched: usize,
    pub updated: usize,
    pub would_update: usize,
    pub skipped: usize,
    pub failed: usize,
    pub panes: Vec<HerdrSyncPaneEntry>,
}

#[derive(Debug, Clone)]
struct MatchedPaneTask {
    task_id: String,
    mode: Option<DispatchMode>,
    review_round: Option<i32>,
    display_agent: Option<String>,
}

/// Scans all live Herdr agents, resolves those bound to Quartermaster tasks
/// (via recorded active/closed dispatches or task/reviewer agent names), and
/// reports fresh display-only pane metadata to Herdr.
pub async fn execute_herdr_sync(
    store: &Store,
    herdr: &dyn HerdrBackend,
    dry_run: bool,
) -> Result<HerdrSyncReport, CliError> {
    let agents = herdr.list_agents().await?;
    let active_dispatches = store.list_active_dispatches().await?;
    let closed_dispatches = store.list_closed_dispatched_tasks(None, None).await?;

    // Map pane_id -> latest known dispatch identity (closed first, then active
    // so an active task always takes precedence if a pane ID were ever matched).
    let mut by_pane: HashMap<String, MatchedPaneTask> = HashMap::new();
    for closed in closed_dispatches {
        for disp in closed.dispatches {
            let pid = disp.pane_id.trim();
            if pid.is_empty() {
                continue;
            }
            let parsed_round =
                parse_task_id_from_agent_name(&disp.agent_name).and_then(|p| p.review_round);
            by_pane.insert(
                pid.to_string(),
                MatchedPaneTask {
                    task_id: closed.task_id.clone(),
                    mode: Some(disp.mode),
                    review_round: parsed_round,
                    display_agent: (!disp.agent_name.trim().is_empty()).then_some(disp.agent_name),
                },
            );
        }
    }
    for active in active_dispatches {
        let pid = active.dispatch.pane_id.trim();
        if pid.is_empty() {
            continue;
        }
        let parsed_round =
            parse_task_id_from_agent_name(&active.dispatch.agent_name).and_then(|p| p.review_round);
        by_pane.insert(
            pid.to_string(),
            MatchedPaneTask {
                task_id: active.task_id,
                mode: Some(active.dispatch.mode),
                review_round: parsed_round,
                display_agent: (!active.dispatch.agent_name.trim().is_empty())
                    .then_some(active.dispatch.agent_name),
            },
        );
    }

    let total_agents = agents.len();
    let mut matched = 0usize;
    let mut unmatched = 0usize;
    let mut updated = 0usize;
    let mut would_update = 0usize;
    let mut skipped = 0usize;
    let mut failed = 0usize;
    let mut panes = Vec::new();

    let mut task_cache: HashMap<String, Option<TaskDetail>> = HashMap::new();
    let mut review_round_cache: HashMap<String, Option<i32>> = HashMap::new();

    for agent in agents {
        let pane_id = agent.pane_id.trim().to_string();
        if pane_id.is_empty() {
            unmatched += 1;
            continue;
        }
        let agent_name = agent
            .name
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);

        let matched_task = by_pane.get(&pane_id).cloned().or_else(|| {
            agent_name
                .as_deref()
                .and_then(parse_task_id_from_agent_name)
                .map(|parsed| MatchedPaneTask {
                    task_id: parsed.task_id,
                    mode: Some(parsed.mode),
                    review_round: parsed.review_round,
                    display_agent: agent_name.clone(),
                })
        });

        let Some(target) = matched_task else {
            unmatched += 1;
            continue;
        };
        matched += 1;

        if !task_cache.contains_key(&target.task_id) {
            match store.task_detail(&target.task_id, 0).await {
                Ok(detail) => {
                    task_cache.insert(target.task_id.clone(), Some(detail));
                }
                Err(StoreError::TaskNotFound(_)) => {
                    task_cache.insert(target.task_id.clone(), None);
                }
                Err(err) => return Err(err.into()),
            }
        }

        let Some(detail) = task_cache.get(&target.task_id).and_then(|o| o.as_ref()) else {
            skipped += 1;
            panes.push(HerdrSyncPaneEntry {
                pane_id,
                task_id: target.task_id,
                agent_name,
                status: None,
                state: None,
                repo: None,
                action: HerdrSyncPaneAction::SkippedTaskNotFound,
                detail: Some("task not found in store".to_string()),
            });
            continue;
        };

        let review_round = if target.mode == Some(DispatchMode::Verify) {
            if target.review_round.is_some() {
                target.review_round
            } else {
                if !review_round_cache.contains_key(&detail.id) {
                    let round = store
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
            .or(target.display_agent.as_deref())
            .or(Some(detail.id.as_str()));
        let meta = pane_metadata_from_task_detail(detail, target.mode, review_round, display_agent);
        let state = meta
            .tokens
            .get(TOKEN_QM_STATE)
            .and_then(|v| v.as_deref())
            .map(ToString::to_string);

        if herdr.is_pane_scrolled(&pane_id).await.unwrap_or(false) {
            skipped += 1;
            panes.push(HerdrSyncPaneEntry {
                pane_id,
                task_id: detail.id.clone(),
                agent_name,
                status: Some(detail.status.clone()),
                state,
                repo: detail.repo.clone(),
                action: HerdrSyncPaneAction::SkippedScrolled,
                detail: Some("pane viewport is scrolled up".to_string()),
            });
            continue;
        }

        if dry_run {
            would_update += 1;
            panes.push(HerdrSyncPaneEntry {
                pane_id,
                task_id: detail.id.clone(),
                agent_name,
                status: Some(detail.status.clone()),
                state,
                repo: detail.repo.clone(),
                action: HerdrSyncPaneAction::WouldUpdate,
                detail: meta.title,
            });
            continue;
        }

        match herdr.report_pane_metadata(&pane_id, &meta).await {
            Ok(()) => {
                updated += 1;
                panes.push(HerdrSyncPaneEntry {
                    pane_id,
                    task_id: detail.id.clone(),
                    agent_name,
                    status: Some(detail.status.clone()),
                    state,
                    repo: detail.repo.clone(),
                    action: HerdrSyncPaneAction::Updated,
                    detail: meta.title,
                });
            }
            Err(err) => {
                failed += 1;
                panes.push(HerdrSyncPaneEntry {
                    pane_id,
                    task_id: detail.id.clone(),
                    agent_name,
                    status: Some(detail.status.clone()),
                    state,
                    repo: detail.repo.clone(),
                    action: HerdrSyncPaneAction::Failed,
                    detail: Some(err.to_string()),
                });
            }
        }
    }

    Ok(HerdrSyncReport {
        dry_run,
        total_agents,
        matched,
        unmatched,
        updated,
        would_update,
        skipped,
        failed,
        panes,
    })
}

/// Renders a human-readable summary of [`HerdrSyncReport`].
pub fn render_herdr_sync_report(report: &HerdrSyncReport) -> String {
    let mut out = String::new();
    let mode_tag = if report.dry_run { " (dry-run)" } else { "" };
    let _ = writeln!(
        out,
        "Herdr pane metadata sync{mode_tag}: {} matched of {} live agent(s) ({} unmatched)",
        report.matched, report.total_agents, report.unmatched
    );
    if report.dry_run {
        let _ = writeln!(
            out,
            "Summary: {} would_update, {} skipped, {} failed",
            report.would_update, report.skipped, report.failed
        );
    } else {
        let _ = writeln!(
            out,
            "Summary: {} updated, {} skipped, {} failed",
            report.updated, report.skipped, report.failed
        );
    }
    for p in &report.panes {
        let action = match p.action {
            HerdrSyncPaneAction::Updated => "updated",
            HerdrSyncPaneAction::WouldUpdate => "would_update",
            HerdrSyncPaneAction::SkippedScrolled => "skipped(scrolled)",
            HerdrSyncPaneAction::SkippedTaskNotFound => "skipped(not_found)",
            HerdrSyncPaneAction::Failed => "failed",
        };
        let state = p.state.as_deref().unwrap_or("-");
        let repo = p.repo.as_deref().unwrap_or("-");
        let detail = p
            .detail
            .as_deref()
            .map(|d| format!("  {d}"))
            .unwrap_or_default();
        let _ = writeln!(
            out,
            "  {:<10} {:<10} {:<14} {:<12} {:<20}{detail}",
            p.pane_id, p.task_id, action, state, repo
        );
    }
    out
}

/// Supported Herdr agent sidebar sort modes for `quartermaster herdr sort`.
#[derive(Debug, Clone, Copy, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum HerdrSortMode {
    Recent,
    Clear,
}

impl HerdrSortMode {
    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "recent" => Ok(Self::Recent),
            "clear" | "default" | "reset" => Ok(Self::Clear),
            other => Err(DomainError::InvalidInput(format!(
                "unsupported Herdr sort mode {other:?} (expected `recent` or `clear`)"
            ))),
        }
    }
}

/// Structured output returned by `quartermaster herdr sort <recent|clear>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct HerdrSortOutput {
    pub mode: HerdrSortMode,
    pub view: AgentViewStatus,
}

/// Applies (`recent`: `state_change_seq desc`) or clears Herdr's custom agent
/// sidebar view (`agent.view.set` / `agent.view.clear`).
pub async fn execute_herdr_sort(
    herdr: &dyn HerdrBackend,
    mode: HerdrSortMode,
) -> Result<HerdrSortOutput, CliError> {
    let view = match mode {
        HerdrSortMode::Recent => {
            herdr
                .set_agent_view_recent(HERDR_METADATA_SOURCE, "Recent")
                .await?
        }
        HerdrSortMode::Clear => herdr.clear_agent_view(Some(HERDR_METADATA_SOURCE)).await?,
    };
    Ok(HerdrSortOutput { mode, view })
}

/// Renders a concise human confirmation for [`HerdrSortOutput`].
pub fn render_herdr_sort_output(out: &HerdrSortOutput) -> String {
    match out.mode {
        HerdrSortMode::Recent => format!(
            "Herdr sidebar sort set to Recent (state_change_seq desc; active={})\n",
            out.view.active
        ),
        HerdrSortMode::Clear => format!(
            "Herdr sidebar sort view cleared (restored config default; active={})\n",
            out.view.active
        ),
    }
}
