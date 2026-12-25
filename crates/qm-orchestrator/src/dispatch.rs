//! Unified Herdr dispatch pipeline (`DispatchService`).
//!
//! Consolidates the three previously duplicated launch flows:
//! - Interactive `quartermaster dispatch <id>` (work / verify)
//! - Independent `quartermaster review start <id>` (verify)
//! - Timer-driven `qm-schedule-runner run <name>` (scheduled work / role dir)
//!
//! Every pipeline executes the same saga:
//! 1. Prepare working directory (`GitWorktree`, `IsolatedRoleDir`, or `ExistingDir`).
//! 2. Seed `agy` folder trust for the exact working directory before opening a pane.
//! 3. Load `PrimeData` with the Phase 3 worker attestation fence armed (`Some(task_id)`)
//!    and render the caller's brief.
//! 4. Open/reuse the Herdr pane with `QUARTERMASTER_TASK=<task_id>`,
//!    `QUARTERMASTER_ACTOR=<actor>`, and spec-specific environment variables.
//! 5. Start the agent, wait for interactive readiness, and deliver the brief via
//!    `start_and_deliver_prompt`.
//! 6. On failure AFTER opening a pane:
//!    - Persist `record_dispatch_failure` (`task.dispatch_failed` event,
//!      `qm.task_dispatches` failed row, `DISPATCH FAILED:` note, `needs_me` status)
//!      BEFORE releasing any newly acquired claim.
//!    - Refresh Herdr pane metadata best-effort so the sidebar shows `needs_me`.
//!    - Unclaim with exact `claim_fencing` when `unclaim_on_failure` is true.
//! 7. On success:
//!    - Persist `record_dispatch` (`task.dispatched` event + projection + note).
//!    - For work-mode launches (`Work { mode: Work }` and `ScheduledWork`), mark
//!      brief messages hook-delivered and clear `<state_dir>/inbox-dirty/<task_id>`.
//!    - Report Herdr pane metadata best-effort (including `review_round` for reviews).

use std::collections::BTreeMap;
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::SystemTime;

use qm_herdr::{
    ensure_agy_trusted_workspace_for_agent, inspect_git_worktree_state_async,
    prepare_task_worktree, prepare_task_worktree_async, start_and_deliver_prompt_with_clock,
    transient_readiness_error_kind, AsyncClock, BoxFuture, HerdrBackend, HerdrError,
    LaunchDeliveryError, LaunchFailureStage, OpenPaneRequest, ReadinessPolicy, StartAgentRequest,
    TokioClock, WorktreePrep, DEFAULT_AGENT_START_TIMEOUT_MS, TRANSIENT_RPC_CODE_AGENT_NOT_READY,
    TRANSIENT_RPC_CODE_AGENT_PANE_BUSY,
};
use qm_store::{
    build_pane_metadata, default_state_dir, hash_session_token, parse_rfc3339_utc, ConfigError,
    DispatchMode, DispatchRecord, DispatchRetrySummary, DomainError, PaneMetadata,
    PaneMetadataInput, PrimeData, QmConfig, RecordDispatchFailureInput, RecordDispatchInput,
    SessionRole, StoreError, TaskDetail, TaskHold, UnclaimTaskInput, WriteStore,
    QM_SESSION_TOKEN_ENV, QM_WORKER_TASK_ENV,
};

use crate::inbox_dirty::clear_inbox_dirty;

/// Unified error returned by [`DispatchService`].
#[derive(Debug)]
pub enum OrchestratorError {
    Store(StoreError),
    Herdr(HerdrError),
}

impl fmt::Display for OrchestratorError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Store(err) => write!(f, "{err}"),
            Self::Herdr(err) => write!(f, "{err}"),
        }
    }
}

impl std::error::Error for OrchestratorError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Store(err) => Some(err),
            Self::Herdr(err) => Some(err),
        }
    }
}

impl From<StoreError> for OrchestratorError {
    fn from(err: StoreError) -> Self {
        Self::Store(err)
    }
}

impl From<DomainError> for OrchestratorError {
    fn from(err: DomainError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<ConfigError> for OrchestratorError {
    fn from(err: ConfigError) -> Self {
        Self::Store(StoreError::from(err))
    }
}

impl From<HerdrError> for OrchestratorError {
    fn from(err: HerdrError) -> Self {
        Self::Herdr(err)
    }
}

/// Unified seam for preparing or reusing a local git worktree during dispatch.
/// Shared by `qm-cli` (`dispatch`) and `qm-schedule-runner`.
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

/// How [`DispatchService`] prepares the working directory for one launch.
#[derive(Debug, Clone)]
pub enum WorkdirSpec {
    /// Prepare or reuse a task git worktree under `worktree_root`.
    GitWorktree {
        repo_path: PathBuf,
        worktree_root: PathBuf,
    },
    /// Create/reuse an isolated worktree-free role directory (0700 on Unix).
    IsolatedRoleDir { dir: PathBuf },
    /// Use an already-resolved directory and branch (e.g. reviewer workdir).
    ExistingDir { dir: PathBuf, branch: String },
}

/// Prepared working directory resolved by step 1 of [`DispatchService::launch`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PreparedWorkdir {
    pub path: PathBuf,
    pub path_str: String,
    pub branch: String,
    pub reused: bool,
}

/// Pipeline-specific dispatch mode & metadata.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DispatchSpec {
    /// Interactive `quartermaster dispatch <id>` (work or verify).
    Work { mode: DispatchMode },
    /// Timer-driven scheduled worker launch (`qm-schedule-runner`).
    ScheduledWork {
        schedule_name: String,
        role: Option<String>,
    },
    /// Independent review round launch (`quartermaster review start <id>`).
    Review {
        round: i32,
        head_sha: String,
        reviewer_role: String,
    },
}

impl DispatchSpec {
    pub fn dispatch_mode(&self) -> DispatchMode {
        match self {
            Self::Work { mode } => *mode,
            Self::ScheduledWork { .. } => DispatchMode::Work,
            Self::Review { .. } => DispatchMode::Verify,
        }
    }

    pub fn review_round(&self) -> Option<i32> {
        match self {
            Self::Review { round, .. } => Some(*round),
            Self::Work { .. } | Self::ScheduledWork { .. } => None,
        }
    }

    pub fn session_role(&self) -> SessionRole {
        match self {
            Self::Review { .. } => SessionRole::Reviewer,
            Self::Work {
                mode: DispatchMode::Verify,
            } => SessionRole::Reviewer,
            Self::Work {
                mode: DispatchMode::Work,
            }
            | Self::ScheduledWork { .. } => SessionRole::Worker,
        }
    }

    /// Work-mode launches (interactive `Work` and `ScheduledWork`) deliver
    /// pending inbox messages inside the opening brief, so they mark those
    /// messages hook-delivered and clear `<state_dir>/inbox-dirty/<task_id>`.
    pub fn clears_work_inbox_after_brief(&self) -> bool {
        matches!(
            self,
            Self::Work {
                mode: DispatchMode::Work
            } | Self::ScheduledWork { .. }
        )
    }
}

/// Complete launch specification for [`DispatchService::launch`].
#[derive(Debug, Clone)]
pub struct DispatchLaunchRequest {
    pub spec: DispatchSpec,
    pub task_id: String,
    pub task_title: String,
    pub actor: String,
    pub agent_name: String,
    pub agent_kind: String,
    pub model: Option<String>,
    pub claim_fencing: i64,
    pub focus: bool,
    pub notes_limit: i64,
    pub tab_label: String,
    pub workdir: WorkdirSpec,
    pub extra_env: BTreeMap<String, String>,
    pub readiness: ReadinessPolicy,
    /// Optional explicit state directory for clearing `inbox-dirty/<task_id>`.
    /// Falls back to `qm_store::default_state_dir()` when `None`.
    pub state_dir: Option<PathBuf>,
    /// Optional explicit path to the `agy` settings file (for isolated tests).
    pub agy_settings_path: Option<PathBuf>,
    /// Unclaim `task_id` (with `expected_fencing = Some(claim_fencing)`) if the
    /// launch fails. True when the caller newly acquired the claim; false when
    /// reusing an existing claim or launching an independent reviewer.
    pub unclaim_on_failure: bool,
}

/// Successful launch outcome returned by [`DispatchService::launch`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DispatchLaunchOutcome {
    pub record: DispatchRecord,
    pub worktree_reused: bool,
    pub workspace_reused: bool,
}

/// Structured failure returned by [`DispatchService::launch`], preserving retry
/// telemetry so callers (such as `qm-schedule-runner`) can record it in
/// `qm.schedule_runs`.
#[derive(Debug)]
pub struct DispatchLaunchError {
    pub error: Box<OrchestratorError>,
    pub retries: DispatchRetrySummary,
    pub failure_recorded: bool,
}

/// Unified dispatch orchestrator shared by `qm-cli` (`dispatch`, `review start`)
/// and `qm-schedule-runner`.
pub struct DispatchService<'a> {
    writer: &'a WriteStore,
    cfg: &'a QmConfig,
    herdr: &'a dyn HerdrBackend,
    worktrees: &'a dyn WorktreePreparer,
    clock: Arc<dyn AsyncClock>,
}

impl<'a> DispatchService<'a> {
    pub fn new(
        writer: &'a WriteStore,
        cfg: &'a QmConfig,
        herdr: &'a dyn HerdrBackend,
        worktrees: &'a dyn WorktreePreparer,
    ) -> Self {
        Self {
            writer,
            cfg,
            herdr,
            worktrees,
            clock: Arc::new(TokioClock::default()),
        }
    }

    /// Injects an [`AsyncClock`] for deterministic retry timing in tests and DST.
    pub fn with_clock(mut self, clock: Arc<dyn AsyncClock>) -> Self {
        self.clock = clock;
        self
    }

    /// Executes the full unified dispatch saga for `req`.
    pub async fn launch<F>(
        &self,
        req: &DispatchLaunchRequest,
        render_brief: F,
    ) -> Result<DispatchLaunchOutcome, DispatchLaunchError>
    where
        F: FnOnce(&PrimeData, &PreparedWorkdir) -> Result<String, OrchestratorError>,
    {
        match self.launch_inner(req, render_brief).await {
            Ok(outcome) => Ok(outcome),
            Err(err) => match *err {
                InnerLaunchError::BeforePane(error) => {
                    self.unclaim_if_needed(req).await;
                    Err(DispatchLaunchError {
                        error: Box::new(error),
                        retries: DispatchRetrySummary::default(),
                        failure_recorded: false,
                    })
                }
                InnerLaunchError::PrimeNotDelivered {
                    error,
                    failure,
                    retries,
                } => {
                    // Persist the loud failure record (event + projection + note +
                    // needs_me) BEFORE releasing any newly acquired claim. If
                    // recording itself fails, surface that error without silently
                    // releasing the claim.
                    if let Err(record_err) = self.writer.record_dispatch_failure(&failure).await {
                        return Err(DispatchLaunchError {
                            error: Box::new(record_err.into()),
                            retries,
                            failure_recorded: false,
                        });
                    }
                    if let Ok(detail) = self.writer.task_detail(&req.task_id, 0).await {
                        let meta = pane_metadata_from_task_detail(
                            &detail,
                            Some(failure.mode),
                            req.spec.review_round(),
                            Some(&failure.agent_name),
                        );
                        report_pane_metadata_best_effort(self.herdr, &failure.pane_id, &meta).await;
                    }
                    self.unclaim_if_needed(req).await;
                    Err(DispatchLaunchError {
                        error: Box::new(error),
                        retries,
                        failure_recorded: true,
                    })
                }
                InnerLaunchError::RecordDispatchFailed { error, retries } => {
                    self.unclaim_if_needed(req).await;
                    Err(DispatchLaunchError {
                        error: Box::new(error),
                        retries,
                        failure_recorded: false,
                    })
                }
            },
        }
    }

    async fn unclaim_if_needed(&self, req: &DispatchLaunchRequest) {
        if req.unclaim_on_failure {
            let _ = self
                .writer
                .unclaim_task(&UnclaimTaskInput {
                    task_id: req.task_id.clone(),
                    actor: req.actor.clone(),
                    expected_fencing: Some(req.claim_fencing),
                })
                .await;
        }
    }

    async fn launch_inner<F>(
        &self,
        req: &DispatchLaunchRequest,
        render_brief: F,
    ) -> Result<DispatchLaunchOutcome, Box<InnerLaunchError>>
    where
        F: FnOnce(&PrimeData, &PreparedWorkdir) -> Result<String, OrchestratorError>,
    {
        let prepared = self
            .prepare_workdir(req)
            .await
            .map_err(|e| Box::new(InnerLaunchError::BeforePane(e)))?;

        // Seed `agy` folder trust for the exact working directory before opening
        // a pane or starting the agent. Non-`agy` kinds are a no-op.
        ensure_agy_trusted_workspace_for_agent(
            &req.agent_kind,
            &prepared.path,
            req.agy_settings_path.as_deref(),
        )
        .map_err(|e| Box::new(InnerLaunchError::BeforePane(e.into())))?;

        // Render the prime snapshot AS the worker/reviewer (with
        // QUARTERMASTER_TASK=<id> armed) so the brief surfaces the Phase 3
        // worker attestation fence unconditionally, enriched with the live
        // git worktree snapshot (T2.3).
        let mut prime_data = self
            .writer
            .task_prime_data(&req.task_id, req.notes_limit, Some(&req.task_id))
            .await
            .map_err(|e| Box::new(InnerLaunchError::BeforePane(e.into())))?;
        if prime_data.git_state.is_none() {
            prime_data.git_state = inspect_git_worktree_state_async(
                prepared.path.clone(),
                self.cfg.base_branch().to_string(),
            )
            .await;
        }
        let brief_text = render_brief(&prime_data, &prepared)
            .map_err(|e| Box::new(InnerLaunchError::BeforePane(e)))?;

        // Mint an opaque per-dispatch session capability token (T2.4). The
        // plaintext token is passed ONLY into the Herdr pane env and never
        // persisted; Postgres stores ONLY its SHA-256 hex digest.
        let raw_session_token = self
            .writer
            .id_source()
            .next_session_token()
            .map_err(|e| Box::new(InnerLaunchError::BeforePane(e.into())))?;
        let session_token_hash = hash_session_token(&raw_session_token);
        let session_role = req.spec.session_role();

        let mut pane_env = self.cfg.agent_env(&req.agent_kind);
        pane_env.insert("QUARTERMASTER_ACTOR".to_string(), req.actor.clone());
        match &req.spec {
            DispatchSpec::ScheduledWork {
                role: Some(role), ..
            } => {
                pane_env.insert("QUARTERMASTER_ROLE".to_string(), role.clone());
            }
            DispatchSpec::Review { round, .. } => {
                pane_env.insert("QUARTERMASTER_REVIEW_ROUND".to_string(), round.to_string());
            }
            DispatchSpec::Work { .. } | DispatchSpec::ScheduledWork { role: None, .. } => {}
        }
        for (k, v) in &req.extra_env {
            pane_env.insert(k.clone(), v.clone());
        }
        // Unconditionally arm the Phase 3 worker attestation fence and T2.4
        // session token last so callers cannot accidentally strip or spoof them.
        pane_env.insert(QM_WORKER_TASK_ENV.to_string(), req.task_id.clone());
        pane_env.insert(QM_SESSION_TOKEN_ENV.to_string(), raw_session_token);

        let opened = self
            .herdr
            .open_or_reuse_pane(&OpenPaneRequest {
                worktree_path: prepared.path_str.clone(),
                agent_name: req.agent_name.clone(),
                tab_label: req.tab_label.clone(),
                env: pane_env,
                focus: req.focus,
            })
            .await
            .map_err(|e| Box::new(InnerLaunchError::BeforePane(e.into())))?;

        let args = self.cfg.agent_args(&req.agent_kind, req.model.as_deref());
        let start_req = StartAgentRequest {
            agent_name: req.agent_name.clone(),
            kind: req.agent_kind.clone(),
            pane_id: opened.pane_id.clone(),
            args,
            timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
        };

        let mode = req.spec.dispatch_mode();
        let launch_outcome = match start_and_deliver_prompt_with_clock(
            self.herdr,
            &start_req,
            &brief_text,
            req.readiness,
            Arc::clone(&self.clock),
        )
        .await
        {
            Ok(outcome) => outcome,
            Err(launch_err) => {
                let underlying = launch_err.error.to_string();
                let retries = launch_err.retries.clone();
                let formatted_err = format_launch_delivery_error(
                    &req.task_id,
                    &opened.pane_id,
                    &opened.workspace_id,
                    &launch_err,
                    &underlying,
                );
                return Err(Box::new(InnerLaunchError::PrimeNotDelivered {
                    error: formatted_err,
                    failure: Box::new(RecordDispatchFailureInput {
                        task_id: req.task_id.clone(),
                        actor: req.actor.clone(),
                        agent_name: req.agent_name.clone(),
                        agent_kind: req.agent_kind.clone(),
                        model: req.model.clone(),
                        mode,
                        workspace_id: opened.workspace_id.clone(),
                        pane_id: opened.pane_id.clone(),
                        tab_id: opened.tab_id.clone(),
                        worktree_path: prepared.path_str.clone(),
                        branch: prepared.branch.clone(),
                        claim_fencing: req.claim_fencing,
                        stage: launch_err.stage.as_str().to_string(),
                        attempts: launch_err.attempts,
                        retries: launch_err.retries,
                        error: underlying,
                        now: None,
                    }),
                    retries,
                }));
            }
        };

        let retries = launch_outcome.retries.clone();
        let record = self
            .writer
            .record_dispatch(&RecordDispatchInput {
                task_id: req.task_id.clone(),
                actor: req.actor.clone(),
                agent_name: req.agent_name.clone(),
                agent_kind: req.agent_kind.clone(),
                model: req.model.clone(),
                mode,
                workspace_id: opened.workspace_id.clone(),
                pane_id: opened.pane_id.clone(),
                tab_id: opened.tab_id.clone(),
                worktree_path: prepared.path_str.clone(),
                branch: prepared.branch.clone(),
                claim_fencing: req.claim_fencing,
                retries: launch_outcome.retries,
                session_token_hash: Some(session_token_hash),
                session_role: Some(session_role),
                session_review_round: req.spec.review_round(),
                now: None,
            })
            .await
            .map_err(|e| {
                Box::new(InnerLaunchError::RecordDispatchFailed {
                    error: e.into(),
                    retries,
                })
            })?;

        // Messages already included in the opening prime brief must not echo
        // back on the worker's very first tool call; clear any stale dirty flag
        // across ALL work-mode pipelines (both interactive and scheduled).
        if req.spec.clears_work_inbox_after_brief() {
            let _ = self
                .writer
                .mark_brief_messages_hook_delivered(&req.task_id, Some(&req.actor), None)
                .await;
            if let Some(ref sd) = req.state_dir {
                clear_inbox_dirty(sd, &req.task_id);
            } else if let Ok(sd) = default_state_dir() {
                clear_inbox_dirty(&sd, &req.task_id);
            }
        }

        let pane_meta = build_pane_metadata(&PaneMetadataInput {
            task_id: &prime_data.id,
            title: &prime_data.title,
            status: prime_data.status.as_str(),
            repo: prime_data.repo.as_deref(),
            mode: Some(record.mode),
            is_held: prime_data.hold_active,
            review_round: req.spec.review_round(),
            display_agent: Some(&record.agent_name),
        });
        report_pane_metadata_best_effort(self.herdr, &record.pane_id, &pane_meta).await;

        Ok(DispatchLaunchOutcome {
            record,
            worktree_reused: prepared.reused,
            workspace_reused: opened.reused_workspace,
        })
    }

    async fn prepare_workdir(
        &self,
        req: &DispatchLaunchRequest,
    ) -> Result<PreparedWorkdir, OrchestratorError> {
        match &req.workdir {
            WorkdirSpec::GitWorktree {
                repo_path,
                worktree_root,
            } => {
                let wt = self
                    .worktrees
                    .prepare_async(
                        repo_path,
                        worktree_root,
                        self.cfg.branch_prefix(),
                        self.cfg.base_branch(),
                        &req.task_id,
                        &req.task_title,
                    )
                    .await?;
                let path_str = wt.path.to_string_lossy().to_string();
                Ok(PreparedWorkdir {
                    path: wt.path,
                    path_str,
                    branch: wt.branch,
                    reused: wt.reused,
                })
            }
            WorkdirSpec::IsolatedRoleDir { dir } => {
                fs::create_dir_all(dir).map_err(|source| StoreError::Io {
                    path: dir.clone(),
                    source,
                })?;
                #[cfg(unix)]
                {
                    use std::os::unix::fs::PermissionsExt;
                    let _ = fs::set_permissions(dir, fs::Permissions::from_mode(0o700));
                }
                Ok(PreparedWorkdir {
                    path: dir.clone(),
                    path_str: dir.to_string_lossy().to_string(),
                    branch: String::new(),
                    reused: false,
                })
            }
            WorkdirSpec::ExistingDir { dir, branch } => Ok(PreparedWorkdir {
                path: dir.clone(),
                path_str: dir.to_string_lossy().to_string(),
                branch: branch.clone(),
                reused: true,
            }),
        }
    }
}

enum InnerLaunchError {
    BeforePane(OrchestratorError),
    PrimeNotDelivered {
        error: OrchestratorError,
        failure: Box<RecordDispatchFailureInput>,
        retries: DispatchRetrySummary,
    },
    RecordDispatchFailed {
        error: OrchestratorError,
        retries: DispatchRetrySummary,
    },
}

fn format_launch_delivery_error(
    task_id: &str,
    pane_id: &str,
    workspace_id: &str,
    launch_err: &LaunchDeliveryError,
    underlying: &str,
) -> OrchestratorError {
    let rpc_method = match launch_err.stage {
        LaunchFailureStage::AgentStart => "agent.start".to_string(),
        LaunchFailureStage::Readiness => "agent.get".to_string(),
        LaunchFailureStage::PromptDelivery => "agent.prompt".to_string(),
    };
    match transient_readiness_error_kind(&launch_err.error) {
        Some(TRANSIENT_RPC_CODE_AGENT_PANE_BUSY) => HerdrError::Rpc {
            method: rpc_method,
            code: TRANSIENT_RPC_CODE_AGENT_PANE_BUSY.to_string(),
            message: format!(
                "prime was never delivered after {} attempt(s) ({}): pane {} (workspace {}) remained busy (not an available shell): {}; task {} marked needs_me — inspect the pane in Herdr and re-run dispatch or `quartermaster-rs prime {}`",
                launch_err.attempts,
                launch_err.stage.as_str(),
                pane_id,
                workspace_id,
                underlying,
                task_id,
                task_id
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
                pane_id,
                workspace_id,
                underlying,
                task_id,
                task_id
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
                pane_id,
                workspace_id,
                underlying,
                task_id,
                task_id
            ),
        }
        .into(),
        _ => HerdrError::Protocol(format!(
            "prime was never delivered after {} attempt(s) ({}) for pane {} (workspace {}): {}",
            launch_err.attempts,
            launch_err.stage.as_str(),
            pane_id,
            workspace_id,
            underlying
        ))
        .into(),
    }
}

fn is_task_hold_active(hold: Option<&TaskHold>, now: SystemTime) -> bool {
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

fn pane_metadata_from_task_detail(
    detail: &TaskDetail,
    mode: Option<DispatchMode>,
    review_round: Option<i32>,
    display_agent: Option<&str>,
) -> PaneMetadata {
    build_pane_metadata(&PaneMetadataInput {
        task_id: &detail.id,
        title: &detail.title,
        status: detail.status.as_str(),
        repo: detail.repo.as_deref(),
        mode,
        is_held: is_task_hold_active(detail.hold.as_ref(), SystemTime::now()),
        review_round,
        display_agent,
    })
}

async fn report_pane_metadata_best_effort(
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
