use std::fmt;
use std::path::{Path, PathBuf};

use qm_herdr::{
    canonical_or_clean_path, ensure_agy_trusted_workspace_for_agent, git_common_dir_async,
    inspect_git_checkout_async, list_git_worktrees_async, prepare_task_worktree,
    prepare_task_worktree_async, start_and_deliver_prompt, transient_readiness_error_kind,
    BoxFuture, HerdrBackend, HerdrError, LaunchFailureStage, OpenPaneRequest, PaneFenceProbe,
    ReadinessPolicy, StartAgentRequest, WorktreePrep, DEFAULT_AGENT_START_TIMEOUT_MS,
    TRANSIENT_RPC_CODE_AGENT_NOT_READY, TRANSIENT_RPC_CODE_AGENT_PANE_BUSY,
};
use qm_store::{
    agent_name_for_task, branch_for_task, clean_posix_path, detect_foreign_task_id,
    extract_model_from_argv, is_branch_for_task, is_verify_agent_name_for_task, resolve_repo_path,
    short_title, validate_agent_kind, validate_claim_ttl, AttachFenceState, ClaimTaskInput,
    ConfigError, DispatchMode, DispatchRecord, DispatchRetrySummary, DomainError, QmConfig,
    RecordDispatchAttachInput, RecordDispatchFailureInput, RecordDispatchInput, Store, StoreError,
    UnclaimTaskInput, WriteStore, QM_WORKER_TASK_ENV,
};
use serde::Serialize;

use crate::herdr_metadata::{
    pane_metadata_from_prime_data, pane_metadata_from_task_detail, report_pane_metadata_best_effort,
};
use crate::render::render_dispatch_brief;

/// Unified error type across store and Herdr operations in `qm-cli`.
#[derive(Debug)]
pub enum CliError {
    Store(StoreError),
    Herdr(HerdrError),
}

impl fmt::Display for CliError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Store(err) => write!(f, "{err}"),
            Self::Herdr(err) => write!(f, "{err}"),
        }
    }
}

impl std::error::Error for CliError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Store(err) => Some(err),
            Self::Herdr(err) => Some(err),
        }
    }
}

impl From<StoreError> for CliError {
    fn from(err: StoreError) -> Self {
        Self::Store(err)
    }
}

impl From<DomainError> for CliError {
    fn from(err: DomainError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<ConfigError> for CliError {
    fn from(err: ConfigError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<HerdrError> for CliError {
    fn from(err: HerdrError) -> Self {
        Self::Herdr(err)
    }
}

/// Thin seam for preparing or reusing a local git worktree during dispatch.
pub trait WorktreePreparer: Send + Sync {
    fn prepare(
        &self,
        repo_path: &Path,
        worktree_root: &Path,
        branch_prefix: &str,
        base_branch: &str,
        task_id: &str,
        task_title: &str,
    ) -> Result<WorktreePrep, HerdrError>;

    /// Async-safe entry point (default delegates to [`Self::prepare`];
    /// [`GitWorktreePreparer`] overrides this with `spawn_blocking`).
    fn prepare_async<'a>(
        &'a self,
        repo_path: &'a Path,
        worktree_root: &'a Path,
        branch_prefix: &'a str,
        base_branch: &'a str,
        task_id: &'a str,
        task_title: &'a str,
    ) -> BoxFuture<'a, Result<WorktreePrep, HerdrError>> {
        let res = self.prepare(
            repo_path,
            worktree_root,
            branch_prefix,
            base_branch,
            task_id,
            task_title,
        );
        Box::pin(async move { res })
    }
}

/// Default [`WorktreePreparer`] invoking `git worktree` via `qm-herdr`.
#[derive(Debug, Default, Clone, Copy)]
pub struct GitWorktreePreparer;

impl WorktreePreparer for GitWorktreePreparer {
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

    fn prepare_async<'a>(
        &'a self,
        repo_path: &'a Path,
        worktree_root: &'a Path,
        branch_prefix: &'a str,
        base_branch: &'a str,
        task_id: &'a str,
        task_title: &'a str,
    ) -> BoxFuture<'a, Result<WorktreePrep, HerdrError>> {
        let repo_path = repo_path.to_path_buf();
        let worktree_root = worktree_root.to_path_buf();
        let branch_prefix = branch_prefix.to_string();
        let base_branch = base_branch.to_string();
        let task_id = task_id.to_string();
        let task_title = task_title.to_string();
        Box::pin(async move {
            prepare_task_worktree_async(
                repo_path,
                worktree_root,
                branch_prefix,
                base_branch,
                task_id,
                task_title,
            )
            .await
        })
    }
}

/// Parameters for `quartermaster-rs dispatch <id>`.
#[derive(Debug, Clone)]
pub struct DispatchRequest {
    pub task_id: String,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub mode: DispatchMode,
    pub focus: bool,
    pub actor: Option<String>,
    pub ttl_seconds: Option<i64>,
    pub notes_limit: i64,
}

/// Parameters for `quartermaster-rs dispatch <id> --attach <pane_id>`.
#[derive(Debug, Clone)]
pub struct AttachDispatchRequest {
    pub task_id: String,
    pub pane_id: String,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub mode: DispatchMode,
    pub focus: bool,
    pub actor: Option<String>,
    pub ttl_seconds: Option<i64>,
}

fn is_false(v: &bool) -> bool {
    !*v
}

/// Structured output returned by `quartermaster-rs dispatch <id>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct DispatchOutput {
    pub task_id: String,
    pub already_running: bool,
    pub mode: DispatchMode,
    pub agent_name: String,
    pub agent_kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    pub workspace_id: String,
    pub pane_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub worktree_reused: bool,
    pub workspace_reused: bool,
    pub branch: String,
    pub claim_fencing: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub event_id: Option<String>,
    pub focused: bool,
    #[serde(skip_serializing_if = "is_false")]
    pub attached: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub attach_event_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub fence: Option<AttachFenceState>,
    #[serde(default, skip_serializing_if = "DispatchRetrySummary::is_empty")]
    pub retries: DispatchRetrySummary,
}

/// Structured output returned by `quartermaster-rs focus <id>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct FocusOutput {
    pub task_id: String,
    pub dispatched: bool,
    pub focused: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub focus_target: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dispatch: Option<DispatchRecord>,
}

/// Optional overrides for [`execute_dispatch_with_options`].
#[derive(Debug, Clone, Default)]
pub struct DispatchOptions {
    pub readiness: ReadinessPolicy,
    /// Optional explicit path to the `agy` settings file (used in tests so
    /// automated runs never touch the operator's real settings file).
    pub agy_settings_path: Option<PathBuf>,
}

/// Orchestrates `dispatch <id>`:
///
/// 1. Validates agent kind, TTL, and store eligibility (refuses closed, held,
///    blocked on unfinished deps, or already claimed by someone else).
/// 2. Checks Herdr for an already-running worker for `<id>` and reports where
///    it is running instead of spawning a duplicate.
/// 3. Resolves the task repo from config and validates it exists on disk.
/// 4. Atomically claims the task using Phase 2 fenced claim semantics.
/// 5. Prepares (or reuses) a git worktree under `<worktree_root>/<repo>/`.
/// 6. For `agy` workers, seeds the worktree's exact absolute path into
///    `trustedWorkspaces` in `~/.gemini/antigravity-cli/settings.json` before
///    opening the pane or starting the agent.
/// 7. Renders the `prime` (or `prime --verify`) brief with `QUARTERMASTER_TASK=<id>`.
/// 8. Opens/reuses a Herdr workspace + pane with `QUARTERMASTER_TASK=<id>` in
///    its environment, starts the agent, waits for pane interactive readiness
///    with bounded backoff/timeout across transient `agent_not_ready` and
///    `agent_pane_busy` errors, and delivers the brief via `agent.prompt`.
/// 9. Records `task.dispatched` + a `DISPATCH:` note in the store.
///
/// If launch fails before opening a pane, any newly acquired claim is rolled
/// back with its exact fencing token. If readiness or prime delivery fails
/// after opening a pane and exhausting bounded retries, a loud failure record
/// (`task.dispatch_failed` event, `DISPATCH FAILED:` note stating prime was
/// never delivered, and `needs_me` status visible in `catchup`) is persisted
/// BEFORE any newly acquired claim is released.
pub async fn execute_dispatch(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    req: &DispatchRequest,
) -> Result<DispatchOutput, CliError> {
    execute_dispatch_with_options(
        writer,
        cfg,
        worktree_root,
        herdr,
        worktrees,
        req,
        DispatchOptions {
            readiness: ReadinessPolicy::from_env(),
            agy_settings_path: None,
        },
    )
    .await
}

/// Variant of [`execute_dispatch`] accepting an explicit [`ReadinessPolicy`].
#[cfg(test)]
pub async fn execute_dispatch_with_policy(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    req: &DispatchRequest,
    readiness: ReadinessPolicy,
) -> Result<DispatchOutput, CliError> {
    execute_dispatch_with_options(
        writer,
        cfg,
        worktree_root,
        herdr,
        worktrees,
        req,
        DispatchOptions {
            readiness,
            agy_settings_path: None,
        },
    )
    .await
}

/// Variant of [`execute_dispatch`] accepting explicit [`DispatchOptions`].
pub async fn execute_dispatch_with_options(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    req: &DispatchRequest,
    options: DispatchOptions,
) -> Result<DispatchOutput, CliError> {
    if req.notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("--notes-limit must be non-negative".to_string()).into(),
        );
    }
    if let Some(ttl) = req.ttl_seconds {
        validate_claim_ttl(ttl)?;
    }

    let agent_kind = match req
        .agent_kind
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => validate_agent_kind(raw)?,
        None => validate_agent_kind(&cfg.default_worker_agent())?,
    };

    let model = req
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);

    let actor = match req
        .actor
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(explicit) => explicit.to_string(),
        None => match req.mode {
            DispatchMode::Work => agent_kind.clone(),
            DispatchMode::Verify => format!("verifier:{agent_kind}"),
        },
    };

    let agent_name = agent_name_for_task(&req.task_id);

    // Check store eligibility first so closed/held/blocked tasks fail cleanly
    // without needing Herdr or git. If the task is claimed by another actor,
    // check whether that task already has a live worker in Herdr (idempotent
    // re-dispatch) before returning AlreadyClaimed.
    let preflight = match writer.preflight_dispatch(&req.task_id, &actor, None).await {
        Ok(pf) => pf,
        Err(StoreError::AlreadyClaimed(info)) => {
            let recorded = writer.latest_dispatch(&req.task_id).await.ok().flatten();
            let recorded_pane = recorded.as_ref().map(|d| d.pane_id.as_str());
            if let Ok(Some(running)) = herdr.find_running_agent(&agent_name, recorded_pane).await {
                if let Ok(detail) = writer.task_detail(&req.task_id, 0).await {
                    let meta = pane_metadata_from_task_detail(
                        &detail,
                        Some(recorded.as_ref().map(|d| d.mode).unwrap_or(req.mode)),
                        None,
                        Some(&running.name),
                    );
                    report_pane_metadata_best_effort(herdr, &running.pane_id, &meta).await;
                }
                if req.focus {
                    herdr
                        .focus_dispatch(&running.workspace_id, &running.pane_id, &running.name)
                        .await?;
                }
                return Ok(already_running_output(
                    &req.task_id,
                    req.mode,
                    req.focus,
                    info.fencing,
                    running,
                    recorded,
                ));
            }
            return Err(StoreError::AlreadyClaimed(info).into());
        }
        Err(err) => return Err(err.into()),
    };

    // Idempotent re-dispatch check when a worker for this task is already live.
    let recorded_pane = preflight
        .latest_dispatch
        .as_ref()
        .map(|d| d.pane_id.as_str());
    if let Some(running) = herdr.find_running_agent(&agent_name, recorded_pane).await? {
        let meta = pane_metadata_from_task_detail(
            &preflight.task,
            Some(
                preflight
                    .latest_dispatch
                    .as_ref()
                    .map(|d| d.mode)
                    .unwrap_or(req.mode),
            ),
            None,
            Some(&running.name),
        );
        report_pane_metadata_best_effort(herdr, &running.pane_id, &meta).await;
        if req.focus {
            herdr
                .focus_dispatch(&running.workspace_id, &running.pane_id, &running.name)
                .await?;
        }
        return Ok(already_running_output(
            &preflight.task.id,
            req.mode,
            req.focus,
            preflight.task.claim.fencing,
            running,
            preflight.latest_dispatch,
        ));
    }

    // Resolve repository path from config before claiming so config mistakes
    // leave zero store mutations behind.
    let (_repo_label, repo_path) = resolve_repo_path(cfg, preflight.task.repo.as_deref())?;
    if !repo_path.is_dir() {
        return Err(HerdrError::InvalidInput(format!(
            "configured repository path for task {} does not exist: {}",
            preflight.task.id,
            repo_path.display()
        ))
        .into());
    }

    // Atomically claim the task using Phase 2 fenced claim semantics.
    let claim_res = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: preflight.task.id.clone(),
            actor: actor.clone(),
            ttl_seconds: req.ttl_seconds,
            now: None,
        })
        .await?;

    let launch_result = launch_claimed_task(
        writer,
        cfg,
        &repo_path,
        worktree_root,
        herdr,
        worktrees,
        LaunchContext {
            task_id: &claim_res.task.id,
            task_title: &claim_res.task.title,
            actor: &actor,
            agent_name: &agent_name,
            agent_kind: &agent_kind,
            model: model.as_deref(),
            mode: req.mode,
            focus: req.focus,
            fencing: claim_res.fencing,
            notes_limit: req.notes_limit,
            readiness: options.readiness,
            agy_settings_path: options.agy_settings_path.as_deref(),
        },
    )
    .await;

    match launch_result {
        Ok(output) => Ok(output),
        Err(LaunchError::PrimeNotDelivered { err, failure }) => {
            // Persist the loud failure record (event + note + needs_me) BEFORE
            // releasing the claim. If recording fails, do not silently release.
            writer.record_dispatch_failure(&failure).await?;
            if let Ok(detail) = writer.task_detail(&claim_res.task.id, 0).await {
                let meta = pane_metadata_from_task_detail(
                    &detail,
                    Some(failure.mode),
                    None,
                    Some(&failure.agent_name),
                );
                report_pane_metadata_best_effort(herdr, &failure.pane_id, &meta).await;
            }
            if claim_res.acquired_new_claim {
                let _ = writer
                    .unclaim_task(&UnclaimTaskInput {
                        task_id: claim_res.task.id.clone(),
                        actor: actor.clone(),
                        expected_fencing: Some(claim_res.fencing),
                    })
                    .await;
            }
            Err(err)
        }
        Err(LaunchError::BeforePane(err) | LaunchError::RecordDispatchFailed(err)) => {
            if claim_res.acquired_new_claim {
                let _ = writer
                    .unclaim_task(&UnclaimTaskInput {
                        task_id: claim_res.task.id.clone(),
                        actor: actor.clone(),
                        expected_fencing: Some(claim_res.fencing),
                    })
                    .await;
            }
            Err(err)
        }
    }
}

enum LaunchError {
    BeforePane(CliError),
    PrimeNotDelivered {
        err: CliError,
        failure: Box<RecordDispatchFailureInput>,
    },
    RecordDispatchFailed(CliError),
}

struct LaunchContext<'a> {
    task_id: &'a str,
    task_title: &'a str,
    actor: &'a str,
    agent_name: &'a str,
    agent_kind: &'a str,
    model: Option<&'a str>,
    mode: DispatchMode,
    focus: bool,
    fencing: i64,
    notes_limit: i64,
    readiness: ReadinessPolicy,
    agy_settings_path: Option<&'a Path>,
}

async fn launch_claimed_task(
    writer: &WriteStore,
    cfg: &QmConfig,
    repo_path: &Path,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    ctx: LaunchContext<'_>,
) -> Result<DispatchOutput, LaunchError> {
    let wt = worktrees
        .prepare_async(
            repo_path,
            worktree_root,
            cfg.branch_prefix(),
            cfg.base_branch(),
            ctx.task_id,
            ctx.task_title,
        )
        .await
        .map_err(|e| LaunchError::BeforePane(e.into()))?;
    let worktree_path = wt.path.to_string_lossy().to_string();

    // Seed `agy` folder trust for the exact worktree path before opening the
    // pane or starting the agent. Non-`agy` kinds skip this without touching
    // the `agy` settings file.
    ensure_agy_trusted_workspace_for_agent(ctx.agent_kind, &wt.path, ctx.agy_settings_path)
        .map_err(|e| LaunchError::BeforePane(e.into()))?;

    // Render the prime output AS the worker (with QUARTERMASTER_TASK=<id>) so
    // the delivered brief plainly surfaces the Phase 3 worker attestation fence.
    let prime_data = writer
        .task_prime_data(ctx.task_id, ctx.notes_limit, Some(ctx.task_id))
        .await
        .map_err(|e| LaunchError::BeforePane(e.into()))?;
    let brief_text = render_dispatch_brief(
        ctx.mode,
        &prime_data,
        &worktree_path,
        &wt.branch,
        ctx.fencing,
    );

    let mut pane_env = cfg.agent_env(ctx.agent_kind);
    pane_env.insert("QUARTERMASTER_ACTOR".to_string(), ctx.actor.to_string());
    // Arm the Phase 3 worker fence in the pane environment unconditionally.
    pane_env.insert(QM_WORKER_TASK_ENV.to_string(), ctx.task_id.to_string());

    let opened = herdr
        .open_or_reuse_pane(&OpenPaneRequest {
            worktree_path: worktree_path.clone(),
            agent_name: ctx.agent_name.to_string(),
            tab_label: short_title(ctx.task_title, 34),
            env: pane_env,
            focus: ctx.focus,
        })
        .await
        .map_err(|e| LaunchError::BeforePane(e.into()))?;

    let args = cfg.agent_args(ctx.agent_kind, ctx.model);
    let start_req = StartAgentRequest {
        agent_name: ctx.agent_name.to_string(),
        kind: ctx.agent_kind.to_string(),
        pane_id: opened.pane_id.clone(),
        args,
        timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
    };

    let launch_outcome = match start_and_deliver_prompt(
        herdr,
        &start_req,
        &brief_text,
        ctx.readiness,
    )
    .await
    {
        Ok(outcome) => outcome,
        Err(launch_err) => {
            let underlying = launch_err.error.to_string();
            let rpc_method = match launch_err.stage {
                LaunchFailureStage::AgentStart => "agent.start".to_string(),
                LaunchFailureStage::Readiness => "agent.get".to_string(),
                LaunchFailureStage::PromptDelivery => "agent.prompt".to_string(),
            };
            let cli_err: CliError = match transient_readiness_error_kind(&launch_err.error) {
                    Some(TRANSIENT_RPC_CODE_AGENT_PANE_BUSY) => HerdrError::Rpc {
                        method: rpc_method,
                        code: TRANSIENT_RPC_CODE_AGENT_PANE_BUSY.to_string(),
                        message: format!(
                            "prime was never delivered after {} attempt(s) ({}): pane {} (workspace {}) remained busy (not an available shell): {}; task {} marked needs_me — inspect the pane in Herdr and re-run dispatch or `quartermaster-rs prime {}`",
                            launch_err.attempts,
                            launch_err.stage.as_str(),
                            opened.pane_id,
                            opened.workspace_id,
                            underlying,
                            ctx.task_id,
                            ctx.task_id
                        ),
                    }
                    .into(),
                    Some(TRANSIENT_RPC_CODE_AGENT_NOT_READY) => HerdrError::Rpc {
                        method: rpc_method,
                        code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                        message: format!(
                            "prime was never delivered after {} attempt(s) ({}): pane {} (workspace {}) did not become interactive-ready (may be waiting at a startup/folder-trust prompt): {}; task {} marked needs_me — confirm it in Herdr and re-run dispatch or `quartermaster-rs prime {}`",
                            launch_err.attempts,
                            launch_err.stage.as_str(),
                            opened.pane_id,
                            opened.workspace_id,
                            underlying,
                            ctx.task_id,
                            ctx.task_id
                        ),
                    }
                    .into(),
                    _ if launch_err.stage == LaunchFailureStage::Readiness => HerdrError::Rpc {
                        method: rpc_method,
                        code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                        message: format!(
                            "prime was never delivered after {} attempt(s) ({}): pane {} (workspace {}) did not become interactive-ready (may be waiting at a startup/folder-trust prompt): {}; task {} marked needs_me — confirm it in Herdr and re-run dispatch or `quartermaster-rs prime {}`",
                            launch_err.attempts,
                            launch_err.stage.as_str(),
                            opened.pane_id,
                            opened.workspace_id,
                            underlying,
                            ctx.task_id,
                            ctx.task_id
                        ),
                    }
                    .into(),
                    _ => HerdrError::Protocol(format!(
                        "prime was never delivered after {} attempt(s) ({}) for pane {} (workspace {}): {}",
                        launch_err.attempts,
                        launch_err.stage.as_str(),
                        opened.pane_id,
                        opened.workspace_id,
                        underlying
                    ))
                    .into(),
                };

            return Err(LaunchError::PrimeNotDelivered {
                err: cli_err,
                failure: Box::new(RecordDispatchFailureInput {
                    task_id: ctx.task_id.to_string(),
                    actor: ctx.actor.to_string(),
                    agent_name: ctx.agent_name.to_string(),
                    agent_kind: ctx.agent_kind.to_string(),
                    model: ctx.model.map(ToString::to_string),
                    mode: ctx.mode,
                    workspace_id: opened.workspace_id.clone(),
                    pane_id: opened.pane_id.clone(),
                    tab_id: opened.tab_id.clone(),
                    worktree_path: worktree_path.clone(),
                    branch: wt.branch.clone(),
                    claim_fencing: ctx.fencing,
                    stage: launch_err.stage.as_str().to_string(),
                    attempts: launch_err.attempts,
                    retries: launch_err.retries,
                    error: underlying,
                    now: None,
                }),
            });
        }
    };

    let record = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: ctx.task_id.to_string(),
            actor: ctx.actor.to_string(),
            agent_name: ctx.agent_name.to_string(),
            agent_kind: ctx.agent_kind.to_string(),
            model: ctx.model.map(ToString::to_string),
            mode: ctx.mode,
            workspace_id: opened.workspace_id.clone(),
            pane_id: opened.pane_id.clone(),
            tab_id: opened.tab_id.clone(),
            worktree_path: worktree_path.clone(),
            branch: wt.branch.clone(),
            claim_fencing: ctx.fencing,
            retries: launch_outcome.retries,
            now: None,
        })
        .await
        .map_err(|e| LaunchError::RecordDispatchFailed(e.into()))?;

    // Messages already included in the opening prime brief should not echo back
    // on the worker's very first tool call; clear any stale dirty flag too.
    if ctx.mode == DispatchMode::Work {
        let _ = writer
            .mark_brief_messages_hook_delivered(ctx.task_id, Some(ctx.actor), None)
            .await;
        if let Ok(state_dir) = qm_store::default_state_dir() {
            crate::messages::clear_inbox_dirty(&state_dir, ctx.task_id);
        }
    }

    let pane_meta = pane_metadata_from_prime_data(
        &prime_data,
        Some(record.mode),
        None,
        Some(&record.agent_name),
    );
    report_pane_metadata_best_effort(herdr, &record.pane_id, &pane_meta).await;

    Ok(DispatchOutput {
        task_id: record.task_id,
        already_running: false,
        mode: record.mode,
        agent_name: record.agent_name,
        agent_kind: record.agent_kind,
        model: record.model,
        workspace_id: record.workspace_id,
        pane_id: record.pane_id,
        tab_id: record.tab_id,
        worktree_path: record.worktree_path,
        worktree_reused: wt.reused,
        workspace_reused: opened.reused_workspace,
        branch: record.branch,
        claim_fencing: record.claim_fencing,
        event_id: Some(record.event_id),
        focused: ctx.focus,
        attached: false,
        attach_event_id: None,
        fence: None,
        retries: record.retries,
    })
}

fn already_running_output(
    task_id: &str,
    requested_mode: DispatchMode,
    focused: bool,
    current_fencing: i64,
    running: qm_herdr::RunningAgent,
    recorded: Option<DispatchRecord>,
) -> DispatchOutput {
    let worktree_path = running
        .cwd
        .filter(|s| !s.is_empty())
        .or_else(|| recorded.as_ref().map(|d| d.worktree_path.clone()))
        .unwrap_or_default();
    let agent_kind = if !running.agent_kind.is_empty() {
        running.agent_kind
    } else {
        recorded
            .as_ref()
            .map(|d| d.agent_kind.clone())
            .unwrap_or_default()
    };
    let tab_id = if !running.tab_id.is_empty() {
        Some(running.tab_id)
    } else {
        recorded.as_ref().and_then(|d| d.tab_id.clone())
    };
    DispatchOutput {
        task_id: task_id.to_string(),
        already_running: true,
        mode: recorded.as_ref().map(|d| d.mode).unwrap_or(requested_mode),
        agent_name: running.name,
        agent_kind,
        model: recorded.as_ref().and_then(|d| d.model.clone()),
        workspace_id: running.workspace_id,
        pane_id: running.pane_id,
        tab_id,
        worktree_path,
        worktree_reused: true,
        workspace_reused: true,
        branch: recorded
            .as_ref()
            .map(|d| d.branch.clone())
            .unwrap_or_default(),
        claim_fencing: recorded
            .as_ref()
            .map(|d| d.claim_fencing)
            .unwrap_or(current_fencing),
        retries: recorded
            .as_ref()
            .map(|d| d.retries.clone())
            .unwrap_or_default(),
        event_id: recorded.map(|d| d.event_id),
        focused,
        attached: false,
        attach_event_id: None,
        fence: None,
    }
}

/// Orchestrates `dispatch <id> --attach <pane_id>`:
///
/// Binds an existing Herdr pane and its worktree to the caller's claim for
/// `<id>` (reusing an active claim held by the same actor with its exact
/// fencing token, or acquiring a fresh claim if unclaimed after a failed
/// dispatch) and writes the same `task.dispatched` record a clean dispatch
/// writes, plus a linked `task.dispatch_attached` event and `DISPATCH:` note
/// capturing the bound pane identity and `QUARTERMASTER_TASK` fence state.
pub async fn execute_dispatch_attach(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    req: &AttachDispatchRequest,
) -> Result<DispatchOutput, CliError> {
    let pane_id = req.pane_id.trim();
    if pane_id.is_empty() {
        return Err(DomainError::InvalidInput(
            "--attach requires a non-empty Herdr pane ID".to_string(),
        )
        .into());
    }
    if let Some(ttl) = req.ttl_seconds {
        validate_claim_ttl(ttl)?;
    }

    let explicit_agent_kind = match req
        .agent_kind
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => Some(validate_agent_kind(raw)?),
        None => None,
    };

    let task = writer.task_detail(&req.task_id, 0).await?;
    if task.status == "closed" {
        return Err(StoreError::InvalidTransition(format!(
            "cannot attach dispatch to closed task {}",
            task.id
        ))
        .into());
    }

    // Verify the named pane exists in Herdr and gather its workspace, agent,
    // cwd, and live process fence probe.
    let Some(pane) = herdr.inspect_pane(pane_id).await? else {
        return Err(HerdrError::InvalidInput(format!(
            "cannot attach task {} to pane {pane_id}: pane does not exist in Herdr",
            task.id
        ))
        .into());
    };
    if let Some(ref restore_err) = pane.restore_error {
        return Err(HerdrError::InvalidInput(format!(
            "cannot attach task {} to pane {}: pane is unavailable ({restore_err})",
            task.id, pane.pane_id
        ))
        .into());
    }
    if pane.workspace_id.trim().is_empty() {
        return Err(HerdrError::Protocol(format!(
            "cannot attach task {} to pane {}: Herdr reported no workspace_id",
            task.id, pane.pane_id
        ))
        .into());
    }

    // Verify requested `--agent` matches the pane's live agent when both are known.
    let pane_agent_kind = match pane
        .agent_kind
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => Some(validate_agent_kind(raw)?),
        None => None,
    };
    if let (Some(ref requested), Some(ref live)) = (&explicit_agent_kind, &pane_agent_kind) {
        if requested != live {
            return Err(HerdrError::InvalidInput(format!(
                "cannot attach task {} to pane {}: pane is running agent {:?}, which does not match requested --agent {:?}",
                task.id, pane.pane_id, live, requested
            ))
            .into());
        }
    }
    let agent_kind = match explicit_agent_kind.or(pane_agent_kind) {
        Some(kind) => kind,
        None => validate_agent_kind(&cfg.default_worker_agent())?,
    };

    let actor = match req
        .actor
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(explicit) => explicit.to_string(),
        None => match req.mode {
            DispatchMode::Work => agent_kind.clone(),
            DispatchMode::Verify => format!("verifier:{agent_kind}"),
        },
    };

    // Verify store eligibility (not closed, not held, not blocked, not claimed by
    // another actor) before performing any further checks or writes.
    let preflight = writer.preflight_dispatch(&task.id, &actor, None).await?;

    // Evaluate live process QUARTERMASTER_TASK fence state; refuse immediately
    // if the pane explicitly carries a DIFFERENT task's fence.
    let fence = match &pane.env_probe {
        PaneFenceProbe::Observed {
            value: Some(env_task),
            pid,
            process,
        } => {
            if env_task != &task.id {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: pane environment carries {QM_WORKER_TASK_ENV}={env_task}, which belongs to a different task",
                    task.id, pane.pane_id
                ))
                .into());
            }
            AttachFenceState::armed(
                *pid,
                format!(
                    "{QM_WORKER_TASK_ENV}={} verified in pane {} ({}{})",
                    task.id,
                    pane.pane_id,
                    process,
                    format_pid_suffix(*pid)
                ),
            )
        }
        PaneFenceProbe::Observed {
            value: None,
            pid,
            process,
        } => AttachFenceState::unarmed(
            *pid,
            format!(
                "{QM_WORKER_TASK_ENV} could not be armed on already-running pane {}: not set in {}{} environment",
                pane.pane_id,
                process,
                format_pid_suffix(*pid)
            ),
        ),
        PaneFenceProbe::Unavailable { reason } => AttachFenceState::unverified(format!(
            "{QM_WORKER_TASK_ENV} could not be armed or verified on already-running pane {}: {reason}",
            pane.pane_id
        )),
    };

    // Verify agent name does not belong to a different agent/task.
    let expected_agent_name = agent_name_for_task(&task.id);
    let agent_name = match pane
        .agent_name
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(live_name) => {
            let matches_task = live_name == expected_agent_name
                || (req.mode == DispatchMode::Verify
                    && is_verify_agent_name_for_task(live_name, &task.id));
            if !matches_task {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: pane agent name {:?} belongs to a different agent/task (expected {:?})",
                    task.id, pane.pane_id, live_name, expected_agent_name
                ))
                .into());
            }
            live_name.to_string()
        }
        None => expected_agent_name,
    };

    // Verify workspace label does not identify a different task.
    if let Some(ws_label) = pane
        .workspace_label
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        if let Some(other_id) = detect_foreign_task_id(ws_label, &task.id, cfg.branch_prefix()) {
            return Err(HerdrError::InvalidInput(format!(
                "cannot attach task {} to pane {}: workspace {} label {:?} belongs to different task {other_id}",
                task.id, pane.pane_id, pane.workspace_id, ws_label
            ))
            .into());
        }
    }

    // Resolve pane working directory and git worktree/branch metadata.
    let raw_cwd = pane
        .foreground_cwd
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .or_else(|| pane.cwd.as_deref().map(str::trim).filter(|s| !s.is_empty()))
        .or_else(|| {
            pane.workspace_worktree_path
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
        })
        .ok_or_else(|| {
            HerdrError::InvalidInput(format!(
                "cannot attach task {} to pane {}: Herdr pane reports no working directory",
                task.id, pane.pane_id
            ))
        })?;
    if raw_cwd.ends_with(" (deleted)") {
        return Err(HerdrError::InvalidInput(format!(
            "cannot attach task {} to pane {}: pane working directory {:?} is deleted",
            task.id, pane.pane_id, raw_cwd
        ))
        .into());
    }

    let git_info = inspect_git_checkout_async(PathBuf::from(raw_cwd)).await;
    let worktree_path = if let Some(ref gi) = git_info {
        clean_posix_path(&gi.toplevel.to_string_lossy())
    } else if let Some(wtp) = pane
        .workspace_worktree_path
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        let clean_raw = clean_posix_path(raw_cwd);
        let clean_wtp = clean_posix_path(wtp);
        if path_is_same_or_under(&clean_raw, &clean_wtp) {
            clean_wtp
        } else {
            clean_raw
        }
    } else {
        clean_posix_path(raw_cwd)
    };
    let wt_canon = canonical_or_clean_path(Path::new(&worktree_path));

    let latest_failure = writer.latest_dispatch_failure(&task.id).await?;
    let branch = git_info
        .as_ref()
        .and_then(|gi| gi.branch.clone())
        .or_else(|| {
            latest_failure
                .as_ref()
                .filter(|f| {
                    !f.worktree_path.is_empty()
                        && canonical_or_clean_path(Path::new(&f.worktree_path)) == wt_canon
                        && !f.branch.trim().is_empty()
                })
                .map(|f| f.branch.clone())
        })
        .or_else(|| {
            preflight
                .latest_dispatch
                .as_ref()
                .filter(|d| {
                    !d.worktree_path.is_empty()
                        && canonical_or_clean_path(Path::new(&d.worktree_path)) == wt_canon
                        && !d.branch.trim().is_empty()
                })
                .map(|d| d.branch.clone())
        })
        .unwrap_or_default();

    // Reject worktree/cwd or branch that plainly names a different task.
    let wt_basename = Path::new(&worktree_path)
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("");
    if let Some(other_id) = detect_foreign_task_id(wt_basename, &task.id, cfg.branch_prefix()) {
        return Err(HerdrError::InvalidInput(format!(
            "cannot attach task {} to pane {}: pane worktree {worktree_path} belongs to different task {other_id}",
            task.id, pane.pane_id
        ))
        .into());
    }
    let raw_basename = Path::new(raw_cwd)
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("");
    if raw_basename != wt_basename {
        if let Some(other_id) = detect_foreign_task_id(raw_basename, &task.id, cfg.branch_prefix())
        {
            return Err(HerdrError::InvalidInput(format!(
                "cannot attach task {} to pane {}: pane cwd {raw_cwd} belongs to different task {other_id}",
                task.id, pane.pane_id
            ))
            .into());
        }
    }
    if !branch.is_empty() {
        if let Some(other_id) = detect_foreign_task_id(&branch, &task.id, cfg.branch_prefix()) {
            return Err(HerdrError::InvalidInput(format!(
                "cannot attach task {} to pane {}: checked-out branch {:?} in {worktree_path} belongs to different task {other_id}",
                task.id, pane.pane_id, branch
            ))
            .into());
        }
    }

    // Verify worktree belongs to this task's configured repository and does not
    // conflict with an existing worktree already created for this task.
    if task.repo.is_some() || cfg.repo.is_some() {
        let (repo_label, repo_path) = resolve_repo_path(cfg, task.repo.as_deref())?;
        let repo_canon = canonical_or_clean_path(&repo_path);
        let repo_dir_name = Path::new(&repo_canon)
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or("");

        if let Some(ws_root) = pane
            .workspace_repo_root
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            if canonical_or_clean_path(Path::new(ws_root)) != repo_canon {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: pane workspace repository {ws_root} does not match task repo {repo_label} ({})",
                    task.id,
                    pane.pane_id,
                    repo_path.display()
                ))
                .into());
            }
        }

        if let Some(repo_common) = git_common_dir_async(repo_path.clone()).await {
            let repo_common_canon = canonical_or_clean_path(&repo_common);
            if let Some(ref gi) = git_info {
                if canonical_or_clean_path(&gi.common_dir) != repo_common_canon {
                    return Err(HerdrError::InvalidInput(format!(
                        "cannot attach task {} to pane {}: pane worktree {worktree_path} belongs to a different git repository than task repo {repo_label} ({})",
                        task.id,
                        pane.pane_id,
                        repo_path.display()
                    ))
                    .into());
                }
            } else if Path::new(&worktree_path).is_dir() {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: pane cwd {worktree_path} is not a git worktree of task repo {repo_label} ({})",
                    task.id,
                    pane.pane_id,
                    repo_path.display()
                ))
                .into());
            }

            if let Ok(existing_wts) = list_git_worktrees_async(repo_path.clone()).await {
                let expected_branch = branch_for_task(cfg.branch_prefix(), &task.id, &task.title);
                let expected_target_canon =
                    qm_herdr::worktree_target_path(worktree_root, &repo_path, &expected_branch)
                        .ok()
                        .map(|p| canonical_or_clean_path(&p));
                let task_existing_wt = existing_wts.into_iter().find(|wt| {
                    if wt.is_bare || wt.is_prunable || !wt.path.is_dir() {
                        return false;
                    }
                    let existing_canon = canonical_or_clean_path(&wt.path);
                    if existing_canon == repo_canon {
                        return false;
                    }
                    let branch_matches = wt.branch.as_deref().is_some_and(|b| {
                        is_branch_for_task(cfg.branch_prefix(), &task.id, &task.title, b)
                    });
                    let path_matches = expected_target_canon
                        .as_deref()
                        .is_some_and(|exp| exp == existing_canon);
                    branch_matches || path_matches
                });
                if let Some(existing_wt) = task_existing_wt {
                    let existing_canon = canonical_or_clean_path(&existing_wt.path);
                    if existing_canon != wt_canon {
                        return Err(HerdrError::InvalidInput(format!(
                            "cannot attach task {} to pane {}: task {} already has worktree {}, which does not match pane cwd {worktree_path}",
                            task.id,
                            pane.pane_id,
                            task.id,
                            existing_wt.path.display()
                        ))
                        .into());
                    }
                }
            }
        }

        if git_info.is_none() {
            let wt_root_canon = canonical_or_clean_path(worktree_root);
            let under_wt_root = path_is_same_or_under(&wt_canon, &wt_root_canon);
            let under_repo = path_is_same_or_under(&wt_canon, &repo_canon);
            if !under_wt_root && !under_repo {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: pane cwd {worktree_path} is outside task repo {repo_label} ({}) and worktree root {}",
                    task.id,
                    pane.pane_id,
                    repo_path.display(),
                    worktree_root.display()
                ))
                .into());
            }
            if under_wt_root {
                if let Some(rel) = wt_canon
                    .strip_prefix(&wt_root_canon)
                    .map(|s| s.trim_start_matches('/'))
                    .filter(|s| !s.is_empty())
                {
                    let mut segs = rel.split('/');
                    if let (Some(first), Some(_second)) = (segs.next(), segs.next()) {
                        if !repo_dir_name.is_empty()
                            && first != repo_dir_name
                            && first != repo_label
                        {
                            return Err(HerdrError::InvalidInput(format!(
                                "cannot attach task {} to pane {}: pane worktree {worktree_path} belongs to repository {:?}, not task repo {repo_label:?}",
                                task.id, pane.pane_id, first
                            ))
                            .into());
                        }
                    }
                }
            }
        }
    }

    if let Some(ref prev_fail) = latest_failure {
        if !prev_fail.worktree_path.trim().is_empty() {
            let prev_canon = canonical_or_clean_path(Path::new(&prev_fail.worktree_path));
            let prev_exists = git_info.is_none() || Path::new(&prev_fail.worktree_path).is_dir();
            if prev_canon != wt_canon
                && prev_exists
                && !path_mentions_task(wt_basename, &task.id, cfg.branch_prefix())
            {
                return Err(HerdrError::InvalidInput(format!(
                    "cannot attach task {} to pane {}: task {} has existing worktree {} from prior dispatch attempt, which does not match pane cwd {worktree_path}",
                    task.id, pane.pane_id, task.id, prev_fail.worktree_path
                ))
                .into());
            }
        }
    }

    // Refuse if another non-closed task already owns this pane or worktree.
    if let Some(conflict) = writer
        .find_conflicting_active_dispatch(&task.id, &pane.pane_id, &worktree_path)
        .await?
    {
        let reason = if conflict.dispatch.pane_id == pane.pane_id {
            format!(
                "cannot attach task {} to pane {}: pane {} is already bound to active task {}",
                task.id, pane.pane_id, pane.pane_id, conflict.task_id
            )
        } else {
            format!(
                "cannot attach task {} to pane {}: worktree {worktree_path} is already bound to active task {}",
                task.id, pane.pane_id, conflict.task_id
            )
        };
        return Err(StoreError::Conflict(reason).into());
    }

    let model = req
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
        .or_else(|| extract_model_from_argv(&agent_kind, &pane.foreground_argv))
        .or_else(|| {
            latest_failure
                .as_ref()
                .filter(|f| {
                    f.pane_id == pane.pane_id
                        || (!f.worktree_path.is_empty()
                            && canonical_or_clean_path(Path::new(&f.worktree_path)) == wt_canon)
                })
                .and_then(|f| f.model.clone())
        });

    let res = writer
        .attach_dispatch(&RecordDispatchAttachInput {
            dispatch: RecordDispatchInput {
                task_id: task.id.clone(),
                actor,
                agent_name,
                agent_kind,
                model,
                mode: req.mode,
                workspace_id: pane.workspace_id.clone(),
                pane_id: pane.pane_id.clone(),
                tab_id: pane.tab_id.clone(),
                worktree_path,
                branch,
                claim_fencing: 0, // Populated atomically by attach_dispatch.
                retries: DispatchRetrySummary::default(),
                now: None,
            },
            ttl_seconds: req.ttl_seconds,
            fence,
        })
        .await?;

    if let Ok(fresh_detail) = writer.task_detail(&res.dispatch.task_id, 0).await {
        let pane_meta = pane_metadata_from_task_detail(
            &fresh_detail,
            Some(res.dispatch.mode),
            None,
            Some(&res.dispatch.agent_name),
        );
        report_pane_metadata_best_effort(herdr, &res.dispatch.pane_id, &pane_meta).await;
    }

    if req.focus {
        herdr
            .focus_dispatch(
                &res.dispatch.workspace_id,
                &res.dispatch.pane_id,
                &res.dispatch.agent_name,
            )
            .await?;
    }

    Ok(DispatchOutput {
        task_id: res.dispatch.task_id,
        already_running: false,
        mode: res.dispatch.mode,
        agent_name: res.dispatch.agent_name,
        agent_kind: res.dispatch.agent_kind,
        model: res.dispatch.model,
        workspace_id: res.dispatch.workspace_id,
        pane_id: res.dispatch.pane_id,
        tab_id: res.dispatch.tab_id,
        worktree_path: res.dispatch.worktree_path,
        worktree_reused: true,
        workspace_reused: true,
        branch: res.dispatch.branch,
        claim_fencing: res.dispatch.claim_fencing,
        event_id: Some(res.dispatch.event_id),
        focused: req.focus,
        attached: true,
        attach_event_id: Some(res.attach_event_id),
        fence: Some(res.fence),
        retries: res.dispatch.retries,
    })
}

fn format_pid_suffix(pid: Option<u32>) -> String {
    pid.map(|p| format!(" pid {p}")).unwrap_or_default()
}

fn path_is_same_or_under(path: &str, root: &str) -> bool {
    if path == root {
        return true;
    }
    let root_prefix = root.trim_end_matches('/');
    path.strip_prefix(root_prefix)
        .is_some_and(|rest| rest.starts_with('/'))
}

fn path_mentions_task(basename: &str, task_id: &str, branch_prefix: &str) -> bool {
    let lower = basename.to_ascii_lowercase();
    let expected = agent_name_for_task(task_id);
    if lower == expected || lower.starts_with(&format!("{expected}-")) {
        return true;
    }
    let clean_prefix = qm_store::sanitize_slug(branch_prefix);
    if !clean_prefix.is_empty() {
        let prefixed = format!("{clean_prefix}-{expected}");
        if lower == prefixed || lower.starts_with(&format!("{prefixed}-")) {
            return true;
        }
    }
    false
}

/// Resolves a task to its recorded dispatch and (unless `report_only` is true)
/// focuses it in Herdr.
pub async fn execute_focus(
    store: &Store,
    herdr: &dyn HerdrBackend,
    task_id: &str,
    report_only: bool,
) -> Result<FocusOutput, CliError> {
    let record = store.latest_dispatch(task_id).await?;
    let Some(dispatch) = record else {
        return Ok(FocusOutput {
            task_id: task_id.to_string(),
            dispatched: false,
            focused: false,
            focus_target: None,
            dispatch: None,
        });
    };

    if report_only {
        return Ok(FocusOutput {
            task_id: dispatch.task_id.clone(),
            dispatched: true,
            focused: false,
            focus_target: None,
            dispatch: Some(dispatch),
        });
    }

    let focus_target = herdr
        .focus_dispatch(
            &dispatch.workspace_id,
            &dispatch.pane_id,
            &dispatch.agent_name,
        )
        .await?;
    Ok(FocusOutput {
        task_id: dispatch.task_id.clone(),
        dispatched: true,
        focused: true,
        focus_target: Some(focus_target),
        dispatch: Some(dispatch),
    })
}

#[cfg(test)]
mod tests {
    use std::collections::{BTreeMap, BTreeSet};
    use std::fs;
    use std::path::{Path, PathBuf};
    use std::sync::Mutex;
    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    use qm_herdr::{
        AgentInfo, AgentReadiness, BoxFuture, InspectedPane, OpenedPane, PaneFenceProbe,
        RunningAgent, StartedAgent,
    };
    use qm_store::{
        clean_posix_path, AgentSection, AttachFenceStatus, CatchupData, ClaimTaskInput,
        ConnectConfig, CreateTaskInput, NeedsYouTask, OperatorCloseInput, SetHoldInput,
        SiblingActivityItem, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
        DISPATCH_FAILED_NOTE_PREFIX, EVENT_TASK_DISPATCHED, EVENT_TASK_DISPATCH_ATTACHED,
        EVENT_TASK_DISPATCH_FAILED,
    };
    use tokio_postgres::{Config as PgConfig, NoTls};

    use super::*;
    use crate::render::{render_catchup, render_dispatch_output};

    const DISPATCH_UNIT_DB: &str = "quartermaster_v1_dispatch_unit_test";
    const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
    const DISPATCH_UNIT_LOCK_KEY: i64 = 0x514d_5631_4453_5054;

    #[derive(Default)]
    struct FakeHerdrState {
        running: BTreeMap<String, RunningAgent>,
        inspected_panes: BTreeMap<String, InspectedPane>,
        open_requests: Vec<OpenPaneRequest>,
        start_requests: Vec<StartAgentRequest>,
        prompts: Vec<(String, String)>,
        focus_calls: Vec<(String, String, String)>,
        fail_next_open: Option<String>,
        fail_start_not_ready_remaining: usize,
        fail_start_not_ready_forever: bool,
        fail_start_pane_busy_remaining: usize,
        fail_start_pane_busy_forever: bool,
        readiness_not_ready_remaining: usize,
        readiness_never_ready: bool,
        readiness_checks: usize,
        fail_prompt_not_ready_remaining: usize,
        fail_prompt_not_ready_forever: bool,
        fail_prompt_pane_busy_remaining: usize,
        fail_prompt_pane_busy_forever: bool,
        require_agy_trusted_in: Option<PathBuf>,
        next_ws: usize,
    }

    #[derive(Default)]
    struct FakeHerdr {
        state: Mutex<FakeHerdrState>,
    }

    impl HerdrBackend for FakeHerdr {
        fn find_running_agent<'a>(
            &'a self,
            agent_name: &'a str,
            recorded_pane_id: Option<&'a str>,
        ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
            let found = {
                let st = self.state.lock().unwrap();
                st.running.get(agent_name).cloned().or_else(|| {
                    recorded_pane_id
                        .and_then(|pid| st.running.values().find(|a| a.pane_id == pid).cloned())
                })
            };
            Box::pin(async move { Ok(found) })
        }

        fn open_or_reuse_pane<'a>(
            &'a self,
            req: &'a OpenPaneRequest,
        ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
            let res = {
                let mut st = self.state.lock().unwrap();
                st.open_requests.push(req.clone());
                if let Some(msg) = st.fail_next_open.take() {
                    Err(HerdrError::Rpc {
                        method: "workspace.create".to_string(),
                        code: "workspace_failed".to_string(),
                        message: msg,
                    })
                } else {
                    st.next_ws += 1;
                    let n = st.next_ws;
                    Ok(OpenedPane {
                        workspace_id: format!("w{n}"),
                        tab_id: Some(format!("w{n}:t1")),
                        pane_id: format!("w{n}:p1"),
                        reused_workspace: false,
                    })
                }
            };
            Box::pin(async move { res })
        }

        fn check_agent_readiness<'a>(
            &'a self,
            agent_name: &'a str,
            _pane_id: &'a str,
        ) -> BoxFuture<'a, Result<AgentReadiness, HerdrError>> {
            let res = {
                let mut st = self.state.lock().unwrap();
                st.readiness_checks += 1;
                if st.readiness_never_ready {
                    Ok(AgentReadiness::NotReady {
                        reason: "pane interactive_ready is false (stuck at startup prompt)"
                            .to_string(),
                    })
                } else if st.readiness_not_ready_remaining > 0 {
                    st.readiness_not_ready_remaining -= 1;
                    Ok(AgentReadiness::NotReady {
                        reason: "pane interactive_ready is false".to_string(),
                    })
                } else if st.running.contains_key(agent_name) {
                    Ok(AgentReadiness::Ready)
                } else {
                    Ok(AgentReadiness::NotFound)
                }
            };
            Box::pin(async move { res })
        }

        fn start_agent<'a>(
            &'a self,
            req: &'a StartAgentRequest,
        ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
            let res = {
                let mut st = self.state.lock().unwrap();
                st.start_requests.push(req.clone());
                let fail_pane_busy = if st.fail_start_pane_busy_forever {
                    true
                } else if st.fail_start_pane_busy_remaining > 0 {
                    st.fail_start_pane_busy_remaining -= 1;
                    true
                } else {
                    false
                };
                let fail_not_ready = if st.fail_start_not_ready_forever {
                    true
                } else if st.fail_start_not_ready_remaining > 0 {
                    st.fail_start_not_ready_remaining -= 1;
                    true
                } else {
                    false
                };
                if fail_pane_busy {
                    Err(HerdrError::Rpc {
                        method: "agent.start".to_string(),
                        code: "agent_pane_busy".to_string(),
                        message: format!(
                            "agent target pane {} is not an available shell",
                            req.pane_id
                        ),
                    })
                } else if fail_not_ready {
                    Err(HerdrError::Rpc {
                        method: "agent.start".to_string(),
                        code: "agent_not_ready".to_string(),
                        message: "pane not interactive yet".to_string(),
                    })
                } else {
                    let ws_id = req.pane_id.split(':').next().unwrap_or("w1").to_string();
                    let cwd = st.open_requests.last().map(|r| r.worktree_path.clone());
                    if req.kind == "agy" {
                        if let Some(settings_path) = st.require_agy_trusted_in.clone() {
                            let expected = cwd.clone().unwrap_or_default();
                            let raw = fs::read_to_string(&settings_path).unwrap_or_else(|e| {
                                panic!(
                                    "expected agy settings at {} before agent.start: {e}",
                                    settings_path.display()
                                )
                            });
                            let val: serde_json::Value =
                                serde_json::from_str(&raw).expect("valid agy settings json");
                            let trusted = val["trustedWorkspaces"]
                                .as_array()
                                .expect("trustedWorkspaces array");
                            assert!(
                                trusted.iter().any(|v| v.as_str() == Some(expected.as_str())),
                                "worktree {expected} must be trusted before agent.start, found {trusted:?}"
                            );
                        }
                    }
                    st.running.insert(
                        req.agent_name.clone(),
                        RunningAgent {
                            name: req.agent_name.clone(),
                            agent_kind: req.kind.clone(),
                            status: "idle".to_string(),
                            workspace_id: ws_id.clone(),
                            tab_id: format!("{ws_id}:t1"),
                            pane_id: req.pane_id.clone(),
                            cwd: cwd.clone(),
                        },
                    );
                    Ok(StartedAgent {
                        agent: AgentInfo {
                            name: Some(req.agent_name.clone()),
                            agent: Some(req.kind.clone()),
                            agent_status: "idle".to_string(),
                            pane_id: req.pane_id.clone(),
                            tab_id: format!("{ws_id}:t1"),
                            workspace_id: ws_id,
                            cwd,
                            focused: false,
                            state_change_seq: 1,
                        },
                        argv: req.args.clone(),
                    })
                }
            };
            Box::pin(async move { res })
        }

        fn prompt_agent<'a>(
            &'a self,
            target: &'a str,
            text: &'a str,
        ) -> BoxFuture<'a, Result<(), HerdrError>> {
            let res = {
                let mut st = self.state.lock().unwrap();
                let fail_pane_busy = if st.fail_prompt_pane_busy_forever {
                    true
                } else if st.fail_prompt_pane_busy_remaining > 0 {
                    st.fail_prompt_pane_busy_remaining -= 1;
                    true
                } else {
                    false
                };
                let fail_not_ready = if st.fail_prompt_not_ready_forever {
                    true
                } else if st.fail_prompt_not_ready_remaining > 0 {
                    st.fail_prompt_not_ready_remaining -= 1;
                    true
                } else {
                    false
                };
                if fail_pane_busy {
                    Err(HerdrError::Rpc {
                        method: "agent.prompt".to_string(),
                        code: "agent_pane_busy".to_string(),
                        message: "target pane is busy".to_string(),
                    })
                } else if fail_not_ready {
                    Err(HerdrError::Rpc {
                        method: "agent.prompt".to_string(),
                        code: "agent_not_ready".to_string(),
                        message: "agent pane not interactive yet".to_string(),
                    })
                } else {
                    st.prompts.push((target.to_string(), text.to_string()));
                    Ok(())
                }
            };
            Box::pin(async move { res })
        }

        fn focus_dispatch<'a>(
            &'a self,
            workspace_id: &'a str,
            pane_id: &'a str,
            agent_name: &'a str,
        ) -> BoxFuture<'a, Result<String, HerdrError>> {
            self.state.lock().unwrap().focus_calls.push((
                workspace_id.to_string(),
                pane_id.to_string(),
                agent_name.to_string(),
            ));
            let target = format!("agent:{agent_name}");
            Box::pin(async move { Ok(target) })
        }

        fn inspect_pane<'a>(
            &'a self,
            pane_id: &'a str,
        ) -> BoxFuture<'a, Result<Option<InspectedPane>, HerdrError>> {
            let found = self
                .state
                .lock()
                .unwrap()
                .inspected_panes
                .get(pane_id)
                .cloned();
            Box::pin(async move { Ok(found) })
        }
    }

    struct FakeWorktrees {
        root: PathBuf,
        calls: Mutex<Vec<String>>,
    }

    impl WorktreePreparer for FakeWorktrees {
        fn prepare(
            &self,
            _repo_path: &Path,
            _worktree_root: &Path,
            branch_prefix: &str,
            _base_branch: &str,
            task_id: &str,
            _task_title: &str,
        ) -> Result<WorktreePrep, HerdrError> {
            let mut calls = self.calls.lock().unwrap();
            let reused = calls.iter().any(|id| id == task_id);
            calls.push(task_id.to_string());
            Ok(WorktreePrep {
                path: self.root.join(task_id),
                branch: format!("{branch_prefix}{task_id}"),
                reused,
            })
        }
    }

    async fn setup_unit_store(
        test_name: &str,
    ) -> Option<(
        Store,
        WriteStore,
        tokio_postgres::Client,
        tokio::task::JoinHandle<()>,
    )> {
        let host = match std::env::var("QM_PG_SOCKET") {
            Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
            _ => {
                eprintln!("skipping {test_name}: QM_PG_SOCKET not set");
                return None;
            }
        };
        assert_ne!(
            clean_posix_path(&host),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "tests must never target the live socket"
        );
        let user = std::env::var("QM_PG_USER")
            .ok()
            .filter(|v| !v.trim().is_empty())
            .unwrap_or_else(|| DEFAULT_PG_USER.to_string());

        assert_ne!(DISPATCH_UNIT_DB, DEFAULT_PG_DB);
        let mut admin_cfg = PgConfig::new();
        admin_cfg.host(&host);
        admin_cfg.dbname("postgres");
        admin_cfg.user(&user);
        let Ok((pg, conn)) = admin_cfg.connect(NoTls).await else {
            eprintln!("skipping {test_name}: cannot connect to {host}");
            return None;
        };
        let pg_driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        pg.execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
            .await
            .unwrap();
        if pg
            .query_opt(
                "SELECT 1 FROM pg_database WHERE datname = $1",
                &[&DISPATCH_UNIT_DB],
            )
            .await
            .unwrap()
            .is_none()
        {
            pg.batch_execute(&format!("CREATE DATABASE \"{DISPATCH_UNIT_DB}\""))
                .await
                .unwrap();
        }
        let _ = pg
            .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
            .await;
        drop(pg);
        let _ = pg_driver.await;

        let mut db_cfg = PgConfig::new();
        db_cfg.host(&host);
        db_cfg.dbname(DISPATCH_UNIT_DB);
        db_cfg.user(&user);
        let (admin, conn) = db_cfg.connect(NoTls).await.unwrap();
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        admin
            .execute("SELECT pg_advisory_lock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await
            .unwrap();
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .unwrap();

        let cfg = ConnectConfig::new(host, DISPATCH_UNIT_DB, user);
        let writer = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
        writer.migrate().await.unwrap();
        let writer = WriteStore::connect(cfg.clone()).await.unwrap();
        let store = Store::connect(cfg).await.unwrap();
        Some((store, writer, admin, driver))
    }

    #[tokio::test]
    async fn fake_backend_covers_dispatch_idempotency_verify_rollback_refusals_and_focus() {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "fake_backend_covers_dispatch_idempotency_verify_rollback_refusals_and_focus",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp =
            std::env::temp_dir().join(format!("qm-dispatch-unit-{}-{nanos}", std::process::id()));
        let fake_repo = tmp.join("demo");
        fs::create_dir_all(&fake_repo).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());
        cfg.agents.insert(
            "claude".to_string(),
            AgentSection {
                args: vec!["--model".to_string(), "default-model".to_string()],
                env: vec!["CUSTOM_FLAG=1".to_string()],
                model: None,
            },
        );

        let herdr = FakeHerdr::default();
        let worktrees = FakeWorktrees {
            root: tmp.join("worktrees"),
            calls: Mutex::new(Vec::new()),
        };

        let task = writer
            .create_task(&CreateTaskInput {
                title: "Implement feature X".to_string(),
                description: "Feature X description".to_string(),
                acceptance_criteria: "- Feature X works\n- Tests pass\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        // 1. Pre-pane launch failure rolls back the newly acquired claim cleanly.
        herdr.state.lock().unwrap().fail_next_open =
            Some("workspace creation unavailable".to_string());
        let err = execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task.id.clone(),
                agent_kind: None,
                model: Some("override-model".to_string()),
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .unwrap_err();
        assert!(err.to_string().contains("workspace creation unavailable"));
        let after_fail = store.task_detail(&task.id, 10).await.unwrap();
        assert_eq!(after_fail.status, "open");
        assert!(after_fail.claim.claimed_by.is_empty());
        assert_eq!(after_fail.claim.fencing, 1);
        assert!(store.latest_dispatch(&task.id).await.unwrap().is_none());

        // 2. Successful dispatch claims with fencing=2, arms QUARTERMASTER_TASK,
        //    applies --model override, prompts with prime, and records event + note.
        let out = execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task.id.clone(),
                agent_kind: None,
                model: Some("override-model".to_string()),
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: Some(3600),
                notes_limit: 20,
            },
        )
        .await
        .unwrap();
        assert!(!out.already_running);
        assert_eq!(out.agent_kind, "claude");
        assert_eq!(out.claim_fencing, 2);
        assert_eq!(out.model.as_deref(), Some("override-model"));

        {
            let st = herdr.state.lock().unwrap();
            let last_open = st.open_requests.last().unwrap();
            assert_eq!(
                last_open.env.get(QM_WORKER_TASK_ENV).map(String::as_str),
                Some(task.id.as_str())
            );
            assert_eq!(
                last_open.env.get("CUSTOM_FLAG").map(String::as_str),
                Some("1")
            );
            let last_start = st.start_requests.last().unwrap();
            assert_eq!(last_start.args, vec!["--model", "override-model"]);
            let (_target, prompt) = st.prompts.last().unwrap();
            assert!(prompt.contains("Feature X works"));
            assert!(prompt.contains("cannot attest"));
        }

        // 3. Re-running dispatch while already running is idempotent (no new pane/prompt/event).
        let open_count_before = herdr.state.lock().unwrap().open_requests.len();
        let prompt_count_before = herdr.state.lock().unwrap().prompts.len();
        let redispatch = execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task.id.clone(),
                agent_kind: Some("codex".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: true,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .unwrap();
        assert!(redispatch.already_running);
        assert!(redispatch.focused);
        assert_eq!(redispatch.pane_id, out.pane_id);
        assert_eq!(
            herdr.state.lock().unwrap().open_requests.len(),
            open_count_before
        );
        assert_eq!(
            herdr.state.lock().unwrap().prompts.len(),
            prompt_count_before
        );

        // 4. Verify dispatch primes the pane with evaluation skeleton + worker fence.
        let verify_task = writer
            .create_task(&CreateTaskInput {
                title: "Verify target".to_string(),
                acceptance_criteria: "- Criterion A\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let vout = execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: verify_task.id.clone(),
                agent_kind: Some("claude".to_string()),
                model: None,
                mode: DispatchMode::Verify,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .unwrap();
        assert_eq!(vout.mode, DispatchMode::Verify);
        {
            let st = herdr.state.lock().unwrap();
            let last_open = st.open_requests.last().unwrap();
            assert_eq!(
                last_open.env.get(QM_WORKER_TASK_ENV).map(String::as_str),
                Some(verify_task.id.as_str())
            );
            let (_target, prompt) = st.prompts.last().unwrap();
            assert!(prompt.contains("Evaluation skeleton"));
            assert!(prompt.contains("\"criterion\": \"Criterion A\""));
            assert!(prompt.contains("never `close --attest`"));
        }

        // 5. Refusals (held, blocked, claimed-by-other, closed) never touch Herdr open_or_reuse_pane.
        let opens_before_refusals = herdr.state.lock().unwrap().open_requests.len();
        let held_task = writer
            .create_task(&CreateTaskInput {
                title: "Held".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        writer
            .set_hold(&SetHoldInput {
                task_id: held_task.id.clone(),
                reason: "wait".to_string(),
                by_actor: "tj".to_string(),
                until: None,
                now: None,
            })
            .await
            .unwrap();
        assert!(execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: held_task.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .is_err());

        let claimed_task = writer
            .create_task(&CreateTaskInput {
                title: "Claimed elsewhere".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        writer
            .claim_task(&ClaimTaskInput {
                task_id: claimed_task.id.clone(),
                actor: "alice".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        assert!(execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: claimed_task.id.clone(),
                agent_kind: Some("claude".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .is_err());

        let closed_task = writer
            .create_task(&CreateTaskInput {
                title: "Closed".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        writer
            .close_by_operator(&OperatorCloseInput {
                task_id: closed_task.id.clone(),
                actor: "tj".to_string(),
                reason: "done".to_string(),
                now: None,
            })
            .await
            .unwrap();
        assert!(execute_dispatch(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: closed_task.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
        )
        .await
        .is_err());

        assert_eq!(
            herdr.state.lock().unwrap().open_requests.len(),
            opens_before_refusals
        );

        // 6. Focus: undispatched, report-only (--json), and interactive focus.
        let focus_none = execute_focus(&store, &herdr, &held_task.id, false)
            .await
            .unwrap();
        assert!(!focus_none.dispatched);
        assert!(!focus_none.focused);

        let focus_calls_before = herdr.state.lock().unwrap().focus_calls.len();
        let focus_report = execute_focus(&store, &herdr, &task.id, true).await.unwrap();
        assert!(focus_report.dispatched);
        assert!(!focus_report.focused);
        assert_eq!(
            herdr.state.lock().unwrap().focus_calls.len(),
            focus_calls_before
        );

        let focus_live = execute_focus(&store, &herdr, &task.id, false)
            .await
            .unwrap();
        assert!(focus_live.dispatched);
        assert!(focus_live.focused);
        assert_eq!(
            herdr.state.lock().unwrap().focus_calls.len(),
            focus_calls_before + 1
        );

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[tokio::test]
    async fn dispatch_waits_for_transient_not_ready_and_delivers_prime_without_rollback() {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_waits_for_transient_not_ready_and_delivers_prime_without_rollback",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp =
            std::env::temp_dir().join(format!("qm-dispatch-ready-{}-{nanos}", std::process::id()));
        let fake_repo = tmp.join("demo");
        fs::create_dir_all(&fake_repo).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(25),
            timeout: Duration::from_secs(2),
        };

        let herdr = FakeHerdr::default();
        let worktrees = FakeWorktrees {
            root: tmp.join("worktrees"),
            calls: Mutex::new(Vec::new()),
        };

        // Case A: pane reports not-ready transiently (3 times), then ready.
        let task_a = writer
            .create_task(&CreateTaskInput {
                title: "Transient readiness poll".to_string(),
                acceptance_criteria: "- Prime delivered cleanly\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        herdr.state.lock().unwrap().readiness_not_ready_remaining = 3;

        let out_a = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_a.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect("transient not-ready must succeed after polling readiness");

        assert!(!out_a.already_running);
        assert_eq!(out_a.claim_fencing, 1);
        assert!(out_a.event_id.is_some());

        let detail_a = store.task_detail(&task_a.id, 10).await.unwrap();
        assert_eq!(detail_a.status, "in_progress");
        assert_eq!(detail_a.claim.claimed_by, "claude");
        assert_eq!(detail_a.claim.fencing, 1);
        assert!(store.latest_dispatch(&task_a.id).await.unwrap().is_some());

        let events_a = store
            .list_events(0, Some("task"), Some(&task_a.id), 50)
            .await
            .unwrap();
        assert!(events_a.iter().any(|e| e.kind == EVENT_TASK_DISPATCHED));
        assert!(
            !events_a.iter().any(|e| e.kind == "task.unclaimed"),
            "claim must NOT be rolled back on transient not-ready"
        );
        assert!(
            !events_a
                .iter()
                .any(|e| e.kind == EVENT_TASK_DISPATCH_FAILED),
            "no failure event expected when transient not-ready recovers"
        );
        {
            let st = herdr.state.lock().unwrap();
            assert!(st.readiness_checks >= 4);
            assert_eq!(st.prompts.len(), 1);
            assert!(st.prompts[0].1.contains("Prime delivered cleanly"));
        }

        // Case B: transient agent_not_ready across start_agent, readiness, and prompt_agent.
        let task_b = writer
            .create_task(&CreateTaskInput {
                title: "Transient start and prompt retry".to_string(),
                acceptance_criteria: "- Retries succeed without rollback\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        {
            let mut st = herdr.state.lock().unwrap();
            st.fail_start_not_ready_remaining = 2;
            st.readiness_not_ready_remaining = 2;
            st.fail_prompt_not_ready_remaining = 2;
        }

        let out_b = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_b.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect("transient agent_not_ready on start/prompt must recover");

        assert_eq!(out_b.claim_fencing, 1);
        let detail_b = store.task_detail(&task_b.id, 10).await.unwrap();
        assert_eq!(detail_b.status, "in_progress");
        assert_eq!(detail_b.claim.claimed_by, "claude");
        assert_eq!(detail_b.claim.fencing, 1);
        assert!(store.latest_dispatch(&task_b.id).await.unwrap().is_some());

        let events_b = store
            .list_events(0, Some("task"), Some(&task_b.id), 50)
            .await
            .unwrap();
        assert!(events_b.iter().any(|e| e.kind == EVENT_TASK_DISPATCHED));
        assert!(!events_b.iter().any(|e| e.kind == "task.unclaimed"));

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[tokio::test]
    async fn dispatch_never_ready_fails_loudly_visible_in_catchup_and_releases_claim_after_record()
    {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_never_ready_fails_loudly_visible_in_catchup_and_releases_claim_after_record",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp = std::env::temp_dir().join(format!(
            "qm-dispatch-never-ready-{}-{nanos}",
            std::process::id()
        ));
        let fake_repo = tmp.join("demo");
        fs::create_dir_all(&fake_repo).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(20),
            timeout: Duration::from_millis(80),
        };

        let herdr = FakeHerdr::default();
        herdr.state.lock().unwrap().readiness_never_ready = true;
        let worktrees = FakeWorktrees {
            root: tmp.join("worktrees"),
            calls: Mutex::new(Vec::new()),
        };

        let task = writer
            .create_task(&CreateTaskInput {
                title: "Never ready pane".to_string(),
                acceptance_criteria: "- Must fail loud\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        let err = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect_err("never-ready pane must fail loudly");

        let err_text = err.to_string();
        assert!(
            err_text.contains("prime was never delivered"),
            "error should state prime was never delivered, got: {err_text}"
        );
        assert!(
            err_text.contains("startup/folder-trust prompt"),
            "error should include readiness hint, got: {err_text}"
        );
        {
            let st = herdr.state.lock().unwrap();
            assert!(st.readiness_checks >= 2);
            assert!(
                st.prompts.is_empty(),
                "must not deliver prime to a pane that never became ready"
            );
        }

        // Task state: marked needs_me (not silent return to open), claim released,
        // fencing stays monotonic, no fake task.dispatched record, and note recorded.
        let detail = store.task_detail(&task.id, 10).await.unwrap();
        assert_eq!(detail.status, "needs_me");
        assert!(detail.claim.claimed_by.is_empty());
        assert_eq!(detail.claim.fencing, 1);
        assert!(store.latest_dispatch(&task.id).await.unwrap().is_none());
        assert!(
            detail
                .notes
                .iter()
                .any(|n| n.body.starts_with(DISPATCH_FAILED_NOTE_PREFIX)
                    && n.body.contains("prime was never delivered")),
            "expected DISPATCH FAILED note stating prime was never delivered, got: {:?}",
            detail.notes
        );

        // Events prove the durable failure record (status + dispatch_failed + note)
        // existed BEFORE the claim was released.
        let events = store
            .list_events(0, Some("task"), Some(&task.id), 50)
            .await
            .unwrap();
        let status_ev = events
            .iter()
            .find(|e| e.kind == "task.status_changed" && e.payload["to"] == "needs_me")
            .expect("task.status_changed -> needs_me event");
        let fail_ev = events
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCH_FAILED)
            .expect("task.dispatch_failed event");
        let note_ev = events
            .iter()
            .find(|e| e.kind == "task.note_added")
            .expect("task.note_added event");
        let unclaim_ev = events
            .iter()
            .find(|e| e.kind == "task.unclaimed")
            .expect("task.unclaimed event");

        assert_eq!(fail_ev.payload["prime_delivered"], false);
        assert_eq!(fail_ev.payload["stage"], "readiness");
        assert_eq!(unclaim_ev.payload["fencing"], 1);
        assert_eq!(unclaim_ev.payload["status"], "needs_me");
        assert!(
            status_ev.seq < unclaim_ev.seq
                && fail_ev.seq < unclaim_ev.seq
                && note_ev.seq < unclaim_ev.seq,
            "failure record must be persisted strictly before claim release: status={} fail={} note={} unclaim={}",
            status_ev.seq,
            fail_ev.seq,
            note_ev.seq,
            unclaim_ev.seq
        );

        // Failure is visibly surfaced in quartermaster catchup (both structured and rendered).
        let catchup = store.catchup().await.unwrap();
        assert_eq!(catchup.status_counts.get("needs_me").copied(), Some(1));
        assert!(catchup.needs_you.iter().any(|t| t.id == task.id));
        assert!(catchup.recent_sibling_activity.iter().any(|a| {
            a.task_id == task.id
                && a.kind == EVENT_TASK_DISPATCH_FAILED
                && a.summary.contains("prime was never delivered")
        }));
        let rendered = render_catchup(&catchup);
        assert!(rendered.contains("Needs you (1):"));
        assert!(rendered.contains(&task.id));
        assert!(rendered.contains("dispatch failed: prime was never delivered"));

        // Permanent agent_not_ready during prompt_agent also triggers loud failure.
        {
            let mut st = herdr.state.lock().unwrap();
            st.readiness_never_ready = false;
            st.fail_prompt_not_ready_forever = true;
        }
        let task_prompt_fail = writer
            .create_task(&CreateTaskInput {
                title: "Prompt never succeeds".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let prompt_err = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_prompt_fail.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect_err("permanent prompt agent_not_ready must fail loudly");
        assert!(prompt_err.to_string().contains("prime was never delivered"));

        let pf_detail = store.task_detail(&task_prompt_fail.id, 10).await.unwrap();
        assert_eq!(pf_detail.status, "needs_me");
        assert!(pf_detail.claim.claimed_by.is_empty());
        assert_eq!(pf_detail.claim.fencing, 1);
        let pf_events = store
            .list_events(0, Some("task"), Some(&task_prompt_fail.id), 50)
            .await
            .unwrap();
        let pf_fail = pf_events
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCH_FAILED)
            .expect("task.dispatch_failed on prompt failure");
        let pf_unclaim = pf_events
            .iter()
            .find(|e| e.kind == "task.unclaimed")
            .expect("task.unclaimed on prompt failure");
        assert_eq!(pf_fail.payload["stage"], "prompt_delivery");
        assert!(pf_fail.seq < pf_unclaim.seq);

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[test]
    fn catchup_renderer_surfaces_dispatch_failure_loudly() {
        let mut status_counts = BTreeMap::new();
        status_counts.insert("needs_me".to_string(), 1);
        let data = CatchupData {
            status_counts,
            total_non_closed: 1,
            held_count: 0,
            needs_you_count: 1,
            needs_you: vec![NeedsYouTask {
                id: "t-fail01".to_string(),
                title: "Stuck worker pane".to_string(),
                priority: 1,
                claimed_by: String::new(),
                parent_id: None,
                repo: Some("demo".to_string()),
                updated_at: "2026-12-22T22:00:00Z".to_string(),
                decision_id: None,
                decision_kind: None,
                question: None,
                opened_at: None,
            }],
            awaiting_attestation: vec![],
            other_open_decisions_count: 0,
            other_open_decisions: vec![],
            active_review_loops: vec![],
            active_dispatches: vec![],
            stuck_scheduled_tasks: vec![],
            pending_cleanups_count: 0,
            pending_cleanups: vec![],
            overdue_handoffs: vec![],
            recent_sibling_activity: vec![SiblingActivityItem {
                seq: 42,
                event_id: "evt-0123456789ab".to_string(),
                kind: EVENT_TASK_DISPATCH_FAILED.to_string(),
                task_id: "t-fail01".to_string(),
                task_title: "Stuck worker pane".to_string(),
                actor: "claude".to_string(),
                summary: "dispatch failed: prime was never delivered (pane not interactive)"
                    .to_string(),
                created_at: "2026-12-22T22:00:00Z".to_string(),
            }],
            recently_closed: vec![],
        };

        let rendered = render_catchup(&data);
        assert!(rendered.contains("needs_me"));
        assert!(rendered.contains("Needs you (1):"));
        assert!(rendered.contains("t-fail01"));
        assert!(rendered.contains("dispatch failed: prime was never delivered"));
    }

    #[tokio::test]
    async fn dispatch_retries_transient_agent_pane_busy_and_records_retry_observability() {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_retries_transient_agent_pane_busy_and_records_retry_observability",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp = std::env::temp_dir().join(format!(
            "qm-dispatch-pane-busy-ok-{}-{nanos}",
            std::process::id()
        ));
        let fake_repo = tmp.join("demo");
        fs::create_dir_all(&fake_repo).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(25),
            timeout: Duration::from_secs(2),
        };

        let herdr = FakeHerdr::default();
        let worktrees = FakeWorktrees {
            root: tmp.join("worktrees"),
            calls: Mutex::new(Vec::new()),
        };

        // Case A: agent.start returns agent_pane_busy 3 times, then succeeds ->
        // one claim, prime delivered, retry count + error kind observable everywhere.
        let task_a = writer
            .create_task(&CreateTaskInput {
                title: "Transient agent_pane_busy start".to_string(),
                acceptance_criteria: "- Pane busy retries succeed with prime delivered\n"
                    .to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let digest_before = store
            .task_verification_state(&task_a.id)
            .await
            .unwrap()
            .context_digest;
        herdr.state.lock().unwrap().fail_start_pane_busy_remaining = 3;

        let out_a = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_a.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect("transient agent_pane_busy at agent.start must recover");

        assert!(!out_a.already_running);
        assert_eq!(out_a.claim_fencing, 1);
        assert_eq!(out_a.retries.count, 3);
        assert_eq!(out_a.retries.by_error_kind.get("agent_pane_busy"), Some(&3));
        assert!(render_dispatch_output(&out_a).contains("retries:   3 (agent_pane_busy=3)"));

        let detail_a = store.task_detail(&task_a.id, 10).await.unwrap();
        assert_eq!(detail_a.status, "in_progress");
        assert_eq!(detail_a.claim.claimed_by, "claude");
        assert_eq!(detail_a.claim.fencing, 1);
        assert!(detail_a
            .notes
            .iter()
            .any(|n| n.body.starts_with("DISPATCH:")
                && n.body.contains("retries=3 (agent_pane_busy=3)")));
        assert_eq!(
            store
                .task_verification_state(&task_a.id)
                .await
                .unwrap()
                .context_digest,
            digest_before,
            "DISPATCH note with retries must not perturb context_digest"
        );

        let latest_a = store
            .latest_dispatch(&task_a.id)
            .await
            .unwrap()
            .expect("latest_dispatch present");
        assert_eq!(latest_a.retries.count, 3);
        assert_eq!(
            latest_a.retries.by_error_kind.get("agent_pane_busy"),
            Some(&3)
        );

        let events_a = store
            .list_events(0, Some("task"), Some(&task_a.id), 50)
            .await
            .unwrap();
        assert_eq!(
            events_a.iter().filter(|e| e.kind == "task.claimed").count(),
            1,
            "transient retries must keep a single claim"
        );
        assert!(
            !events_a.iter().any(|e| e.kind == "task.unclaimed"),
            "claim must not be released on transient agent_pane_busy"
        );
        assert!(!events_a
            .iter()
            .any(|e| e.kind == EVENT_TASK_DISPATCH_FAILED));
        let disp_ev_a = events_a
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCHED)
            .expect("task.dispatched event");
        assert_eq!(disp_ev_a.payload["retries"]["count"], 3);
        assert_eq!(
            disp_ev_a.payload["retries"]["by_error_kind"]["agent_pane_busy"],
            3
        );
        {
            let st = herdr.state.lock().unwrap();
            assert_eq!(st.start_requests.len(), 4);
            assert_eq!(st.prompts.len(), 1);
            assert!(st.prompts[0]
                .1
                .contains("Pane busy retries succeed with prime delivered"));
        }

        // Case B: mixed transient agent_pane_busy (start + prompt) and agent_not_ready (readiness).
        let task_b = writer
            .create_task(&CreateTaskInput {
                title: "Mixed transient pane_busy and not_ready".to_string(),
                acceptance_criteria: "- Mixed transient retries recover\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        {
            let mut st = herdr.state.lock().unwrap();
            st.fail_start_pane_busy_remaining = 2;
            st.readiness_not_ready_remaining = 1;
            st.fail_prompt_pane_busy_remaining = 1;
        }

        let out_b = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_b.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect("mixed transient agent_pane_busy + agent_not_ready must recover");

        assert_eq!(out_b.claim_fencing, 1);
        assert_eq!(out_b.retries.count, 4);
        assert_eq!(out_b.retries.by_error_kind.get("agent_pane_busy"), Some(&3));
        assert_eq!(out_b.retries.by_error_kind.get("agent_not_ready"), Some(&1));

        let events_b = store
            .list_events(0, Some("task"), Some(&task_b.id), 50)
            .await
            .unwrap();
        let disp_ev_b = events_b
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCHED)
            .expect("task.dispatched for mixed retries");
        assert_eq!(disp_ev_b.payload["retries"]["count"], 4);
        assert_eq!(
            disp_ev_b.payload["retries"]["by_error_kind"]["agent_pane_busy"],
            3
        );
        assert_eq!(
            disp_ev_b.payload["retries"]["by_error_kind"]["agent_not_ready"],
            1
        );
        assert!(!events_b.iter().any(|e| e.kind == "task.unclaimed"));

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[tokio::test]
    async fn dispatch_persistent_agent_pane_busy_fails_loudly_before_claim_release() {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_persistent_agent_pane_busy_fails_loudly_before_claim_release",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp = std::env::temp_dir().join(format!(
            "qm-dispatch-pane-busy-fail-{}-{nanos}",
            std::process::id()
        ));
        let fake_repo = tmp.join("demo");
        fs::create_dir_all(&fake_repo).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(20),
            timeout: Duration::from_millis(80),
        };

        let herdr = FakeHerdr::default();
        herdr.state.lock().unwrap().fail_start_pane_busy_forever = true;
        let worktrees = FakeWorktrees {
            root: tmp.join("worktrees"),
            calls: Mutex::new(Vec::new()),
        };

        // Case A: persistent agent_pane_busy at agent.start exhausts bound -> loud failure before unclaim.
        let task = writer
            .create_task(&CreateTaskInput {
                title: "Persistently busy pane".to_string(),
                acceptance_criteria: "- Fails loud when busy past bound\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        let err = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect_err("persistent agent_pane_busy must fail loudly");

        let err_text = err.to_string();
        assert!(err_text.contains("prime was never delivered"), "{err_text}");
        assert!(err_text.contains("agent_pane_busy"), "{err_text}");
        {
            let st = herdr.state.lock().unwrap();
            assert!(
                st.start_requests.len() >= 2,
                "expected retries before exhausting bound, got {}",
                st.start_requests.len()
            );
            assert!(st.prompts.is_empty(), "must never prompt busy pane");
        }

        let detail = store.task_detail(&task.id, 10).await.unwrap();
        assert_eq!(detail.status, "needs_me");
        assert!(detail.claim.claimed_by.is_empty());
        assert_eq!(detail.claim.fencing, 1);
        assert!(store.latest_dispatch(&task.id).await.unwrap().is_none());
        assert!(
            detail.notes.iter().any(|n| {
                n.body.starts_with(DISPATCH_FAILED_NOTE_PREFIX)
                    && n.body.contains("prime was never delivered")
                    && n.body.contains("agent_pane_busy")
            }),
            "expected DISPATCH FAILED note with prime-never-delivered and agent_pane_busy: {:?}",
            detail.notes
        );

        let events = store
            .list_events(0, Some("task"), Some(&task.id), 50)
            .await
            .unwrap();
        let status_ev = events
            .iter()
            .find(|e| e.kind == "task.status_changed" && e.payload["to"] == "needs_me")
            .expect("task.status_changed -> needs_me event");
        let fail_ev = events
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCH_FAILED)
            .expect("task.dispatch_failed event");
        let note_ev = events
            .iter()
            .find(|e| e.kind == "task.note_added")
            .expect("task.note_added event");
        let unclaim_ev = events
            .iter()
            .find(|e| e.kind == "task.unclaimed")
            .expect("task.unclaimed event");

        assert_eq!(fail_ev.payload["prime_delivered"], false);
        assert_eq!(fail_ev.payload["stage"], "agent_start");
        let retry_count = fail_ev.payload["retries"]["count"]
            .as_u64()
            .expect("retries.count on task.dispatch_failed");
        assert!(retry_count >= 1);
        assert_eq!(
            fail_ev.payload["retries"]["by_error_kind"]["agent_pane_busy"].as_u64(),
            Some(retry_count)
        );
        assert_eq!(unclaim_ev.payload["fencing"], 1);
        assert_eq!(unclaim_ev.payload["status"], "needs_me");
        assert!(
            status_ev.seq < unclaim_ev.seq
                && fail_ev.seq < unclaim_ev.seq
                && note_ev.seq < unclaim_ev.seq,
            "failure record must be persisted strictly before claim release: status={} fail={} note={} unclaim={}",
            status_ev.seq,
            fail_ev.seq,
            note_ev.seq,
            unclaim_ev.seq
        );

        let catchup = store.catchup().await.unwrap();
        assert!(catchup.needs_you.iter().any(|t| t.id == task.id));
        assert!(catchup.recent_sibling_activity.iter().any(|a| {
            a.task_id == task.id
                && a.kind == EVENT_TASK_DISPATCH_FAILED
                && a.summary.contains("prime was never delivered")
        }));

        // Case B: persistent agent_pane_busy at agent.prompt also fails loudly before claim release.
        {
            let mut st = herdr.state.lock().unwrap();
            st.fail_start_pane_busy_forever = false;
            st.fail_prompt_pane_busy_forever = true;
        }
        let task_prompt = writer
            .create_task(&CreateTaskInput {
                title: "Persistently busy at prompt".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let prompt_err = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &tmp.join("worktrees"),
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: task_prompt.id.clone(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect_err("persistent prompt agent_pane_busy must fail loudly");
        assert!(prompt_err.to_string().contains("prime was never delivered"));
        assert!(prompt_err.to_string().contains("agent_pane_busy"));

        let pf_events = store
            .list_events(0, Some("task"), Some(&task_prompt.id), 50)
            .await
            .unwrap();
        let pf_fail = pf_events
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCH_FAILED)
            .expect("task.dispatch_failed on persistent prompt busy");
        let pf_unclaim = pf_events
            .iter()
            .find(|e| e.kind == "task.unclaimed")
            .expect("task.unclaimed on persistent prompt busy");
        assert_eq!(pf_fail.payload["stage"], "prompt_delivery");
        assert!(
            pf_fail.payload["retries"]["by_error_kind"]["agent_pane_busy"]
                .as_u64()
                .is_some_and(|n| n >= 1)
        );
        assert!(pf_fail.seq < pf_unclaim.seq);

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[tokio::test]
    async fn dispatch_seeds_agy_folder_trust_idempotently_skips_non_agy_and_fails_on_corrupt_file()
    {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_seeds_agy_folder_trust_idempotently_skips_non_agy_and_fails_on_corrupt_file",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp = std::env::temp_dir().join(format!(
            "qm-dispatch-agy-trust-{}-{nanos}",
            std::process::id()
        ));
        let fake_repo = tmp.join("demo");
        let wt_root = tmp.join("worktrees");
        fs::create_dir_all(&fake_repo).unwrap();
        fs::create_dir_all(&wt_root).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(25),
            timeout: Duration::from_secs(2),
        };

        let settings_path = tmp.join("agy-home/.gemini/antigravity-cli/settings.json");
        let herdr = FakeHerdr::default();
        herdr.state.lock().unwrap().require_agy_trusted_in = Some(settings_path.clone());
        let worktrees = FakeWorktrees {
            root: wt_root.clone(),
            calls: Mutex::new(Vec::new()),
        };

        // 1. Non-agy dispatches (claude, codex, pi) write nothing and do not create settings file/dir.
        for kind in ["claude", "codex", "pi"] {
            let task = writer
                .create_task(&CreateTaskInput {
                    title: format!("Non-agy task {kind}"),
                    repo: Some("demo".to_string()),
                    actor: "tj".to_string(),
                    ..Default::default()
                })
                .await
                .unwrap();
            let out = execute_dispatch_with_options(
                &writer,
                &cfg,
                &wt_root,
                &herdr,
                &worktrees,
                &DispatchRequest {
                    task_id: task.id.clone(),
                    agent_kind: Some(kind.to_string()),
                    model: None,
                    mode: DispatchMode::Work,
                    focus: false,
                    actor: None,
                    ttl_seconds: None,
                    notes_limit: 20,
                },
                DispatchOptions {
                    readiness: fast_policy,
                    agy_settings_path: Some(settings_path.clone()),
                },
            )
            .await
            .unwrap();
            assert_eq!(out.agent_kind, kind);
            assert!(
                !settings_path.exists() && !settings_path.parent().unwrap().exists(),
                "non-agy kind {kind} must not touch agy settings path"
            );
        }

        // 2. First-seed for `agy` creates missing settings file with exact absolute worktree path
        //    BEFORE `agent.start` runs (asserted inside FakeHerdr::start_agent).
        let agy_task_1 = writer
            .create_task(&CreateTaskInput {
                title: "First agy seed".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let out_1 = execute_dispatch_with_options(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: agy_task_1.id.clone(),
                agent_kind: Some("agy".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            DispatchOptions {
                readiness: fast_policy,
                agy_settings_path: Some(settings_path.clone()),
            },
        )
        .await
        .unwrap();
        assert_eq!(out_1.agent_kind, "agy");
        assert!(!out_1.worktree_reused);
        let parsed_1: serde_json::Value =
            serde_json::from_str(&fs::read_to_string(&settings_path).unwrap()).unwrap();
        assert_eq!(
            parsed_1["trustedWorkspaces"],
            serde_json::json!([out_1.worktree_path])
        );

        // 3. Existing settings with unrelated content & pre-existing trustedWorkspaces entries:
        //    adds only the new worktree entry preserving everything else byte-for-byte,
        //    and re-dispatching the same task/worktree adds no duplicate.
        let seeded_settings = concat!(
            "{\n",
            "  \"zSetting\": \"keep-order\",\n",
            "  \"aCompact\": [1, 2, 3],\n",
            "  \"trustedWorkspaces\": [\n",
            "    \"/home/tj/Work\",\n",
            "    \"/data/worktrees/other/existing\"\n",
            "  ],\n",
            "  \"statusLine\": { \"enabled\": true }\n",
            "}"
        );
        fs::write(&settings_path, seeded_settings).unwrap();

        let agy_task_2 = writer
            .create_task(&CreateTaskInput {
                title: "Preserve and reuse worktree".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let out_2a = execute_dispatch_with_options(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: agy_task_2.id.clone(),
                agent_kind: Some("agy".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            DispatchOptions {
                readiness: fast_policy,
                agy_settings_path: Some(settings_path.clone()),
            },
        )
        .await
        .unwrap();
        assert!(!out_2a.worktree_reused);

        let after_2a = fs::read_to_string(&settings_path).unwrap();
        let expected_2a = seeded_settings.replacen(
            "    \"/data/worktrees/other/existing\"\n",
            &format!(
                "    \"/data/worktrees/other/existing\",\n    \"{}\"\n",
                out_2a.worktree_path
            ),
            1,
        );
        assert_eq!(
            after_2a, expected_2a,
            "pre-existing trustedWorkspaces entries and unrelated settings must be preserved byte-for-byte"
        );

        // Simulate worker pane stopping so re-dispatch reuses the same worktree.
        herdr.state.lock().unwrap().running.clear();
        let mtime_before_reuse = fs::metadata(&settings_path).unwrap().modified().unwrap();
        let out_2b = execute_dispatch_with_options(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: agy_task_2.id.clone(),
                agent_kind: Some("agy".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            DispatchOptions {
                readiness: fast_policy,
                agy_settings_path: Some(settings_path.clone()),
            },
        )
        .await
        .unwrap();
        assert!(out_2b.worktree_reused);
        assert_eq!(out_2b.worktree_path, out_2a.worktree_path);
        assert_eq!(fs::read_to_string(&settings_path).unwrap(), after_2a);
        assert_eq!(
            fs::metadata(&settings_path).unwrap().modified().unwrap(),
            mtime_before_reuse,
            "idempotent re-dispatch must not rewrite settings file"
        );

        // 4. Unparseable existing settings file fails dispatch clearly, names the file and problem,
        //    rolls back the newly acquired claim, opens no pane, and leaves the file unmodified.
        let corrupt = "{ \"trustedWorkspaces\": [ broken";
        fs::write(&settings_path, corrupt).unwrap();
        let opens_before_err = herdr.state.lock().unwrap().open_requests.len();

        let agy_task_3 = writer
            .create_task(&CreateTaskInput {
                title: "Corrupt settings error path".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let err = execute_dispatch_with_options(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: agy_task_3.id.clone(),
                agent_kind: Some("agy".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            DispatchOptions {
                readiness: fast_policy,
                agy_settings_path: Some(settings_path.clone()),
            },
        )
        .await
        .expect_err("corrupt settings file must fail agy dispatch");

        let err_msg = err.to_string();
        assert!(
            err_msg.contains(&settings_path.display().to_string()),
            "error must name settings file path, got: {err_msg}"
        );
        assert!(
            err_msg.contains("invalid JSON"),
            "error must describe JSON parse failure, got: {err_msg}"
        );
        assert_eq!(
            fs::read_to_string(&settings_path).unwrap(),
            corrupt,
            "unparseable settings file must remain unmodified"
        );
        assert_eq!(
            herdr.state.lock().unwrap().open_requests.len(),
            opens_before_err,
            "must not open a Herdr pane when trust seeding fails"
        );
        let detail_3 = store.task_detail(&agy_task_3.id, 10).await.unwrap();
        assert_eq!(detail_3.status, "open");
        assert!(detail_3.claim.claimed_by.is_empty());

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }

    #[tokio::test]
    async fn dispatch_attach_recovers_failed_and_manual_claims_verifies_fence_and_refuses_mismatches(
    ) {
        let Some((store, writer, admin, _driver)) = setup_unit_store(
            "dispatch_attach_recovers_failed_and_manual_claims_verifies_fence_and_refuses_mismatches",
        )
        .await
        else {
            return;
        };

        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let tmp =
            std::env::temp_dir().join(format!("qm-dispatch-attach-{}-{nanos}", std::process::id()));
        let fake_repo = tmp.join("demo");
        let wt_root = tmp.join("worktrees");
        fs::create_dir_all(&fake_repo).unwrap();
        fs::create_dir_all(&wt_root).unwrap();

        let mut cfg = QmConfig {
            worker_agent: Some("claude".to_string()),
            branch_prefix: Some("tj/".to_string()),
            ..Default::default()
        };
        cfg.repos
            .insert("demo".to_string(), fake_repo.to_string_lossy().to_string());

        let fast_policy = ReadinessPolicy {
            initial_backoff: Duration::from_millis(10),
            max_backoff: Duration::from_millis(20),
            timeout: Duration::from_millis(60),
        };

        let herdr = FakeHerdr::default();
        let worktrees = FakeWorktrees {
            root: wt_root.clone(),
            calls: Mutex::new(Vec::new()),
        };

        // 1. Clean baseline dispatch to compare record shape against.
        let clean_task = writer
            .create_task(&CreateTaskInput {
                title: "Clean baseline task".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let clean_out = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: clean_task.id.clone(),
                agent_kind: Some("claude".to_string()),
                model: Some("model-x".to_string()),
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .unwrap();
        let clean_focus = execute_focus(&store, &herdr, &clean_task.id, true)
            .await
            .unwrap();
        assert!(clean_focus.dispatched);
        let clean_out_json = serde_json::to_value(&clean_out).unwrap();
        assert!(
            clean_out_json.get("attached").is_none()
                && clean_out_json.get("attach_event_id").is_none()
                && clean_out_json.get("fence").is_none(),
            "clean dispatch JSON output must remain unchanged: {clean_out_json}"
        );

        // 2. Simulate a failed dispatch (readiness never ready -> needs_me + unclaimed,
        //    focus reports dispatched: false), then attach to the existing pane.
        let failed_task = writer
            .create_task(&CreateTaskInput {
                title: "Recover after failed dispatch".to_string(),
                acceptance_criteria: "- Attach produces clean dispatch shape\n".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        herdr.state.lock().unwrap().readiness_never_ready = true;
        let _ = execute_dispatch_with_policy(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &worktrees,
            &DispatchRequest {
                task_id: failed_task.id.clone(),
                agent_kind: Some("claude".to_string()),
                model: Some("model-x".to_string()),
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
                notes_limit: 20,
            },
            fast_policy,
        )
        .await
        .expect_err("simulated failed dispatch must fail");
        herdr.state.lock().unwrap().readiness_never_ready = false;

        let before_attach_focus = execute_focus(&store, &herdr, &failed_task.id, true)
            .await
            .unwrap();
        assert!(!before_attach_focus.dispatched);

        let failed_wt = wt_root.join(&failed_task.id);
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w2:p1".to_string(),
            InspectedPane {
                pane_id: "w2:p1".to_string(),
                workspace_id: "w2".to_string(),
                tab_id: Some("w2:t1".to_string()),
                workspace_label: Some(failed_task.id.clone()),
                workspace_worktree_path: Some(failed_wt.to_string_lossy().to_string()),
                workspace_repo_root: None,
                cwd: Some(failed_wt.to_string_lossy().to_string()),
                foreground_cwd: Some(failed_wt.to_string_lossy().to_string()),
                agent_name: Some(failed_task.id.clone()),
                agent_kind: Some("claude".to_string()),
                agent_status: Some("idle".to_string()),
                foreground_argv: vec![
                    "claude".to_string(),
                    "--model".to_string(),
                    "model-x".to_string(),
                ],
                shell_pid: Some(1001),
                foreground_pid: Some(1002),
                env_probe: PaneFenceProbe::Observed {
                    value: Some(failed_task.id.clone()),
                    pid: Some(1002),
                    process: "claude".to_string(),
                },
                restore_error: None,
            },
        );

        let attached_out = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: failed_task.id.clone(),
                pane_id: "w2:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: true,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .expect("attach after simulated failed dispatch must succeed");
        assert!(attached_out.attached);
        assert!(attached_out.focused);
        assert_eq!(attached_out.claim_fencing, 2);
        assert_eq!(attached_out.pane_id, "w2:p1");
        assert_eq!(attached_out.workspace_id, "w2");
        assert_eq!(attached_out.model.as_deref(), Some("model-x"));
        assert_eq!(attached_out.branch, format!("tj/{}", failed_task.id));
        let fence = attached_out.fence.as_ref().expect("fence state");
        assert_eq!(fence.status, AttachFenceStatus::Armed);
        assert!(fence.armed);

        // focus --json now reports dispatched: true with identical dispatch shape to clean dispatch.
        let after_attach_focus = execute_focus(&store, &herdr, &failed_task.id, true)
            .await
            .unwrap();
        assert!(after_attach_focus.dispatched);
        let clean_disp_val = serde_json::to_value(clean_focus.dispatch.as_ref().unwrap()).unwrap();
        let attach_disp_val =
            serde_json::to_value(after_attach_focus.dispatch.as_ref().unwrap()).unwrap();
        let clean_disp_keys: BTreeSet<&str> = clean_disp_val
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        let attach_disp_keys: BTreeSet<&str> = attach_disp_val
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        assert_eq!(attach_disp_keys, clean_disp_keys);

        let clean_ev = store
            .list_events(0, Some("task"), Some(&clean_task.id), 50)
            .await
            .unwrap()
            .into_iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCHED)
            .unwrap();
        let attach_evs = store
            .list_events(0, Some("task"), Some(&failed_task.id), 50)
            .await
            .unwrap();
        let attach_disp_ev = attach_evs
            .iter()
            .find(|e| e.kind == EVENT_TASK_DISPATCHED)
            .unwrap();
        let clean_ev_keys: BTreeSet<&str> = clean_ev
            .payload
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        let attach_ev_keys: BTreeSet<&str> = attach_disp_ev
            .payload
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        assert_eq!(attach_ev_keys, clean_ev_keys);
        assert!(attach_evs.iter().any(|e| {
            e.kind == EVENT_TASK_DISPATCH_ATTACHED
                && e.payload["pane_id"] == "w2:p1"
                && e.payload["fence_armed"] == true
        }));

        // 3. Bare manual claim + already-running pane WITHOUT QUARTERMASTER_TASK:
        //    preserves exact claim fencing, states unarmed explicitly in output AND task record.
        let manual_task = writer
            .create_task(&CreateTaskInput {
                title: "Manual claim without fence".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        writer
            .claim_task(&ClaimTaskInput {
                task_id: manual_task.id.clone(),
                actor: "agy".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        assert!(
            !execute_focus(&store, &herdr, &manual_task.id, true)
                .await
                .unwrap()
                .dispatched
        );

        let manual_wt = wt_root.join(&manual_task.id);
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w3:p1".to_string(),
            InspectedPane {
                pane_id: "w3:p1".to_string(),
                workspace_id: "w3".to_string(),
                tab_id: Some("w3:t1".to_string()),
                workspace_label: None,
                workspace_worktree_path: Some(manual_wt.to_string_lossy().to_string()),
                workspace_repo_root: None,
                cwd: Some(manual_wt.to_string_lossy().to_string()),
                foreground_cwd: Some(manual_wt.to_string_lossy().to_string()),
                agent_name: None,
                agent_kind: Some("agy".to_string()),
                agent_status: Some("working".to_string()),
                foreground_argv: vec!["agy".to_string()],
                shell_pid: Some(2001),
                foreground_pid: Some(2002),
                env_probe: PaneFenceProbe::Observed {
                    value: None,
                    pid: Some(2002),
                    process: "agy".to_string(),
                },
                restore_error: None,
            },
        );
        let manual_out = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: manual_task.id.clone(),
                pane_id: "w3:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .expect("attach to manually claimed task must succeed");
        assert_eq!(manual_out.claim_fencing, 1);
        assert_eq!(manual_out.agent_kind, "agy");
        let manual_fence = manual_out.fence.as_ref().unwrap();
        assert_eq!(manual_fence.status, AttachFenceStatus::Unarmed);
        assert!(!manual_fence.armed);

        let rendered_manual = render_dispatch_output(&manual_out);
        assert!(rendered_manual.contains("Attached"));
        assert!(rendered_manual.contains("WARNING:"));
        assert!(rendered_manual.contains("QUARTERMASTER_TASK could not be armed"));

        let manual_detail = store.task_detail(&manual_task.id, 10).await.unwrap();
        assert!(manual_detail.notes.iter().any(|n| {
            n.body.contains("pane=w3:p1")
                && n.body.contains("fence=unarmed")
                && n.body.contains("QUARTERMASTER_TASK could not be armed")
        }));
        assert!(
            execute_focus(&store, &herdr, &manual_task.id, true)
                .await
                .unwrap()
                .dispatched
        );

        // 4. Refusals: missing pane, mismatched worktree (different task / outside root /
        //    already bound), wrong env task, wrong agent name, conflicting --agent.
        let target = writer
            .create_task(&CreateTaskInput {
                title: "Refusal checks".to_string(),
                repo: Some("demo".to_string()),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        // Missing pane
        let err_missing = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w999:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_missing.to_string().contains("does not exist"),
            "unexpected missing pane error: {err_missing}"
        );

        // Mismatched worktree naming a different task ID
        let foreign_wt = wt_root.join("t-other1-different-task");
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w10:p1".to_string(),
            InspectedPane {
                pane_id: "w10:p1".to_string(),
                workspace_id: "w10".to_string(),
                tab_id: Some("w10:t1".to_string()),
                cwd: Some(foreign_wt.to_string_lossy().to_string()),
                agent_kind: Some("claude".to_string()),
                env_probe: PaneFenceProbe::Unavailable {
                    reason: "test".to_string(),
                },
                ..Default::default()
            },
        );
        let err_foreign_wt = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w10:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_foreign_wt.to_string().contains("t-other1"),
            "expected foreign task ID refusal, got: {err_foreign_wt}"
        );

        // Pane cwd outside task repo and worktree root
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w11:p1".to_string(),
            InspectedPane {
                pane_id: "w11:p1".to_string(),
                workspace_id: "w11".to_string(),
                cwd: Some("/var/tmp/unrelated-project".to_string()),
                agent_kind: Some("claude".to_string()),
                env_probe: PaneFenceProbe::Unavailable {
                    reason: "test".to_string(),
                },
                ..Default::default()
            },
        );
        let err_outside = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w11:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_outside.to_string().contains("outside"),
            "expected outside repo/worktree root refusal, got: {err_outside}"
        );

        // Pane carrying a different task's QUARTERMASTER_TASK env var
        let target_wt = wt_root.join(&target.id);
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w12:p1".to_string(),
            InspectedPane {
                pane_id: "w12:p1".to_string(),
                workspace_id: "w12".to_string(),
                cwd: Some(target_wt.to_string_lossy().to_string()),
                agent_kind: Some("claude".to_string()),
                env_probe: PaneFenceProbe::Observed {
                    value: Some(clean_task.id.clone()),
                    pid: Some(3001),
                    process: "claude".to_string(),
                },
                ..Default::default()
            },
        );
        let err_env = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w12:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_env.to_string().contains("QUARTERMASTER_TASK"),
            "expected env fence task mismatch refusal, got: {err_env}"
        );

        // Pane named for a different agent/task
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w13:p1".to_string(),
            InspectedPane {
                pane_id: "w13:p1".to_string(),
                workspace_id: "w13".to_string(),
                cwd: Some(target_wt.to_string_lossy().to_string()),
                agent_name: Some("other-session".to_string()),
                agent_kind: Some("claude".to_string()),
                env_probe: PaneFenceProbe::Unavailable {
                    reason: "test".to_string(),
                },
                ..Default::default()
            },
        );
        let err_name = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w13:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_name.to_string().contains("other-session"),
            "expected agent name mismatch refusal, got: {err_name}"
        );

        // Conflicting --agent vs pane's live agent
        herdr.state.lock().unwrap().inspected_panes.insert(
            "w14:p1".to_string(),
            InspectedPane {
                pane_id: "w14:p1".to_string(),
                workspace_id: "w14".to_string(),
                cwd: Some(target_wt.to_string_lossy().to_string()),
                agent_kind: Some("agy".to_string()),
                env_probe: PaneFenceProbe::Unavailable {
                    reason: "test".to_string(),
                },
                ..Default::default()
            },
        );
        let err_kind = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w14:p1".to_string(),
                agent_kind: Some("codex".to_string()),
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_kind
                .to_string()
                .contains("does not match requested --agent"),
            "expected agent kind mismatch refusal, got: {err_kind}"
        );

        // Already bound pane (w3:p1 belongs to manual_task)
        let err_bound = execute_dispatch_attach(
            &writer,
            &cfg,
            &wt_root,
            &herdr,
            &AttachDispatchRequest {
                task_id: target.id.clone(),
                pane_id: "w3:p1".to_string(),
                agent_kind: None,
                model: None,
                mode: DispatchMode::Work,
                focus: false,
                actor: None,
                ttl_seconds: None,
            },
        )
        .await
        .unwrap_err();
        assert!(
            err_bound.to_string().contains(&manual_task.id),
            "expected already-bound pane refusal, got: {err_bound}"
        );

        // Confirm zero store mutations landed on `target` after all refusals.
        let target_detail = store.task_detail(&target.id, 10).await.unwrap();
        assert_eq!(target_detail.status, "open");
        assert!(target_detail.claim.claimed_by.is_empty());
        assert_eq!(target_detail.claim.fencing, 0);
        assert!(target_detail.latest_dispatch.is_none());

        let _ = fs::remove_dir_all(&tmp);
        let _ = admin
            .execute("SELECT pg_advisory_unlock($1)", &[&DISPATCH_UNIT_LOCK_KEY])
            .await;
    }
}
