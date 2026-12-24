//! Timer-driven oneshot schedule runner (`qm-schedule-runner`).
//!
//! Systemd timers fire one schedule at a time (`quartermaster-schedule@.service`
//! and per-schedule `.timer` units under `systemd/`). Each invocation reads one
//! schedule definition, enforces strict active-task deduplication
//! (`schedule:<name>`), records the run watermark in `qm.schedule_runs` and
//! `qm.events`, optionally dispatches a Herdr pane via Phase 4 machinery, and
//! exits immediately. There is no resident daemon, ticker, or polling loop.

use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{Duration, SystemTime};

use qm_core::parse_rfc3339_utc;
use qm_herdr::{
    ensure_agy_trusted_workspace_for_agent, prepare_task_worktree, start_and_deliver_prompt,
    BoxFuture, HerdrBackend, HerdrError, OpenPaneRequest, ReadinessPolicy, RunningAgent,
    StartAgentRequest, WorktreePrep, DEFAULT_AGENT_START_TIMEOUT_MS,
};
use qm_store::{
    agent_name_for_task, build_pane_metadata, clean_labels, expand_home, is_valid_schedule_name,
    resolve_repo_path, resolve_role_instructions, short_title, split_schedule_acceptance,
    validate_claim_ttl, ActiveScheduleTask, ClaimTaskInput, ConfigError, CreateTaskInput,
    DispatchMode, DispatchRetrySummary, DomainError, PaneMetadataInput, PrimeData, QmConfig,
    RecordDispatchInput, RecordScheduleRunInput, ScheduleConfig, ScheduleRun, ScheduleTaskCreation,
    Store, StoreError, TaskNote, UnclaimTaskInput, WriteStore, DEFAULT_PRIME_NOTES_LIMIT,
    DEFAULT_TASK_PRIORITY, EVENT_SCHEDULE_REVIEW_HANDOFF, EVENT_SCHEDULE_STUCK_ACTIVE,
    QM_WORKER_TASK_ENV, REVIEW_STATE_ESCALATED, SCHEDULE_LABEL_PREFIX, SCHEDULE_OUTCOME_CREATED,
    SCHEDULE_OUTCOME_DISABLED, SCHEDULE_OUTCOME_DISPATCHED, SCHEDULE_OUTCOME_ERROR,
    SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
};
use serde::Serialize;
use serde_json::{json, Value};

/// Grace period after a `work` dispatch before an idle/exited worker with no
/// `READY FOR VERIFICATION` note is treated as finished and handed off to
/// independent review. Prevents premature hand-off on immediate re-runs right
/// after dispatch.
pub const DEFAULT_STUCK_WORKER_GRACE_SECS: u64 = 300;

/// Prefix for deduped task notes recorded when a scheduled task stalls and
/// cannot automatically hand off to independent review.
pub const STUCK_ACTIVE_NOTE_PREFIX: &str = "STUCK ACTIVE:";

/// Prefix written by scheduled workers when their run is complete and ready
/// for independent review / coordinator close.
pub const READY_FOR_VERIFICATION_PREFIX: &str = "READY FOR VERIFICATION";

/// Unified error type for `qm-schedule-runner`.
#[derive(Debug)]
pub enum RunnerError {
    Store(StoreError),
    Herdr(HerdrError),
}

impl fmt::Display for RunnerError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Store(err) => write!(f, "{err}"),
            Self::Herdr(err) => write!(f, "{err}"),
        }
    }
}

impl std::error::Error for RunnerError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Store(err) => Some(err),
            Self::Herdr(err) => Some(err),
        }
    }
}

impl From<StoreError> for RunnerError {
    fn from(err: StoreError) -> Self {
        Self::Store(err)
    }
}

impl From<DomainError> for RunnerError {
    fn from(err: DomainError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<ConfigError> for RunnerError {
    fn from(err: ConfigError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<HerdrError> for RunnerError {
    fn from(err: HerdrError) -> Self {
        Self::Herdr(err)
    }
}

/// Thin seam for preparing a git worktree for worktree-backed schedules.
pub trait ScheduleWorktreePreparer: Send + Sync {
    fn prepare(
        &self,
        repo_path: &Path,
        worktree_root: &Path,
        branch_prefix: &str,
        base_branch: &str,
        task_id: &str,
        task_title: &str,
    ) -> Result<WorktreePrep, HerdrError>;
}

/// Default git-backed worktree preparer delegating to `qm-herdr`.
#[derive(Debug, Default, Clone, Copy)]
pub struct GitScheduleWorktrees;

impl ScheduleWorktreePreparer for GitScheduleWorktrees {
    fn prepare(
        &self,
        repo_path: &Path,
        worktree_root: &Path,
        branch_prefix: &str,
        base_branch: &str,
        task_id: &str,
        task_title: &str,
    ) -> Result<WorktreePrep, HerdrError> {
        prepare_task_worktree(
            repo_path,
            worktree_root,
            branch_prefix,
            base_branch,
            task_id,
            task_title,
        )
    }
}

/// Outcome summary returned by [`ReviewStarter::start_review`].
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ReviewStartSummary {
    pub outcome: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub round: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_actor: Option<String>,
}

/// Thin async seam for launching an independent review hand-off when a
/// scheduled worker has finished its turn and left its task non-closed.
pub trait ReviewStarter: Send + Sync {
    fn start_review<'a>(
        &'a self,
        task_id: &'a str,
        requested_by: &'a str,
    ) -> BoxFuture<'a, Result<ReviewStartSummary, String>>;
}

/// Default [`ReviewStarter`] invoking `quartermaster-rs review start`
/// (preferring a sibling binary alongside the current executable).
#[derive(Debug, Default, Clone, Copy)]
pub struct CliReviewStarter;

impl ReviewStarter for CliReviewStarter {
    fn start_review<'a>(
        &'a self,
        task_id: &'a str,
        requested_by: &'a str,
    ) -> BoxFuture<'a, Result<ReviewStartSummary, String>> {
        let task_id = task_id.to_string();
        let requested_by = requested_by.to_string();
        Box::pin(async move {
            let bin = resolve_quartermaster_bin();
            let output = Command::new(&bin)
                .args([
                    "review",
                    "start",
                    &task_id,
                    "--allow-idle-worker",
                    "--json",
                    "--actor",
                    &requested_by,
                ])
                .output()
                .map_err(|err| format!("failed to spawn {}: {err}", bin.display()))?;
            if !output.status.success() {
                let stderr = String::from_utf8_lossy(&output.stderr).trim().to_string();
                let stdout = String::from_utf8_lossy(&output.stdout).trim().to_string();
                let detail = if !stderr.is_empty() { stderr } else { stdout };
                return Err(format!(
                    "quartermaster-rs review start {task_id} exited {}: {detail}",
                    output.status
                ));
            }
            parse_review_start_json(&output.stdout)
        })
    }
}

fn resolve_quartermaster_bin() -> PathBuf {
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() {
            let sibling = dir.join("quartermaster-rs");
            if sibling.is_file() {
                return sibling;
            }
        }
    }
    PathBuf::from("quartermaster-rs")
}

/// Parses the JSON stdout of `quartermaster-rs review start --json`.
pub fn parse_review_start_json(stdout: &[u8]) -> Result<ReviewStartSummary, String> {
    let value: Value = serde_json::from_slice(stdout)
        .map_err(|err| format!("invalid review start JSON output: {err}"))?;
    let outcome = value
        .get("outcome")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| "review start JSON output missing 'outcome'".to_string())?
        .to_string();
    Ok(ReviewStartSummary {
        outcome,
        round: value
            .get("round")
            .and_then(Value::as_i64)
            .and_then(|n| i32::try_from(n).ok()),
        agent_name: value
            .get("agent_name")
            .and_then(Value::as_str)
            .map(ToString::to_string),
        reviewer_actor: value
            .get("reviewer_actor")
            .and_then(Value::as_str)
            .map(ToString::to_string),
    })
}

/// Parameters for running one schedule once.
#[derive(Debug, Clone)]
pub struct ScheduleRunRequest {
    pub name: String,
    pub dry_run: bool,
    pub force: bool,
    pub agent: Option<String>,
    pub model: Option<String>,
    pub no_dispatch: bool,
    pub focus: bool,
    pub actor: Option<String>,
    pub ttl_seconds: Option<i64>,
    pub notes_limit: i64,
    /// Optional override for the idle/exited worker grace period (seconds).
    pub stuck_worker_grace_secs: Option<u64>,
}

impl Default for ScheduleRunRequest {
    fn default() -> Self {
        Self {
            name: String::new(),
            dry_run: false,
            force: false,
            agent: None,
            model: None,
            no_dispatch: false,
            focus: false,
            actor: None,
            ttl_seconds: None,
            notes_limit: DEFAULT_PRIME_NOTES_LIMIT,
            stuck_worker_grace_secs: None,
        }
    }
}

/// Resolved schedule definition ready for dry-run or live execution.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ResolvedSchedule {
    pub name: String,
    pub enabled: bool,
    pub title: String,
    pub description: String,
    pub acceptance_criteria: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description_file: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub role: Option<String>,
    pub priority: i32,
    pub labels: Vec<String>,
    pub auto_dispatch: bool,
    pub uses_worktree: bool,
    pub agent_kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
}

/// Structured result returned by one schedule runner execution.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ScheduleRunOutput {
    pub name: String,
    pub outcome: String,
    pub dry_run: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub active_task: Option<ActiveScheduleTask>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_kind: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub workspace_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pane_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub workdir: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub run: Option<ScheduleRun>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    #[serde(default, skip_serializing_if = "DispatchRetrySummary::is_empty")]
    pub retries: DispatchRetrySummary,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub handoff: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub stuck_alert: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub review_outcome: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub review_agent_name: Option<String>,
}

fn is_false(b: &bool) -> bool {
    !*b
}

impl ScheduleRunOutput {
    fn base(
        name: String,
        outcome: &str,
        dry_run: bool,
        agent_kind: Option<String>,
        model: Option<String>,
    ) -> Self {
        Self {
            name,
            outcome: outcome.to_string(),
            dry_run,
            task_id: None,
            active_task: None,
            agent_name: None,
            agent_kind,
            model,
            workspace_id: None,
            pane_id: None,
            workdir: None,
            branch: None,
            run: None,
            reason: None,
            retries: DispatchRetrySummary::default(),
            handoff: None,
            stuck_alert: false,
            review_outcome: None,
            review_agent_name: None,
        }
    }
}

/// Resolves one named schedule definition from `[schedules.<name>]` in `cfg`
/// (with fallback to `<schedules_dir>/<name>.md` when not declared in `config.toml`).
pub fn resolve_schedule_definition(
    cfg: &QmConfig,
    schedules_dir: &Path,
    req: &ScheduleRunRequest,
) -> Result<ResolvedSchedule, RunnerError> {
    let name = req.name.trim();
    if !is_valid_schedule_name(name) {
        return Err(DomainError::InvalidInput(format!(
            "invalid schedule name {name:?} (expected ^[a-z0-9][a-z0-9_-]*$)"
        ))
        .into());
    }

    let (sc, fallback_file) = match cfg.schedules.get(name) {
        Some(sc) => (sc.clone(), None),
        None => {
            let candidate = schedules_dir.join(format!("{name}.md"));
            if !candidate.is_file() {
                return Err(StoreError::NotFound(format!(
                    "schedule {name:?} is not configured in config.toml and {} does not exist",
                    candidate.display()
                ))
                .into());
            }
            let sc = ScheduleConfig {
                enabled: true,
                description_file: Some(candidate.display().to_string()),
                auto_dispatch: true,
                ..ScheduleConfig::default()
            };
            (sc, Some(candidate))
        }
    };

    let mut desc_parts: Vec<String> = Vec::new();
    if let Some(inline) = sc
        .description
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        desc_parts.push(inline.to_string());
    }

    let desc_file_path: Option<PathBuf> = match sc
        .description_file
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => Some(expand_home(raw)?),
        None => fallback_file,
    };

    let mut file_first_line: Option<String> = None;
    if let Some(ref p) = desc_file_path {
        let raw = fs::read_to_string(p).map_err(|source| StoreError::Io {
            path: p.clone(),
            source,
        })?;
        file_first_line = raw
            .lines()
            .map(str::trim)
            .find(|l| !l.is_empty())
            .map(|l| l.trim_start_matches('#').trim().to_string())
            .filter(|l| !l.is_empty());
        let trimmed = raw.trim();
        if !trimmed.is_empty() {
            desc_parts.push(trimmed.to_string());
        }
    }

    let combined_markdown = desc_parts.join("\n\n");
    let (description, acceptance_criteria) = split_schedule_acceptance(&combined_markdown);

    let title = sc
        .title
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
        .or(file_first_line)
        .unwrap_or_else(|| format!("Scheduled mission: {name}"));

    let role = sc
        .role
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);
    let repo = sc
        .repo
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);
    let priority = sc.priority.unwrap_or(DEFAULT_TASK_PRIORITY);
    if !(0..=4).contains(&priority) {
        return Err(DomainError::InvalidInput(format!(
            "schedule {name} has invalid priority {priority} (expected 0-4)"
        ))
        .into());
    }

    let mut raw_labels = vec![format!("{SCHEDULE_LABEL_PREFIX}{name}")];
    if let Some(ref r) = role {
        raw_labels.push(format!("role:{r}"));
    }
    if let Some(ref lock) = sc.lock.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        raw_labels.push(format!("lock:{lock}"));
    }
    raw_labels.extend(sc.labels.iter().cloned());
    let labels = clean_labels(&raw_labels)?;

    let agent_kind =
        cfg.resolve_agent_for_role(req.agent.as_deref(), sc.agent.as_deref(), role.as_deref())?;
    let model =
        cfg.resolve_model_for_role(req.model.as_deref(), sc.model.as_deref(), role.as_deref());
    let uses_worktree = cfg.role_uses_worktree(role.as_deref());

    Ok(ResolvedSchedule {
        name: name.to_string(),
        enabled: sc.enabled,
        title,
        description,
        acceptance_criteria,
        description_file: desc_file_path.map(|p| p.display().to_string()),
        repo,
        role,
        priority,
        labels,
        auto_dispatch: sc.auto_dispatch && !req.no_dispatch,
        uses_worktree,
        agent_kind,
        model,
    })
}

/// Strictly read-only dry-run preview of one schedule run (mutates nothing in
/// Postgres, git, or Herdr).
pub async fn execute_schedule_dry_run(
    store: &Store,
    cfg: &QmConfig,
    schedules_dir: &Path,
    req: &ScheduleRunRequest,
) -> Result<ScheduleRunOutput, RunnerError> {
    if let Some(ttl) = req.ttl_seconds {
        validate_claim_ttl(ttl)?;
    }
    let sched = resolve_schedule_definition(cfg, schedules_dir, req)?;
    if !sched.enabled && !req.force {
        let mut out = ScheduleRunOutput::base(
            sched.name,
            SCHEDULE_OUTCOME_DISABLED,
            true,
            Some(sched.agent_kind),
            sched.model,
        );
        out.reason = Some("schedule is disabled in config (pass --force to override)".to_string());
        return Ok(out);
    }

    if let Some(active) = store.find_active_schedule_task(&sched.name).await? {
        let mut out = ScheduleRunOutput::base(
            sched.name.clone(),
            SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
            true,
            Some(sched.agent_kind),
            sched.model,
        );
        out.task_id = Some(active.id.clone());
        out.reason = Some(format!(
            "active task {} ({}) already carries {}{}",
            active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
        ));
        out.active_task = Some(active);
        return Ok(out);
    }

    let (outcome, reason) = if sched.auto_dispatch {
        (
            SCHEDULE_OUTCOME_DISPATCHED,
            format!(
                "would create task {:?} and dispatch {} ({})",
                sched.title,
                sched.agent_kind,
                if sched.uses_worktree {
                    "git worktree"
                } else {
                    "isolated role dir"
                }
            ),
        )
    } else {
        (
            SCHEDULE_OUTCOME_CREATED,
            format!("would create open task {:?}", sched.title),
        )
    };

    let mut out = ScheduleRunOutput::base(
        sched.name,
        outcome,
        true,
        Some(sched.agent_kind),
        sched.model,
    );
    out.reason = Some(reason);
    Ok(out)
}

/// Runs one schedule once:
///
/// 1. Resolves schedule definition and checks `enabled`.
/// 2. Atomically enforces strict active-task deduplication (`schedule:<name>`).
/// 3. Creates the task (splitting `## Acceptance` into `acceptance_criteria`).
/// 4. When `auto_dispatch` is true (and `--no-dispatch` is false), claims the
///    task, prepares its working directory (worktree or isolated worktree-free
///    role dir), launches a Herdr pane with `QUARTERMASTER_TASK=<id>` armed,
///    delivers the prime brief, and records `task.dispatched`.
/// 5. Records the final outcome in `qm.schedule_runs` + `qm.events`, then exits.
#[allow(clippy::too_many_arguments)]
pub async fn execute_schedule_run(
    writer: &WriteStore,
    cfg: &QmConfig,
    schedules_dir: &Path,
    state_dir: &Path,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn ScheduleWorktreePreparer,
    reviews: &dyn ReviewStarter,
    req: &ScheduleRunRequest,
) -> Result<ScheduleRunOutput, RunnerError> {
    execute_schedule_run_with_policy(
        writer,
        cfg,
        schedules_dir,
        state_dir,
        worktree_root,
        herdr,
        worktrees,
        reviews,
        req,
        ReadinessPolicy::from_env(),
    )
    .await
}

/// Variant of [`execute_schedule_run`] accepting an explicit [`ReadinessPolicy`].
#[allow(clippy::too_many_arguments)]
pub async fn execute_schedule_run_with_policy(
    writer: &WriteStore,
    cfg: &QmConfig,
    schedules_dir: &Path,
    state_dir: &Path,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn ScheduleWorktreePreparer,
    reviews: &dyn ReviewStarter,
    req: &ScheduleRunRequest,
    readiness: ReadinessPolicy,
) -> Result<ScheduleRunOutput, RunnerError> {
    if req.notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("--notes-limit must be non-negative".to_string()).into(),
        );
    }
    if let Some(ttl) = req.ttl_seconds {
        validate_claim_ttl(ttl)?;
    }

    let sched = resolve_schedule_definition(cfg, schedules_dir, req)?;
    let runner_actor = req
        .actor
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
        .unwrap_or_else(|| format!("schedule:{}", sched.name));

    if !sched.enabled && !req.force {
        let run = writer
            .record_schedule_run(&RecordScheduleRunInput {
                name: sched.name.clone(),
                outcome: SCHEDULE_OUTCOME_DISABLED.to_string(),
                task_id: None,
                state_json: json!({ "disabled": true }),
                actor: runner_actor,
                now: None,
            })
            .await?;
        let mut out = ScheduleRunOutput::base(
            sched.name,
            SCHEDULE_OUTCOME_DISABLED,
            false,
            Some(sched.agent_kind),
            sched.model,
        );
        out.task_id = run.last_task_id.clone();
        out.run = Some(run);
        out.reason = Some("schedule is disabled in config (pass --force to override)".to_string());
        return Ok(out);
    }

    // Atomically enforce active-task dedup and create the scheduled task.
    let creation = writer
        .create_schedule_task_if_none_active(
            &sched.name,
            &CreateTaskInput {
                title: sched.title.clone(),
                description: sched.description.clone(),
                design: String::new(),
                acceptance_criteria: sched.acceptance_criteria.clone(),
                issue_type: None,
                task_kind: None,
                priority: Some(sched.priority),
                repo: sched.repo.clone(),
                parent: None,
                claimed_by: None,
                labels: sched.labels.clone(),
                blocked_by: Vec::new(),
                actor: runner_actor.clone(),
                explicit_id: None,
            },
            None,
        )
        .await?;

    let task = match creation {
        ScheduleTaskCreation::SkippedActive { active, run } => {
            return handle_skipped_active(
                writer,
                herdr,
                reviews,
                &sched,
                active,
                run,
                &runner_actor,
                Duration::from_secs(
                    req.stuck_worker_grace_secs
                        .unwrap_or(DEFAULT_STUCK_WORKER_GRACE_SECS),
                ),
            )
            .await;
        }
        ScheduleTaskCreation::Created(task) => *task,
    };

    if !sched.auto_dispatch {
        let run = writer
            .record_schedule_run(&RecordScheduleRunInput {
                name: sched.name.clone(),
                outcome: SCHEDULE_OUTCOME_CREATED.to_string(),
                task_id: Some(task.id.clone()),
                state_json: json!({
                    "auto_dispatch": false,
                    "role": sched.role,
                    "repo": sched.repo,
                }),
                actor: runner_actor,
                now: None,
            })
            .await?;
        let mut out = ScheduleRunOutput::base(
            sched.name,
            SCHEDULE_OUTCOME_CREATED,
            false,
            Some(sched.agent_kind),
            sched.model,
        );
        out.task_id = Some(task.id);
        out.run = Some(run);
        out.reason = Some("created open task (auto_dispatch disabled)".to_string());
        return Ok(out);
    }

    // Dispatch into a Herdr pane using Phase 4 claim/worktree/Herdr semantics.
    let worker_actor = sched.agent_kind.clone();
    let agent_name = agent_name_for_task(&task.id);
    let claim_res = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: worker_actor.clone(),
            ttl_seconds: req.ttl_seconds,
            now: None,
        })
        .await?;

    let launch_res = launch_scheduled_task(
        writer,
        cfg,
        state_dir,
        worktree_root,
        herdr,
        worktrees,
        &sched,
        &task.id,
        &task.title,
        &worker_actor,
        &agent_name,
        claim_res.fencing,
        req.focus,
        req.notes_limit,
        readiness,
    )
    .await;

    match launch_res {
        Ok(dispatched) => {
            let mut state_json = json!({
                "agent_name": dispatched.agent_name,
                "agent_kind": dispatched.agent_kind,
                "model": dispatched.model,
                "workspace_id": dispatched.workspace_id,
                "pane_id": dispatched.pane_id,
                "workdir": dispatched.workdir,
                "branch": dispatched.branch,
                "role": sched.role,
                "uses_worktree": sched.uses_worktree,
            });
            if !dispatched.retries.is_empty() {
                if let Some(obj) = state_json.as_object_mut() {
                    obj.insert("retries".to_string(), json!(dispatched.retries));
                }
            }
            let run = writer
                .record_schedule_run(&RecordScheduleRunInput {
                    name: sched.name.clone(),
                    outcome: SCHEDULE_OUTCOME_DISPATCHED.to_string(),
                    task_id: Some(task.id.clone()),
                    state_json,
                    actor: runner_actor,
                    now: None,
                })
                .await?;
            let mut out = ScheduleRunOutput::base(
                sched.name,
                SCHEDULE_OUTCOME_DISPATCHED,
                false,
                Some(dispatched.agent_kind),
                dispatched.model,
            );
            out.task_id = Some(task.id);
            out.agent_name = Some(dispatched.agent_name);
            out.workspace_id = Some(dispatched.workspace_id);
            out.pane_id = Some(dispatched.pane_id);
            out.workdir = Some(dispatched.workdir);
            out.branch = if dispatched.branch.is_empty() {
                None
            } else {
                Some(dispatched.branch)
            };
            out.run = Some(run);
            out.retries = dispatched.retries;
            Ok(out)
        }
        Err(ScheduleLaunchError { err, retries }) => {
            let err = *err;
            if claim_res.acquired_new_claim {
                let _ = writer
                    .unclaim_task(&UnclaimTaskInput {
                        task_id: task.id.clone(),
                        actor: worker_actor,
                        expected_fencing: Some(claim_res.fencing),
                    })
                    .await;
            }
            let mut state_json = json!({
                "error": err.to_string(),
            });
            if !retries.is_empty() {
                if let Some(obj) = state_json.as_object_mut() {
                    obj.insert("retries".to_string(), json!(retries));
                }
            }
            let _ = writer
                .record_schedule_run(&RecordScheduleRunInput {
                    name: sched.name.clone(),
                    outcome: SCHEDULE_OUTCOME_ERROR.to_string(),
                    task_id: Some(task.id.clone()),
                    state_json,
                    actor: runner_actor,
                    now: None,
                })
                .await;
            Err(err)
        }
    }
}

struct ScheduleLaunchError {
    err: Box<RunnerError>,
    retries: DispatchRetrySummary,
}

impl<E: Into<RunnerError>> From<E> for ScheduleLaunchError {
    fn from(err: E) -> Self {
        Self {
            err: Box::new(err.into()),
            retries: DispatchRetrySummary::default(),
        }
    }
}

struct DispatchedSchedulePane {
    agent_name: String,
    agent_kind: String,
    model: Option<String>,
    workspace_id: String,
    pane_id: String,
    workdir: String,
    branch: String,
    retries: DispatchRetrySummary,
}

#[allow(clippy::too_many_arguments)]
async fn launch_scheduled_task(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn ScheduleWorktreePreparer,
    sched: &ResolvedSchedule,
    task_id: &str,
    task_title: &str,
    worker_actor: &str,
    agent_name: &str,
    fencing: i64,
    focus: bool,
    notes_limit: i64,
    readiness: ReadinessPolicy,
) -> Result<DispatchedSchedulePane, ScheduleLaunchError> {
    let (workdir, branch, readonly_repo_ref) = if sched.uses_worktree {
        let (_label, repo_path) = resolve_repo_path(cfg, sched.repo.as_deref())?;
        if !repo_path.is_dir() {
            return Err(HerdrError::InvalidInput(format!(
                "configured repository path for schedule {} does not exist: {}",
                sched.name,
                repo_path.display()
            ))
            .into());
        }
        let wt = worktrees.prepare(
            &repo_path,
            worktree_root,
            cfg.branch_prefix(),
            cfg.base_branch(),
            task_id,
            task_title,
        )?;
        (wt.path.to_string_lossy().to_string(), wt.branch, None)
    } else {
        let dir = state_dir.join("roles").join(agent_name);
        fs::create_dir_all(&dir).map_err(|source| StoreError::Io {
            path: dir.clone(),
            source,
        })?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = fs::set_permissions(&dir, fs::Permissions::from_mode(0o700));
        }
        let repo_ref = sched
            .repo
            .as_deref()
            .and_then(|key| resolve_repo_path(cfg, Some(key)).ok())
            .map(|(_, p)| p.display().to_string());
        (dir.to_string_lossy().to_string(), String::new(), repo_ref)
    };

    // Seed `agy` folder trust for the exact working directory before opening
    // the pane or starting the agent. Non-`agy` kinds are a no-op.
    ensure_agy_trusted_workspace_for_agent(&sched.agent_kind, Path::new(&workdir), None)?;

    // Render prime snapshot AS the worker (with QUARTERMASTER_TASK=<id> armed).
    let prime_data = writer
        .task_prime_data(task_id, notes_limit, Some(task_id))
        .await?;
    let role_instructions = match sched.role.as_deref() {
        Some(role) => resolve_role_instructions(cfg, role).map_err(StoreError::from)?,
        None => None,
    };
    let brief_text = render_schedule_brief(
        sched,
        &prime_data,
        &workdir,
        &branch,
        readonly_repo_ref.as_deref(),
        role_instructions.as_deref(),
        fencing,
    );

    let mut pane_env = cfg.agent_env(&sched.agent_kind);
    pane_env.insert("QUARTERMASTER_ACTOR".to_string(), worker_actor.to_string());
    if let Some(ref role) = sched.role {
        pane_env.insert("QUARTERMASTER_ROLE".to_string(), role.clone());
    }
    // Unconditionally arm the Phase 3 worker attestation fence.
    pane_env.insert(QM_WORKER_TASK_ENV.to_string(), task_id.to_string());

    let opened = herdr
        .open_or_reuse_pane(&OpenPaneRequest {
            worktree_path: workdir.clone(),
            agent_name: agent_name.to_string(),
            tab_label: short_title(task_title, 34),
            env: pane_env,
            focus,
        })
        .await?;

    let args = cfg.agent_args(&sched.agent_kind, sched.model.as_deref());
    let start_req = StartAgentRequest {
        agent_name: agent_name.to_string(),
        kind: sched.agent_kind.clone(),
        pane_id: opened.pane_id.clone(),
        args,
        timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
    };
    let launch_outcome = start_and_deliver_prompt(herdr, &start_req, &brief_text, readiness)
        .await
        .map_err(|launch_err| ScheduleLaunchError {
            err: Box::new(launch_err.error.into()),
            retries: launch_err.retries,
        })?;

    let _record = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task_id.to_string(),
            actor: worker_actor.to_string(),
            agent_name: agent_name.to_string(),
            agent_kind: sched.agent_kind.clone(),
            model: sched.model.clone(),
            mode: DispatchMode::Work,
            workspace_id: opened.workspace_id.clone(),
            pane_id: opened.pane_id.clone(),
            tab_id: opened.tab_id.clone(),
            worktree_path: workdir.clone(),
            branch: branch.clone(),
            claim_fencing: fencing,
            retries: launch_outcome.retries.clone(),
            now: None,
        })
        .await?;

    let pane_meta = build_pane_metadata(&PaneMetadataInput {
        task_id: &prime_data.id,
        title: &prime_data.title,
        status: &prime_data.status,
        repo: prime_data.repo.as_deref(),
        mode: Some(DispatchMode::Work),
        is_held: prime_data.hold_active,
        review_round: None,
        display_agent: Some(agent_name),
    });
    let _ = herdr
        .report_pane_metadata(&opened.pane_id, &pane_meta)
        .await;

    Ok(DispatchedSchedulePane {
        agent_name: agent_name.to_string(),
        agent_kind: sched.agent_kind.clone(),
        model: sched.model.clone(),
        workspace_id: opened.workspace_id,
        pane_id: opened.pane_id,
        workdir,
        branch,
        retries: launch_outcome.retries,
    })
}

fn render_schedule_brief(
    sched: &ResolvedSchedule,
    data: &PrimeData,
    workdir: &str,
    branch: &str,
    readonly_repo_ref: Option<&str>,
    role_instructions: Option<&str>,
    fencing: i64,
) -> String {
    use std::fmt::Write as _;

    let mut out = String::new();
    let _ = writeln!(
        out,
        "You have been dispatched by systemd schedule `{}` for task {}: {}",
        sched.name,
        data.id,
        data.title.split_whitespace().collect::<Vec<_>>().join(" ")
    );
    if !branch.is_empty() {
        let _ = writeln!(
            out,
            "Claimed for you (fencing {fencing}). Worktree: {workdir} (branch {branch})."
        );
    } else {
        let _ = writeln!(
            out,
            "Claimed for you (fencing {fencing}). Working directory: {workdir} (isolated role dir; no worktree or branch)."
        );
        if let Some(repo_ref) = readonly_repo_ref {
            let _ = writeln!(
                out,
                "Configured repository (read-only reference only): {repo_ref}."
            );
        }
    }
    let _ = writeln!(
        out,
        "{QM_WORKER_TASK_ENV}={} is set in this pane's environment (worker attestation fence armed; attestation is operator-only).",
        data.id
    );
    let _ = writeln!(
        out,
        "\nRun `quartermaster-rs prime {}` at any time to refresh this brief.",
        data.id
    );
    if let Some(instr) = role_instructions.filter(|s| !s.trim().is_empty()) {
        let role_name = sched.role.as_deref().unwrap_or("role");
        let _ = writeln!(
            out,
            "\n## Role instructions ({role_name})\n{}",
            instr.trim_end()
        );
    }
    if !data.description.trim().is_empty() {
        let _ = writeln!(out, "\n## Mission\n{}", data.description.trim_end());
    }
    let _ = writeln!(
        out,
        "\n## Acceptance criteria ({})",
        data.criteria.criteria.len()
    );
    for (idx, c) in data.criteria.criteria.iter().enumerate() {
        let _ = writeln!(out, "{}. {c}", idx + 1);
    }
    let _ = writeln!(out, "\nCriteria digest: {}", data.criteria_digest);
    let _ = writeln!(out, "Context digest:  {}", data.context_digest);
    let _ = writeln!(
        out,
        "\nWhen finished, record evidence notes (`quartermaster-rs note {} \"...\"`).\n\
         - If operator input or a human decision is needed, record the question in a note and run `quartermaster-rs status {} needs_me`.\n\
         - Otherwise, leave a `{READY_FOR_VERIFICATION_PREFIX}: <evidence summary>` note for independent review / coordinator close. Do NOT attempt self-review with `close --eval`, do NOT call `close --attest`, and do NOT run `review start` while this pane is working.\n\
         - Independent review starts automatically on the next schedule evaluation (or via the coordinator) once this worker pane is idle or exited.",
        data.id, data.id
    );
    out
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum WorkerPaneState {
    Exited,
    IdleOrDone,
    Blocked,
    Working,
}

impl WorkerPaneState {
    fn as_str(self) -> &'static str {
        match self {
            Self::Exited => "exited",
            Self::IdleOrDone => "idle",
            Self::Blocked => "blocked",
            Self::Working => "working",
        }
    }
}

fn classify_worker_status(running: Option<&RunningAgent>) -> WorkerPaneState {
    let Some(agent) = running else {
        return WorkerPaneState::Exited;
    };
    match agent.status.trim().to_ascii_lowercase().as_str() {
        "stopped" | "failed" | "exited" | "dead" => WorkerPaneState::Exited,
        "idle" | "done" | "completed" => WorkerPaneState::IdleOrDone,
        "blocked" => WorkerPaneState::Blocked,
        _ => WorkerPaneState::Working,
    }
}

fn is_live_reviewer_status(status: &str) -> bool {
    !matches!(
        status.trim().to_ascii_lowercase().as_str(),
        "stopped" | "failed" | "exited" | "dead"
    )
}

fn has_ready_for_verification_note(notes: &[TaskNote]) -> bool {
    notes.iter().any(|note| {
        note.body.lines().any(|line| {
            let trimmed = line.trim().trim_start_matches(['#', '-', '*', ' ']);
            trimmed
                .to_ascii_uppercase()
                .starts_with(READY_FOR_VERIFICATION_PREFIX)
        })
    })
}

fn dispatch_elapsed(dispatched_at: &str, now: SystemTime) -> Option<Duration> {
    let ts = parse_rfc3339_utc(dispatched_at).ok()?;
    now.duration_since(ts).ok()
}

fn skipped_active_output(
    sched: &ResolvedSchedule,
    active: ActiveScheduleTask,
    run: ScheduleRun,
    reason: String,
) -> ScheduleRunOutput {
    let mut out = ScheduleRunOutput::base(
        sched.name.clone(),
        SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
        false,
        Some(sched.agent_kind.clone()),
        sched.model.clone(),
    );
    out.task_id = Some(active.id.clone());
    out.active_task = Some(active);
    out.run = Some(run);
    out.reason = Some(reason);
    out
}

#[allow(clippy::too_many_arguments)]
async fn emit_stuck_alert(
    writer: &WriteStore,
    sched: &ResolvedSchedule,
    active: ActiveScheduleTask,
    runner_actor: &str,
    reason_code: &str,
    detail: String,
    worker_status: Option<&str>,
    has_ready_note: bool,
    add_note: bool,
) -> Result<ScheduleRunOutput, RunnerError> {
    let state_json = json!({
        "active_task_id": active.id,
        "active_status": active.status,
        "handoff": "stuck_alert",
        "stuck_alert": true,
        "stuck_reason": reason_code,
        "stuck_detail": detail,
        "worker_status": worker_status,
        "has_ready_note": has_ready_note,
    });
    let run = writer
        .record_schedule_run(&RecordScheduleRunInput {
            name: sched.name.clone(),
            outcome: SCHEDULE_OUTCOME_SKIPPED_ACTIVE.to_string(),
            task_id: Some(active.id.clone()),
            state_json: state_json.clone(),
            actor: runner_actor.to_string(),
            now: None,
        })
        .await?;
    writer
        .record_schedule_event(
            EVENT_SCHEDULE_STUCK_ACTIVE,
            &sched.name,
            runner_actor,
            &state_json,
            None,
        )
        .await?;

    if add_note {
        let marker = format!("{STUCK_ACTIVE_NOTE_PREFIX} [{reason_code}]");
        let existing_notes = writer.list_notes(&active.id).await?;
        let already_noted = existing_notes
            .iter()
            .any(|n| n.body.trim_start().starts_with(&marker));
        if !already_noted {
            // Keep alert notes free of PR:/RUN:/RAN: evidence pointers so they
            // do not perturb verification context digests.
            let note_body = format!("{marker} schedule `{}`: {detail}", sched.name);
            let _ = writer.add_note(&active.id, runner_actor, &note_body).await;
        }
    }

    eprintln!(
        "WARNING: schedule {} stuck on active task {} [{reason_code}]: {detail}",
        sched.name, active.id
    );

    let mut out = skipped_active_output(
        sched,
        active,
        run,
        format!("stuck active [{reason_code}]: {detail}"),
    );
    out.handoff = Some("stuck_alert".to_string());
    out.stuck_alert = true;
    Ok(out)
}

#[allow(clippy::too_many_arguments)]
async fn handle_skipped_active(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    reviews: &dyn ReviewStarter,
    sched: &ResolvedSchedule,
    active: ActiveScheduleTask,
    run: ScheduleRun,
    runner_actor: &str,
    grace_period: Duration,
) -> Result<ScheduleRunOutput, RunnerError> {
    if active.status != "in_progress" {
        return Ok(skipped_active_output(
            sched,
            active.clone(),
            run,
            format!(
                "active task {} ({}) already carries {}{}",
                active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
            ),
        ));
    }

    // 1. If the task is awaiting operator-only attestation, alert loudly
    //    without touching task notes (preserving context_digest).
    if let Ok(vstate) = writer.task_verification_state(&active.id).await {
        if vstate.pending_attestation.is_some() {
            return emit_stuck_alert(
                writer,
                sched,
                active,
                runner_actor,
                "awaiting_operator_attestation",
                "latest verification evaluation is unverifiable and awaits operator close --attest"
                    .to_string(),
                None,
                false,
                false,
            )
            .await;
        }
    }

    // 2. If the review loop escalated, surface an explicit stuck-active alert.
    if let Some(lp) = writer.review_loop(&active.id).await? {
        if lp.state == REVIEW_STATE_ESCALATED {
            let why = if lp.escalated_why.trim().is_empty() {
                "review loop escalated".to_string()
            } else {
                lp.escalated_why
            };
            return emit_stuck_alert(
                writer,
                sched,
                active,
                runner_actor,
                "review_escalated",
                format!("review loop is escalated ({why}); operator action required"),
                None,
                false,
                true,
            )
            .await;
        }
    }

    // 3. Do not double-spawn if a fresh reviewer is already live in Herdr.
    if let Some(verify_disp) = writer
        .latest_dispatch_by_mode(&active.id, DispatchMode::Verify)
        .await?
    {
        if let Ok(Some(running_rev)) = herdr
            .find_running_agent(&verify_disp.agent_name, Some(&verify_disp.pane_id))
            .await
        {
            if is_live_reviewer_status(&running_rev.status) {
                let mut out = skipped_active_output(
                    sched,
                    active.clone(),
                    run,
                    format!(
                        "active task {} has live reviewer {} ({})",
                        active.id, running_rev.name, running_rev.status
                    ),
                );
                out.handoff = Some("reviewer_already_running".to_string());
                out.review_agent_name = Some(running_rev.name);
                return Ok(out);
            }
        }
    }

    let notes = writer.list_notes(&active.id).await?;
    let has_ready_note = has_ready_for_verification_note(&notes);
    let work_dispatch = writer
        .latest_dispatch_by_mode(&active.id, DispatchMode::Work)
        .await?;
    let worker_agent_name = work_dispatch
        .as_ref()
        .map(|d| d.agent_name.clone())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| agent_name_for_task(&active.id));
    let work_pane = work_dispatch.as_ref().map(|d| d.pane_id.as_str());

    let running = match herdr
        .find_running_agent(&worker_agent_name, work_pane)
        .await
    {
        Ok(running) => running,
        Err(err) => {
            if has_ready_note {
                return emit_stuck_alert(
                    writer,
                    sched,
                    active,
                    runner_actor,
                    "herdr_unavailable",
                    format!(
                        "task has {READY_FOR_VERIFICATION_PREFIX} note but Herdr status check failed: {err}"
                    ),
                    None,
                    true,
                    true,
                )
                .await;
            }
            eprintln!(
                "WARNING: schedule {} could not inspect Herdr status for active task {}: {err}",
                sched.name, active.id
            );
            return Ok(skipped_active_output(
                sched,
                active.clone(),
                run,
                format!(
                    "active task {} ({}) already carries {}{} (herdr check failed: {err})",
                    active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
                ),
            ));
        }
    };

    let worker_state = classify_worker_status(running.as_ref());
    match worker_state {
        WorkerPaneState::Working => {
            return Ok(skipped_active_output(
                sched,
                active.clone(),
                run,
                format!(
                    "active task {} worker {} is still working",
                    active.id, worker_agent_name
                ),
            ));
        }
        WorkerPaneState::Blocked => {
            return emit_stuck_alert(
                writer,
                sched,
                active,
                runner_actor,
                "worker_blocked",
                format!("worker {worker_agent_name} is blocked in Herdr pane and needs attention"),
                Some(worker_state.as_str()),
                has_ready_note,
                true,
            )
            .await;
        }
        WorkerPaneState::IdleOrDone | WorkerPaneState::Exited => {}
    }

    let past_grace = work_dispatch
        .as_ref()
        .and_then(|d| dispatch_elapsed(&d.dispatched_at, SystemTime::now()))
        .is_some_and(|elapsed| elapsed >= grace_period);

    if !has_ready_note && !past_grace {
        return Ok(skipped_active_output(
            sched,
            active.clone(),
            run,
            format!(
                "active task {} ({}) already carries {}{}",
                active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
            ),
        ));
    }

    // Worker has finished (explicit READY note or idle/exited past grace period):
    // trigger independent review hand-off without disturbing the worker claim.
    match reviews.start_review(&active.id, runner_actor).await {
        Ok(summary) => {
            let outcome = summary.outcome.as_str();
            match outcome {
                "dispatched" | "reviewer_already_running" | "recorded" => {
                    let handoff = format!("review_{outcome}");
                    let state_json = json!({
                        "active_task_id": active.id,
                        "active_status": active.status,
                        "handoff": handoff,
                        "review_outcome": outcome,
                        "review_round": summary.round,
                        "review_agent_name": summary.agent_name,
                        "reviewer_actor": summary.reviewer_actor,
                        "worker_status": worker_state.as_str(),
                        "has_ready_note": has_ready_note,
                    });
                    let updated_run = writer
                        .record_schedule_run(&RecordScheduleRunInput {
                            name: sched.name.clone(),
                            outcome: SCHEDULE_OUTCOME_SKIPPED_ACTIVE.to_string(),
                            task_id: Some(active.id.clone()),
                            state_json: state_json.clone(),
                            actor: runner_actor.to_string(),
                            now: None,
                        })
                        .await?;
                    writer
                        .record_schedule_event(
                            EVENT_SCHEDULE_REVIEW_HANDOFF,
                            &sched.name,
                            runner_actor,
                            &state_json,
                            None,
                        )
                        .await?;
                    let mut out = skipped_active_output(
                        sched,
                        active.clone(),
                        updated_run,
                        format!(
                            "worker {} is {} — independent review hand-off {} for {}",
                            worker_agent_name,
                            worker_state.as_str(),
                            outcome,
                            active.id
                        ),
                    );
                    out.handoff = Some(handoff);
                    out.review_outcome = Some(summary.outcome);
                    out.review_agent_name = summary.agent_name;
                    Ok(out)
                }
                "worker_running" => Ok(skipped_active_output(
                    sched,
                    active.clone(),
                    run,
                    format!(
                        "active task {} worker {} is still running",
                        active.id, worker_agent_name
                    ),
                )),
                "already_passed" => {
                    emit_stuck_alert(
                        writer,
                        sched,
                        active,
                        runner_actor,
                        "review_already_passed_but_open",
                        "review already passed but scheduled task is still non-closed; coordinator/operator close required"
                            .to_string(),
                        Some(worker_state.as_str()),
                        has_ready_note,
                        true,
                    )
                    .await
                }
                other => {
                    emit_stuck_alert(
                        writer,
                        sched,
                        active,
                        runner_actor,
                        "unexpected_review_outcome",
                        format!("unexpected review start outcome {other:?}"),
                        Some(worker_state.as_str()),
                        has_ready_note,
                        true,
                    )
                    .await
                }
            }
        }
        Err(err) => {
            emit_stuck_alert(
                writer,
                sched,
                active,
                runner_actor,
                "review_handoff_failed",
                format!("automatic independent review hand-off failed: {err}"),
                Some(worker_state.as_str()),
                has_ready_note,
                true,
            )
            .await
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_review_start_json_extracts_fields() {
        let raw = br#"{"task_id":"t-abc123","outcome":"dispatched","round":1,"agent_name":"rev-t-abc123-r1","reviewer_actor":"reviewer:codex:r1"}"#;
        let parsed = parse_review_start_json(raw).unwrap();
        assert_eq!(parsed.outcome, "dispatched");
        assert_eq!(parsed.round, Some(1));
        assert_eq!(parsed.agent_name.as_deref(), Some("rev-t-abc123-r1"));
        assert_eq!(parsed.reviewer_actor.as_deref(), Some("reviewer:codex:r1"));
    }

    #[test]
    fn ready_for_verification_note_matching() {
        let make_note = |body: &str| TaskNote {
            id: 1,
            seq: 1,
            actor: "claude".to_string(),
            body: body.to_string(),
            created_at: "2026-12-24T12:00:00Z".to_string(),
        };
        assert!(has_ready_for_verification_note(&[make_note(
            "READY FOR VERIFICATION: all checks recorded"
        )]));
        assert!(has_ready_for_verification_note(&[make_note(
            "Summary done.\n- ready for verification: state file updated"
        )]));
        assert!(!has_ready_for_verification_note(&[make_note(
            "do not emit READY FOR VERIFICATION yet"
        )]));
        assert!(!has_ready_for_verification_note(&[make_note(
            "working on sweep"
        )]));
    }

    #[test]
    fn worker_status_classification() {
        let agent = |status: &str| RunningAgent {
            name: "t-abc123".to_string(),
            agent_kind: "claude".to_string(),
            status: status.to_string(),
            workspace_id: "w1".to_string(),
            tab_id: "w1:t1".to_string(),
            pane_id: "w1:p1".to_string(),
            cwd: None,
        };
        assert_eq!(classify_worker_status(None), WorkerPaneState::Exited);
        assert_eq!(
            classify_worker_status(Some(&agent("stopped"))),
            WorkerPaneState::Exited
        );
        assert_eq!(
            classify_worker_status(Some(&agent("idle"))),
            WorkerPaneState::IdleOrDone
        );
        assert_eq!(
            classify_worker_status(Some(&agent("done"))),
            WorkerPaneState::IdleOrDone
        );
        assert_eq!(
            classify_worker_status(Some(&agent("blocked"))),
            WorkerPaneState::Blocked
        );
        assert_eq!(
            classify_worker_status(Some(&agent("working"))),
            WorkerPaneState::Working
        );
    }
}
