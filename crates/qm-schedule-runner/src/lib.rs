//! Timer-driven oneshot schedule runner (`qm-schedule-runner`).
//!
//! Systemd timers fire one schedule at a time (`quartermaster-schedule@.service`
//! and per-schedule `.timer` units under `systemd/`). Each invocation reads one
//! schedule definition, enforces strict active-task deduplication
//! (`schedule:<name>`), records the run watermark in `qm.schedule_runs` and
//! `qm.events`, optionally dispatches a Herdr pane via Phase 4 machinery, and
//! exits immediately. There is no resident daemon, ticker, or polling loop.

use std::collections::BTreeMap;
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};

use qm_herdr::{HerdrBackend, HerdrError, ReadinessPolicy};
use qm_orchestrator::{
    DispatchLaunchRequest, DispatchService, DispatchSpec, OrchestratorError, WorkdirSpec,
};
pub use qm_orchestrator::{
    GitWorktreePreparer as GitScheduleWorktrees, WorktreePreparer as ScheduleWorktreePreparer,
};
use qm_store::{
    agent_name_for_task, clean_labels, expand_home, is_valid_schedule_name, resolve_repo_path,
    resolve_role_instructions, short_title, split_schedule_acceptance, validate_claim_ttl,
    ActiveScheduleTask, ClaimTaskInput, ConfigError, CreateTaskInput, DispatchRetrySummary,
    DomainError, PrimeData, QmConfig, RecordScheduleRunInput, ScheduleConfig, ScheduleRun,
    ScheduleTaskCreation, Store, StoreError, WriteStore, DEFAULT_PRIME_NOTES_LIMIT,
    DEFAULT_TASK_PRIORITY, QM_WORKER_TASK_ENV, READY_FOR_VERIFICATION_PREFIX,
    SCHEDULE_LABEL_PREFIX, SCHEDULE_OUTCOME_CREATED, SCHEDULE_OUTCOME_DISABLED,
    SCHEDULE_OUTCOME_DISPATCHED, SCHEDULE_OUTCOME_ERROR, SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
};
use serde::Serialize;
use serde_json::json;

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

impl From<OrchestratorError> for RunnerError {
    fn from(err: OrchestratorError) -> Self {
        match err {
            OrchestratorError::Store(e) => Self::Store(e),
            OrchestratorError::Herdr(e) => Self::Herdr(e),
        }
    }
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
        return Ok(ScheduleRunOutput {
            name: sched.name,
            outcome: SCHEDULE_OUTCOME_DISABLED.to_string(),
            dry_run: true,
            task_id: None,
            active_task: None,
            agent_name: None,
            agent_kind: Some(sched.agent_kind),
            model: sched.model,
            workspace_id: None,
            pane_id: None,
            workdir: None,
            branch: None,
            run: None,
            reason: Some("schedule is disabled in config (pass --force to override)".to_string()),
            retries: DispatchRetrySummary::default(),
        });
    }

    if let Some(active) = store.find_active_schedule_task(&sched.name).await? {
        return Ok(ScheduleRunOutput {
            name: sched.name.clone(),
            outcome: SCHEDULE_OUTCOME_SKIPPED_ACTIVE.to_string(),
            dry_run: true,
            task_id: Some(active.id.clone()),
            active_task: Some(active.clone()),
            agent_name: None,
            agent_kind: Some(sched.agent_kind),
            model: sched.model,
            workspace_id: None,
            pane_id: None,
            workdir: None,
            branch: None,
            run: None,
            reason: Some(format!(
                "active task {} ({}) already carries {}{}",
                active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
            )),
            retries: DispatchRetrySummary::default(),
        });
    }

    let (outcome, reason) = if sched.auto_dispatch {
        (
            SCHEDULE_OUTCOME_DISPATCHED.to_string(),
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
            SCHEDULE_OUTCOME_CREATED.to_string(),
            format!("would create open task {:?}", sched.title),
        )
    };

    Ok(ScheduleRunOutput {
        name: sched.name,
        outcome,
        dry_run: true,
        task_id: None,
        active_task: None,
        agent_name: None,
        agent_kind: Some(sched.agent_kind),
        model: sched.model,
        workspace_id: None,
        pane_id: None,
        workdir: None,
        branch: None,
        run: None,
        reason: Some(reason),
        retries: DispatchRetrySummary::default(),
    })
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
        return Ok(ScheduleRunOutput {
            name: sched.name,
            outcome: SCHEDULE_OUTCOME_DISABLED.to_string(),
            dry_run: false,
            task_id: run.last_task_id.clone(),
            active_task: None,
            agent_name: None,
            agent_kind: Some(sched.agent_kind),
            model: sched.model,
            workspace_id: None,
            pane_id: None,
            workdir: None,
            branch: None,
            run: Some(run),
            reason: Some("schedule is disabled in config (pass --force to override)".to_string()),
            retries: DispatchRetrySummary::default(),
        });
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
            return Ok(ScheduleRunOutput {
                name: sched.name.clone(),
                outcome: SCHEDULE_OUTCOME_SKIPPED_ACTIVE.to_string(),
                dry_run: false,
                task_id: Some(active.id.clone()),
                active_task: Some(active.clone()),
                agent_name: None,
                agent_kind: Some(sched.agent_kind),
                model: sched.model,
                workspace_id: None,
                pane_id: None,
                workdir: None,
                branch: None,
                run: Some(run),
                reason: Some(format!(
                    "active task {} ({}) already carries {}{}",
                    active.id, active.status, SCHEDULE_LABEL_PREFIX, sched.name
                )),
                retries: DispatchRetrySummary::default(),
            });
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
        return Ok(ScheduleRunOutput {
            name: sched.name,
            outcome: SCHEDULE_OUTCOME_CREATED.to_string(),
            dry_run: false,
            task_id: Some(task.id),
            active_task: None,
            agent_name: None,
            agent_kind: Some(sched.agent_kind),
            model: sched.model,
            workspace_id: None,
            pane_id: None,
            workdir: None,
            branch: None,
            run: Some(run),
            reason: Some("created open task (auto_dispatch disabled)".to_string()),
            retries: DispatchRetrySummary::default(),
        });
    }

    // Dispatch into a Herdr pane via the unified DispatchService pipeline
    // (preserving Phase 4 claim/worktree/Herdr semantics, loud post-pane
    // failure recording, hook-delivery clearing, and pane metadata updates).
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
        claim_res.acquired_new_claim,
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
            Ok(ScheduleRunOutput {
                name: sched.name,
                outcome: SCHEDULE_OUTCOME_DISPATCHED.to_string(),
                dry_run: false,
                task_id: Some(task.id),
                active_task: None,
                agent_name: Some(dispatched.agent_name),
                agent_kind: Some(dispatched.agent_kind),
                model: dispatched.model,
                workspace_id: Some(dispatched.workspace_id),
                pane_id: Some(dispatched.pane_id),
                workdir: Some(dispatched.workdir),
                branch: if dispatched.branch.is_empty() {
                    None
                } else {
                    Some(dispatched.branch)
                },
                run: Some(run),
                reason: None,
                retries: dispatched.retries,
            })
        }
        Err(ScheduleLaunchError { err, retries }) => {
            let err = *err;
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
    acquired_new_claim: bool,
    focus: bool,
    notes_limit: i64,
    readiness: ReadinessPolicy,
) -> Result<DispatchedSchedulePane, ScheduleLaunchError> {
    let (workdir_spec, readonly_repo_ref) = if sched.uses_worktree {
        let (_label, repo_path) = match resolve_repo_path(cfg, sched.repo.as_deref()) {
            Ok(resolved) => resolved,
            Err(err) => {
                if acquired_new_claim {
                    let _ = writer
                        .unclaim_task(&qm_store::UnclaimTaskInput {
                            task_id: task_id.to_string(),
                            actor: worker_actor.to_string(),
                            expected_fencing: Some(fencing),
                        })
                        .await;
                }
                return Err(err.into());
            }
        };
        if !repo_path.is_dir() {
            if acquired_new_claim {
                let _ = writer
                    .unclaim_task(&qm_store::UnclaimTaskInput {
                        task_id: task_id.to_string(),
                        actor: worker_actor.to_string(),
                        expected_fencing: Some(fencing),
                    })
                    .await;
            }
            return Err(HerdrError::InvalidInput(format!(
                "configured repository path for schedule {} does not exist: {}",
                sched.name,
                repo_path.display()
            ))
            .into());
        }
        (
            WorkdirSpec::GitWorktree {
                repo_path,
                worktree_root: worktree_root.to_path_buf(),
            },
            None,
        )
    } else {
        let dir = state_dir.join("roles").join(agent_name);
        let repo_ref = sched
            .repo
            .as_deref()
            .and_then(|key| resolve_repo_path(cfg, Some(key)).ok())
            .map(|(_, p)| p.display().to_string());
        (WorkdirSpec::IsolatedRoleDir { dir }, repo_ref)
    };

    let role_instructions = match sched.role.as_deref() {
        Some(role) => match resolve_role_instructions(cfg, role).map_err(StoreError::from) {
            Ok(instr) => instr,
            Err(err) => {
                if acquired_new_claim {
                    let _ = writer
                        .unclaim_task(&qm_store::UnclaimTaskInput {
                            task_id: task_id.to_string(),
                            actor: worker_actor.to_string(),
                            expected_fencing: Some(fencing),
                        })
                        .await;
                }
                return Err(err.into());
            }
        },
        None => None,
    };

    let dispatch_service = DispatchService::new(writer, cfg, herdr, worktrees);
    let launch_req = DispatchLaunchRequest {
        spec: DispatchSpec::ScheduledWork {
            schedule_name: sched.name.clone(),
            role: sched.role.clone(),
        },
        task_id: task_id.to_string(),
        task_title: task_title.to_string(),
        actor: worker_actor.to_string(),
        agent_name: agent_name.to_string(),
        agent_kind: sched.agent_kind.clone(),
        model: sched.model.clone(),
        claim_fencing: fencing,
        focus,
        notes_limit,
        tab_label: short_title(task_title, 34),
        workdir: workdir_spec,
        extra_env: BTreeMap::new(),
        readiness,
        state_dir: Some(state_dir.to_path_buf()),
        agy_settings_path: None,
        unclaim_on_failure: acquired_new_claim,
    };

    let launched = dispatch_service
        .launch(&launch_req, |prime_data, prepared| {
            Ok(render_schedule_brief(
                sched,
                prime_data,
                &prepared.path_str,
                &prepared.branch,
                readonly_repo_ref.as_deref(),
                role_instructions.as_deref(),
                fencing,
            ))
        })
        .await
        .map_err(|err| ScheduleLaunchError {
            err: Box::new(RunnerError::from(*err.error)),
            retries: err.retries,
        })?;

    let record = launched.record;
    Ok(DispatchedSchedulePane {
        agent_name: record.agent_name,
        agent_kind: record.agent_kind,
        model: record.model,
        workspace_id: record.workspace_id,
        pane_id: record.pane_id,
        workdir: record.worktree_path,
        branch: record.branch,
        retries: record.retries,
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
         - Otherwise, leave a `{READY_FOR_VERIFICATION_PREFIX}: <evidence summary>` note for independent review / coordinator close. Do NOT call `review start`, `close --eval`, or `close --attest` yourself.\n\
         - An independent reviewer will be started automatically by `quartermaster-rs schedules reconcile` once this worker pane is idle or exited.",
        data.id, data.id
    );
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use qm_store::{CriteriaSet, EvidencePointers, TaskClaim, WorkerIdentity};

    #[test]
    fn brief_footer_uses_ready_for_verification_and_forbids_self_review() {
        let sched = ResolvedSchedule {
            name: "daily-sweep".to_string(),
            enabled: true,
            title: "Daily sweep".to_string(),
            description: "Sweep stale items.".to_string(),
            acceptance_criteria: "Sweep done.".to_string(),
            description_file: None,
            repo: None,
            role: Some("investigator".to_string()),
            priority: 3,
            labels: vec!["schedule:daily-sweep".to_string()],
            auto_dispatch: true,
            uses_worktree: false,
            agent_kind: "claude".to_string(),
            model: None,
        };
        let prime = PrimeData {
            id: "t-abc123".to_string(),
            title: "Daily sweep".to_string(),
            status: qm_store::TaskStatus::InProgress,
            priority: 3,
            issue_type: "task".to_string(),
            task_kind: qm_store::TaskKind::Task,
            repo: None,
            description: "Sweep stale items.".to_string(),
            design: String::new(),
            labels: vec!["schedule:daily-sweep".to_string()],
            hold: None,
            hold_active: false,
            claim: TaskClaim {
                claimed_by: "claude".to_string(),
                fencing: 1,
                claimed_at: None,
                expires_at: None,
            },
            claim_expired: false,
            parent: None,
            children: Vec::new(),
            total_children: 0,
            children_truncated: false,
            dependencies: Vec::new(),
            criteria: CriteriaSet {
                criteria: vec!["Sweep done.".to_string()],
                derived: false,
            },
            criteria_digest: "a".repeat(64),
            evidence_pointers: EvidencePointers::default(),
            context_digest: "b".repeat(64),
            notes: Vec::new(),
            total_notes: 0,
            notes_limit: 20,
            notes_truncated: false,
            notes_omitted: 0,
            latest_dispatch: None,
            latest_dispatch_failure: None,
            latest_cleanup: None,
            active_schedule_alert: None,
            latest_submission: None,
            recent_gate_artifacts: Vec::new(),
            git_state: None,
            close_verdict: None,
            latest_evaluation: None,
            pending_attestation: None,
            review_loop: None,
            siblings: Default::default(),
            worker: WorkerIdentity::from_env_value(Some("t-abc123"), Some("t-abc123")),
            created_at: "2026-12-24T22:00:00Z".to_string(),
            updated_at: "2026-12-24T22:00:00Z".to_string(),
        };

        let brief = render_schedule_brief(&sched, &prime, "/tmp/work", "", None, None, 1);
        assert!(brief.contains("READY FOR VERIFICATION:"));
        assert!(brief.contains("Do NOT call `review start`, `close --eval`, or `close --attest`"));
        assert!(!brief.contains("the next schedule evaluation"));
        assert!(!brief.contains("quartermaster-rs prime t-abc123 --verify"));
        assert!(!brief.contains("quartermaster-rs review start t-abc123"));
        assert!(brief.contains("quartermaster-rs schedules reconcile"));
    }
}
