use std::fmt;
use std::path::Path;

use qm_herdr::{
    prepare_task_worktree, HerdrBackend, HerdrError, OpenPaneRequest, StartAgentRequest,
    WorktreePrep, DEFAULT_AGENT_START_TIMEOUT_MS,
};
use qm_store::{
    agent_name_for_task, resolve_repo_path, short_title, validate_agent_kind, validate_claim_ttl,
    ClaimTaskInput, ConfigError, DispatchMode, DispatchRecord, DomainError, QmConfig,
    RecordDispatchInput, Store, StoreError, UnclaimTaskInput, WriteStore, QM_WORKER_TASK_ENV,
};
use serde::Serialize;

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

/// Orchestrates `dispatch <id>`:
///
/// 1. Validates agent kind, TTL, and store eligibility (refuses closed, held,
///    blocked on unfinished deps, or already claimed by someone else).
/// 2. Checks Herdr for an already-running worker for `<id>` and reports where
///    it is running instead of spawning a duplicate.
/// 3. Resolves the task repo from config and validates it exists on disk.
/// 4. Atomically claims the task using Phase 2 fenced claim semantics.
/// 5. Prepares (or reuses) a git worktree under `<worktree_root>/<repo>/`.
/// 6. Renders the `prime` (or `prime --verify`) brief with `QUARTERMASTER_TASK=<id>`.
/// 7. Opens/reuses a Herdr workspace + pane with `QUARTERMASTER_TASK=<id>` in
///    its environment, starts the agent, and delivers the brief via `agent.prompt`.
/// 8. Records `task.dispatched` + a `DISPATCH:` note in the store.
///
/// If a newly acquired claim fails before the worker starts, the claim is rolled
/// back with its exact fencing token.
pub async fn execute_dispatch(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    req: &DispatchRequest,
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
        },
    )
    .await;

    match launch_result {
        Ok(output) => Ok(output),
        Err(err) => {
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
}

async fn launch_claimed_task(
    writer: &WriteStore,
    cfg: &QmConfig,
    repo_path: &Path,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn WorktreePreparer,
    ctx: LaunchContext<'_>,
) -> Result<DispatchOutput, CliError> {
    let wt = worktrees.prepare(
        repo_path,
        worktree_root,
        cfg.branch_prefix(),
        cfg.base_branch(),
        ctx.task_id,
        ctx.task_title,
    )?;
    let worktree_path = wt.path.to_string_lossy().to_string();

    // Render the prime output AS the worker (with QUARTERMASTER_TASK=<id>) so
    // the delivered brief plainly surfaces the Phase 3 worker attestation fence.
    let prime_data = writer
        .task_prime_data(ctx.task_id, ctx.notes_limit, Some(ctx.task_id))
        .await?;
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
        .await?;

    let args = cfg.agent_args(ctx.agent_kind, ctx.model);
    let _started = herdr
        .start_agent(&StartAgentRequest {
            agent_name: ctx.agent_name.to_string(),
            kind: ctx.agent_kind.to_string(),
            pane_id: opened.pane_id.clone(),
            args,
            timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
        })
        .await
        .map_err(|err| {
            if err.is_rpc_code("agent_not_ready") {
                HerdrError::Rpc {
                    method: "agent.start".to_string(),
                    code: "agent_not_ready".to_string(),
                    message: format!(
                        "pane {} (workspace {}) is waiting at a startup/folder-trust prompt; confirm it in Herdr and re-run dispatch or `quartermaster-rs prime {}`",
                        opened.pane_id, opened.workspace_id, ctx.task_id
                    ),
                }
            } else {
                err
            }
        })?;

    herdr.prompt_agent(ctx.agent_name, &brief_text).await?;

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
            now: None,
        })
        .await?;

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
        event_id: recorded.map(|d| d.event_id),
        focused,
    }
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
    use std::collections::BTreeMap;
    use std::fs;
    use std::path::{Path, PathBuf};
    use std::sync::Mutex;
    use std::time::{SystemTime, UNIX_EPOCH};

    use qm_herdr::{AgentInfo, BoxFuture, OpenedPane, RunningAgent, StartedAgent};
    use qm_store::{
        clean_posix_path, AgentSection, ClaimTaskInput, ConnectConfig, CreateTaskInput,
        OperatorCloseInput, SetHoldInput, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
    };
    use tokio_postgres::{Config as PgConfig, NoTls};

    use super::*;

    const DISPATCH_UNIT_DB: &str = "quartermaster_v1_dispatch_unit_test";
    const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
    const DISPATCH_UNIT_LOCK_KEY: i64 = 0x514d_5631_4453_5054;

    #[derive(Default)]
    struct FakeHerdrState {
        running: BTreeMap<String, RunningAgent>,
        open_requests: Vec<OpenPaneRequest>,
        start_requests: Vec<StartAgentRequest>,
        prompts: Vec<(String, String)>,
        focus_calls: Vec<(String, String, String)>,
        fail_next_start: Option<String>,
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
            let opened = {
                let mut st = self.state.lock().unwrap();
                st.open_requests.push(req.clone());
                st.next_ws += 1;
                let n = st.next_ws;
                OpenedPane {
                    workspace_id: format!("w{n}"),
                    tab_id: Some(format!("w{n}:t1")),
                    pane_id: format!("w{n}:p1"),
                    reused_workspace: false,
                }
            };
            Box::pin(async move { Ok(opened) })
        }

        fn start_agent<'a>(
            &'a self,
            req: &'a StartAgentRequest,
        ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
            let res = {
                let mut st = self.state.lock().unwrap();
                st.start_requests.push(req.clone());
                if let Some(msg) = st.fail_next_start.take() {
                    Err(HerdrError::Rpc {
                        method: "agent.start".to_string(),
                        code: "agent_not_ready".to_string(),
                        message: msg,
                    })
                } else {
                    let ws_id = req.pane_id.split(':').next().unwrap_or("w1").to_string();
                    let cwd = st.open_requests.last().map(|r| r.worktree_path.clone());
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
            self.state
                .lock()
                .unwrap()
                .prompts
                .push((target.to_string(), text.to_string()));
            Box::pin(async { Ok(()) })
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

        // 1. Launch failure rolls back the newly acquired claim cleanly.
        herdr.state.lock().unwrap().fail_next_start = Some("folder trust prompt".to_string());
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
        assert!(err.to_string().contains("startup/folder-trust prompt"));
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
}
