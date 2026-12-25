use std::collections::BTreeMap;
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_core::{clean_posix_path, Clock, DispatchRetrySummary, PaneMetadata, QM_WORKER_TASK_ENV};

use crate::client::{HerdrSocketClient, DEFAULT_AGENT_START_TIMEOUT_MS};
use crate::error::HerdrError;
use crate::protocol::{
    AgentInfo, AgentReadiness, AgentViewStatus, PaneInfo, PaneProcessInfo, StartedAgent,
    WorkspaceInfo,
};

pub type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

pub const DEFAULT_READY_INITIAL_BACKOFF: Duration = Duration::from_millis(250);
pub const DEFAULT_READY_MAX_BACKOFF: Duration = Duration::from_secs(2);
pub const DEFAULT_READY_TIMEOUT: Duration = Duration::from_secs(30);
pub const QM_DISPATCH_READY_TIMEOUT_MS_ENV: &str = "QM_DISPATCH_READY_TIMEOUT_MS";
pub const QM_DISPATCH_READY_BACKOFF_MS_ENV: &str = "QM_DISPATCH_READY_BACKOFF_MS";

/// Bounded backoff and overall timeout policy for waiting on Herdr pane
/// readiness and retrying transient `agent_not_ready` / `agent_pane_busy`
/// launch and prompt errors.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ReadinessPolicy {
    pub initial_backoff: Duration,
    pub max_backoff: Duration,
    pub timeout: Duration,
}

impl Default for ReadinessPolicy {
    fn default() -> Self {
        Self {
            initial_backoff: DEFAULT_READY_INITIAL_BACKOFF,
            max_backoff: DEFAULT_READY_MAX_BACKOFF,
            timeout: DEFAULT_READY_TIMEOUT,
        }
    }
}

impl ReadinessPolicy {
    /// Builds a [`ReadinessPolicy`] with optional overrides from
    /// `QM_DISPATCH_READY_TIMEOUT_MS` and `QM_DISPATCH_READY_BACKOFF_MS`.
    pub fn from_env() -> Self {
        let mut policy = Self::default();
        if let Some(ms) = parse_env_ms(QM_DISPATCH_READY_TIMEOUT_MS_ENV) {
            policy.timeout = Duration::from_millis(ms.clamp(10, 300_000));
        }
        if let Some(ms) = parse_env_ms(QM_DISPATCH_READY_BACKOFF_MS_ENV) {
            let clamped = Duration::from_millis(ms.clamp(1, 30_000));
            policy.initial_backoff = clamped;
            if policy.max_backoff < clamped {
                policy.max_backoff = clamped;
            }
        }
        if !policy.timeout.is_zero() {
            if policy.initial_backoff > policy.timeout {
                policy.initial_backoff = policy.timeout;
            }
            if policy.max_backoff > policy.timeout {
                policy.max_backoff = policy.timeout;
            }
        }
        policy
    }
}

fn parse_env_ms(key: &str) -> Option<u64> {
    std::env::var(key)
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty())
        .and_then(|v| v.parse::<u64>().ok())
        .filter(|&v| v > 0)
}

/// Stage at which agent launch, readiness wait, or prime prompt delivery failed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LaunchFailureStage {
    AgentStart,
    Readiness,
    PromptDelivery,
}

impl LaunchFailureStage {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::AgentStart => "agent_start",
            Self::Readiness => "readiness",
            Self::PromptDelivery => "prompt_delivery",
        }
    }
}

/// Structured success outcome returned by [`start_and_deliver_prompt`],
/// carrying transient retry telemetry so callers can persist retry count and
/// error kinds in the dispatch record and event stream.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct LaunchDeliveryOutcome {
    pub attempts: u32,
    pub retries: DispatchRetrySummary,
}

/// Structured failure returned by [`start_and_deliver_prompt`] when the agent
/// never becomes ready or prime delivery fails after bounded retries.
#[derive(Debug)]
pub struct LaunchDeliveryError {
    pub stage: LaunchFailureStage,
    pub attempts: u32,
    pub retries: DispatchRetrySummary,
    pub error: HerdrError,
}

/// Result of probing `QUARTERMASTER_TASK` in an existing Herdr pane's live
/// process environment.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PaneFenceProbe {
    /// Successfully inspected the pane's live process environment for
    /// `QUARTERMASTER_TASK`. `value` is `Some(task_id)` when set and non-empty,
    /// or `None` when absent/empty.
    Observed {
        value: Option<String>,
        pid: Option<u32>,
        process: String,
    },
    /// Could not inspect the pane's live process environment (e.g. remote
    /// Herdr, non-Linux platform, missing `pane.process_info`, or unreadable `/proc`).
    Unavailable { reason: String },
}

impl Default for PaneFenceProbe {
    fn default() -> Self {
        Self::Unavailable {
            reason: "pane process environment was not inspected".to_string(),
        }
    }
}

/// Snapshot of an existing Herdr pane returned by [`HerdrBackend::inspect_pane`]
/// for `dispatch --attach` validation and fence verification.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct InspectedPane {
    pub pane_id: String,
    pub workspace_id: String,
    pub tab_id: Option<String>,
    pub workspace_label: Option<String>,
    pub workspace_worktree_path: Option<String>,
    pub workspace_repo_root: Option<String>,
    pub cwd: Option<String>,
    pub foreground_cwd: Option<String>,
    pub agent_name: Option<String>,
    pub agent_kind: Option<String>,
    pub agent_status: Option<String>,
    pub foreground_argv: Vec<String>,
    pub shell_pid: Option<u32>,
    pub foreground_pid: Option<u32>,
    pub env_probe: PaneFenceProbe,
    pub restore_error: Option<String>,
}

/// Summary of an already-running worker agent observed in Herdr.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunningAgent {
    pub name: String,
    pub agent_kind: String,
    pub status: String,
    pub workspace_id: String,
    pub tab_id: String,
    pub pane_id: String,
    pub cwd: Option<String>,
}

/// Request to open or reuse a Herdr workspace + pane for a task worktree.
#[derive(Debug, Clone)]
pub struct OpenPaneRequest {
    pub worktree_path: String,
    pub agent_name: String,
    pub tab_label: String,
    pub env: BTreeMap<String, String>,
    pub focus: bool,
}

/// Opened (or reused) Herdr workspace + pane ready for `agent.start`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OpenedPane {
    pub workspace_id: String,
    pub tab_id: Option<String>,
    pub pane_id: String,
    pub reused_workspace: bool,
}

/// Request to launch an interactive agent inside an open Herdr pane.
#[derive(Debug, Clone)]
pub struct StartAgentRequest {
    pub agent_name: String,
    pub kind: String,
    pub pane_id: String,
    pub args: Vec<String>,
    pub timeout_ms: u64,
}

/// Thin async integration seam between dispatch/focus orchestration and Herdr,
/// so dispatch and focus logic can be tested cleanly without a live Herdr server.
pub trait HerdrBackend: Send + Sync {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>>;

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>>;

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>>;

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>>;

    fn focus_dispatch<'a>(
        &'a self,
        workspace_id: &'a str,
        pane_id: &'a str,
        agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>>;

    /// Checks whether the started agent pane is interactive and ready to accept
    /// a prompt (e.g. Herdr `interactive_ready == true`). Defaults to
    /// [`AgentReadiness::Unsupported`] so existing test fakes stay compatible.
    fn check_agent_readiness<'a>(
        &'a self,
        _agent_name: &'a str,
        _pane_id: &'a str,
    ) -> BoxFuture<'a, Result<AgentReadiness, HerdrError>> {
        Box::pin(async { Ok(AgentReadiness::Unsupported) })
    }

    /// Single non-retrying `agent.start` attempt used by higher-level readiness
    /// orchestration so callers do not stack duplicate retry loops.
    fn start_agent_once<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        self.start_agent(req)
    }

    /// Single non-retrying `agent.prompt` attempt used by higher-level readiness
    /// orchestration and single-shot doorbells.
    fn prompt_agent_once<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        self.prompt_agent(target, text)
    }

    /// Inspects an existing Herdr pane by ID for `dispatch --attach`. Returns
    /// `Ok(None)` when the named pane does not exist in Herdr.
    fn inspect_pane<'a>(
        &'a self,
        _pane_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<InspectedPane>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    /// Lists all agents currently registered in Herdr.
    fn list_agents<'a>(&'a self) -> BoxFuture<'a, Result<Vec<AgentInfo>, HerdrError>> {
        Box::pin(async { Ok(Vec::new()) })
    }

    /// Fetches a single agent by name or pane ID (`agent.get`). Returns
    /// `Ok(None)` when no matching agent exists.
    fn get_agent<'a>(
        &'a self,
        _target: &'a str,
    ) -> BoxFuture<'a, Result<Option<AgentInfo>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    /// Fetches workspace metadata by workspace ID. Returns `Ok(None)` when the
    /// workspace no longer exists.
    fn get_workspace<'a>(
        &'a self,
        _workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<WorkspaceInfo>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    /// Lists panes belonging to `workspace_id`. Returns `Ok(None)` when the
    /// workspace does not exist (`workspace_not_found`).
    fn list_workspace_panes<'a>(
        &'a self,
        _workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<Vec<PaneInfo>>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    /// Closes an entire Herdr workspace. Returns `Ok(true)` if closed, or
    /// `Ok(false)` when the workspace was already gone (`workspace_not_found`).
    fn close_workspace<'a>(
        &'a self,
        _workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async {
            Err(HerdrError::Rpc {
                method: "workspace.close".to_string(),
                code: "unknown_method".to_string(),
                message: "workspace.close not implemented on backend".to_string(),
            })
        })
    }

    /// Closes a single Herdr pane without closing its workspace. Returns
    /// `Ok(true)` if closed, or `Ok(false)` when the pane or its workspace was
    /// already gone (`pane_not_found` / `workspace_not_found`).
    fn close_pane<'a>(&'a self, _pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async {
            Err(HerdrError::Rpc {
                method: "pane.close".to_string(),
                code: "unknown_method".to_string(),
                message: "pane.close not implemented on backend".to_string(),
            })
        })
    }

    /// Reports display-only Quartermaster metadata (`pane.report_metadata`) to
    /// Herdr for a pane. Defaults to a no-op so minimal test fakes stay compatible.
    fn report_pane_metadata<'a>(
        &'a self,
        _pane_id: &'a str,
        _metadata: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async { Ok(()) })
    }

    /// Returns true if a pane's viewport is currently scrolled up from the
    /// bottom, so background metadata refreshes can skip mutating scrolled
    /// panes. Defaults to `Ok(false)`.
    fn is_pane_scrolled<'a>(
        &'a self,
        _pane_id: &'a str,
    ) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async { Ok(false) })
    }

    /// Sets Herdr's agent sidebar view to sort by `state_change_seq` descending.
    fn set_agent_view_recent<'a>(
        &'a self,
        source: &'a str,
        label: &'a str,
    ) -> BoxFuture<'a, Result<AgentViewStatus, HerdrError>> {
        let source = source.to_string();
        let label = label.to_string();
        Box::pin(async move {
            Ok(AgentViewStatus {
                active: true,
                source: Some(source),
                label: Some(label),
            })
        })
    }

    /// Clears Herdr's custom agent sidebar view for `source`.
    fn clear_agent_view<'a>(
        &'a self,
        _source: Option<&'a str>,
    ) -> BoxFuture<'a, Result<AgentViewStatus, HerdrError>> {
        Box::pin(async { Ok(AgentViewStatus::default()) })
    }
}

/// Herdr RPC code when an agent pane is still booting or not yet interactive.
pub const TRANSIENT_RPC_CODE_AGENT_NOT_READY: &str = "agent_not_ready";

/// Herdr RPC code when a newly opened pane is not yet an available shell (or
/// transiently busy during startup).
pub const TRANSIENT_RPC_CODE_AGENT_PANE_BUSY: &str = "agent_pane_busy";

/// Classifies a Herdr RPC error code as a transient dispatch/readiness error
/// eligible for bounded retry, returning its canonical error kind string.
pub fn transient_readiness_error_kind_for_code(code: &str) -> Option<&'static str> {
    match code {
        TRANSIENT_RPC_CODE_AGENT_NOT_READY => Some(TRANSIENT_RPC_CODE_AGENT_NOT_READY),
        TRANSIENT_RPC_CODE_AGENT_PANE_BUSY => Some(TRANSIENT_RPC_CODE_AGENT_PANE_BUSY),
        _ => None,
    }
}

/// Shared transient-error classification for all dispatch readiness/launch
/// retry paths (`dispatch`, `review start`, `qm-schedule-runner`, and
/// `SocketHerdrBackend`), covering both `agent_not_ready` and `agent_pane_busy`.
pub fn transient_readiness_error_kind(err: &HerdrError) -> Option<&'static str> {
    err.rpc_code()
        .and_then(transient_readiness_error_kind_for_code)
}

/// Returns true if `err` is classified as transient by
/// [`transient_readiness_error_kind`].
pub fn is_transient_readiness_error(err: &HerdrError) -> bool {
    transient_readiness_error_kind(err).is_some()
}

/// Injectable async clock seam for [`start_and_deliver_prompt_with_clock`] and
/// [`RetryBudget`], enabling zero-wall-clock deterministic simulation testing
/// (DST) with controllable time advancement and deterministic jitter.
pub trait AsyncClock: Clock + Send + Sync {
    /// Sleeps for `dur` (advancing virtual time instantly under `SimClock`).
    fn sleep<'a>(&'a self, dur: Duration) -> BoxFuture<'a, ()>;

    /// Returns a bounded jitter offset in `0..=max_ms` milliseconds to add to
    /// exponential backoff delays (preventing synchronized retry thundering herds).
    fn jitter_ms(&self, max_ms: u64) -> u64 {
        let _ = max_ms;
        0
    }
}

/// Production [`AsyncClock`] backed by [`SystemTime::now`], [`tokio::time::sleep`],
/// and lightweight xorshift64 jitter.
#[derive(Debug)]
pub struct TokioClock {
    state: AtomicU64,
    enable_jitter: bool,
}

impl Default for TokioClock {
    fn default() -> Self {
        let seed = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos() as u64)
            .unwrap_or(0x9e37_79b9_7f4a_7c15)
            ^ 0xa076_1d64_78bd_642f;
        Self {
            state: AtomicU64::new(if seed == 0 { 1 } else { seed }),
            enable_jitter: true,
        }
    }
}

impl TokioClock {
    pub fn without_jitter() -> Self {
        Self {
            state: AtomicU64::new(1),
            enable_jitter: false,
        }
    }

    fn next_u64(&self) -> u64 {
        let mut cur = self.state.load(Ordering::Relaxed);
        loop {
            let mut x = cur;
            x ^= x << 13;
            x ^= x >> 7;
            x ^= x << 17;
            match self
                .state
                .compare_exchange_weak(cur, x, Ordering::Relaxed, Ordering::Relaxed)
            {
                Ok(_) => return x,
                Err(actual) => cur = actual,
            }
        }
    }
}

impl Clock for TokioClock {
    fn now(&self) -> SystemTime {
        SystemTime::now()
    }
}

impl AsyncClock for TokioClock {
    fn sleep<'a>(&'a self, dur: Duration) -> BoxFuture<'a, ()> {
        Box::pin(async move {
            tokio::time::sleep(dur).await;
        })
    }

    fn jitter_ms(&self, max_ms: u64) -> u64 {
        if !self.enable_jitter || max_ms == 0 {
            return 0;
        }
        self.next_u64() % (max_ms + 1)
    }
}

struct RetryBudget {
    clock: Arc<dyn AsyncClock>,
    deadline: SystemTime,
    initial_backoff: Duration,
    backoff: Duration,
    max_backoff: Duration,
    attempts: u32,
    retries: DispatchRetrySummary,
}

impl RetryBudget {
    fn new(policy: ReadinessPolicy, clock: Arc<dyn AsyncClock>) -> Self {
        let initial_backoff = policy.initial_backoff.max(Duration::from_millis(1));
        let max_backoff = policy.max_backoff.max(initial_backoff);
        let deadline = clock
            .now()
            .checked_add(policy.timeout)
            .unwrap_or_else(|| clock.now());
        Self {
            clock,
            deadline,
            initial_backoff,
            backoff: initial_backoff,
            max_backoff,
            attempts: 0,
            retries: DispatchRetrySummary::default(),
        }
    }

    fn record_retry(&mut self, error_kind: &str) {
        self.retries.record(error_kind);
    }

    fn reset_backoff(&mut self) {
        self.backoff = self.initial_backoff;
    }

    fn remaining(&self) -> Option<Duration> {
        let now = self.clock.now();
        match self.deadline.duration_since(now) {
            Ok(rem) if !rem.is_zero() => Some(rem),
            _ => None,
        }
    }

    async fn sleep_or_exhausted(&mut self) -> bool {
        let Some(rem) = self.remaining() else {
            return false;
        };
        let jitter_cap_ms = (self.backoff.as_millis() as u64) / 4;
        let jitter = Duration::from_millis(self.clock.jitter_ms(jitter_cap_ms));
        let sleep_for = self.backoff.saturating_add(jitter).min(rem);
        if !sleep_for.is_zero() {
            self.clock.sleep(sleep_for).await;
        }
        self.backoff = (self.backoff * 2).min(self.max_backoff);
        true
    }
}

async fn wait_until_agent_ready(
    herdr: &dyn HerdrBackend,
    agent_name: &str,
    pane_id: &str,
    budget: &mut RetryBudget,
) -> Result<(), LaunchDeliveryError> {
    loop {
        let (retry_kind, not_ready_err) =
            match herdr.check_agent_readiness(agent_name, pane_id).await {
                Ok(AgentReadiness::Ready | AgentReadiness::Unsupported) => return Ok(()),
                Ok(AgentReadiness::NotReady { reason }) => (
                    TRANSIENT_RPC_CODE_AGENT_NOT_READY,
                    HerdrError::Rpc {
                        method: "agent.get".to_string(),
                        code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                        message: reason,
                    },
                ),
                Ok(AgentReadiness::NotFound) => (
                    TRANSIENT_RPC_CODE_AGENT_NOT_READY,
                    HerdrError::Rpc {
                        method: "agent.get".to_string(),
                        code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                        message: if pane_id.is_empty() {
                            format!("agent {agent_name} is not ready yet")
                        } else {
                            format!("agent {agent_name} in pane {pane_id} is not ready yet")
                        },
                    },
                ),
                Err(err) => {
                    if let Some(kind) = transient_readiness_error_kind(&err) {
                        (kind, err)
                    } else {
                        return Err(LaunchDeliveryError {
                            stage: LaunchFailureStage::Readiness,
                            attempts: budget.attempts.max(1),
                            retries: budget.retries.clone(),
                            error: err,
                        });
                    }
                }
            };

        if !budget.sleep_or_exhausted().await {
            return Err(LaunchDeliveryError {
                stage: LaunchFailureStage::Readiness,
                attempts: budget.attempts.max(1),
                retries: budget.retries.clone(),
                error: not_ready_err,
            });
        }
        budget.record_retry(retry_kind);
        budget.attempts += 1;
    }
}

async fn start_agent_until_ready(
    herdr: &dyn HerdrBackend,
    req: &StartAgentRequest,
    budget: &mut RetryBudget,
) -> Result<Option<StartedAgent>, LaunchDeliveryError> {
    let mut observed_in_pane = false;

    loop {
        if observed_in_pane {
            budget.attempts += 1;
            let (retry_kind, not_ready_err) = match herdr
                .check_agent_readiness(&req.agent_name, &req.pane_id)
                .await
            {
                Ok(AgentReadiness::Ready | AgentReadiness::Unsupported) => return Ok(None),
                Ok(AgentReadiness::NotFound) => {
                    observed_in_pane = false;
                    continue;
                }
                Ok(AgentReadiness::NotReady { reason }) => (
                    TRANSIENT_RPC_CODE_AGENT_NOT_READY,
                    HerdrError::Rpc {
                        method: "agent.get".to_string(),
                        code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                        message: reason,
                    },
                ),
                Err(err) => {
                    if let Some(kind) = transient_readiness_error_kind(&err) {
                        (kind, err)
                    } else {
                        return Err(LaunchDeliveryError {
                            stage: LaunchFailureStage::Readiness,
                            attempts: budget.attempts,
                            retries: budget.retries.clone(),
                            error: err,
                        });
                    }
                }
            };

            if !budget.sleep_or_exhausted().await {
                return Err(LaunchDeliveryError {
                    stage: LaunchFailureStage::Readiness,
                    attempts: budget.attempts,
                    retries: budget.retries.clone(),
                    error: not_ready_err,
                });
            }
            budget.record_retry(retry_kind);
            continue;
        }

        budget.attempts += 1;
        let mut attempt_req = req.clone();
        if budget.attempts > 1 {
            let rem_ms = budget
                .remaining()
                .map(|d| d.as_millis() as u64)
                .unwrap_or(0);
            let base_ms = if req.timeout_ms == 0 {
                DEFAULT_AGENT_START_TIMEOUT_MS
            } else {
                req.timeout_ms
            };
            attempt_req.timeout_ms = rem_ms.clamp(3_001, base_ms.max(3_001));
        }

        match herdr.start_agent_once(&attempt_req).await {
            Ok(started) => {
                wait_until_agent_ready(herdr, &req.agent_name, &req.pane_id, budget).await?;
                return Ok(Some(started));
            }
            Err(err) => {
                let Some(retry_kind) = transient_readiness_error_kind(&err) else {
                    return Err(LaunchDeliveryError {
                        stage: LaunchFailureStage::AgentStart,
                        attempts: budget.attempts,
                        retries: budget.retries.clone(),
                        error: err,
                    });
                };

                if !budget.sleep_or_exhausted().await {
                    return Err(LaunchDeliveryError {
                        stage: LaunchFailureStage::AgentStart,
                        attempts: budget.attempts,
                        retries: budget.retries.clone(),
                        error: err,
                    });
                }
                budget.record_retry(retry_kind);

                // On `agent_not_ready`, Herdr may have already launched the agent
                // in the pane (e.g. startup dialog); probe readiness before
                // issuing a second `agent.start`. On `agent_pane_busy`, Herdr
                // rejected `agent.start` before launching any agent because the
                // target pane was not yet an available shell, so retry
                // `agent.start` directly without probing the pane (which could
                // match an unrelated agent).
                if retry_kind == TRANSIENT_RPC_CODE_AGENT_NOT_READY {
                    match herdr
                        .check_agent_readiness(&req.agent_name, &req.pane_id)
                        .await
                    {
                        Ok(AgentReadiness::Ready) => return Ok(None),
                        Ok(AgentReadiness::NotReady { .. }) => {
                            observed_in_pane = true;
                        }
                        Ok(AgentReadiness::NotFound | AgentReadiness::Unsupported) => {}
                        Err(probe_err) if is_transient_readiness_error(&probe_err) => {}
                        Err(probe_err) => {
                            return Err(LaunchDeliveryError {
                                stage: LaunchFailureStage::Readiness,
                                attempts: budget.attempts,
                                retries: budget.retries.clone(),
                                error: probe_err,
                            });
                        }
                    }
                }
            }
        }
    }
}

async fn deliver_prompt_with_readiness(
    herdr: &dyn HerdrBackend,
    agent_name: &str,
    pane_id: &str,
    text: &str,
    budget: &mut RetryBudget,
) -> Result<(), LaunchDeliveryError> {
    loop {
        budget.attempts += 1;
        match herdr.prompt_agent_once(agent_name, text).await {
            Ok(()) => return Ok(()),
            Err(err) => {
                let Some(retry_kind) = transient_readiness_error_kind(&err) else {
                    return Err(LaunchDeliveryError {
                        stage: LaunchFailureStage::PromptDelivery,
                        attempts: budget.attempts,
                        retries: budget.retries.clone(),
                        error: err,
                    });
                };

                if !budget.sleep_or_exhausted().await {
                    return Err(LaunchDeliveryError {
                        stage: LaunchFailureStage::PromptDelivery,
                        attempts: budget.attempts,
                        retries: budget.retries.clone(),
                        error: err,
                    });
                }
                budget.record_retry(retry_kind);

                wait_until_agent_ready(herdr, agent_name, pane_id, budget).await?;
            }
        }
    }
}

/// Starts the worker agent, waits for pane interactive readiness, and delivers
/// the initial prompt using a single overall bounded timeout and jittered
/// exponential backoff across transient `agent_not_ready` and `agent_pane_busy`
/// responses.
pub async fn start_and_deliver_prompt(
    herdr: &dyn HerdrBackend,
    start_req: &StartAgentRequest,
    prompt_text: &str,
    policy: ReadinessPolicy,
) -> Result<LaunchDeliveryOutcome, LaunchDeliveryError> {
    start_and_deliver_prompt_with_clock(
        herdr,
        start_req,
        prompt_text,
        policy,
        Arc::new(TokioClock::default()),
    )
    .await
}

/// Deterministic variant of [`start_and_deliver_prompt`] backed by an injected
/// [`AsyncClock`] for zero-wall-clock DST simulations.
pub async fn start_and_deliver_prompt_with_clock(
    herdr: &dyn HerdrBackend,
    start_req: &StartAgentRequest,
    prompt_text: &str,
    policy: ReadinessPolicy,
    clock: Arc<dyn AsyncClock>,
) -> Result<LaunchDeliveryOutcome, LaunchDeliveryError> {
    let mut budget = RetryBudget::new(policy, clock);

    let _ = start_agent_until_ready(herdr, start_req, &mut budget).await?;

    // Reset backoff for the prompt phase while preserving the shared overall deadline.
    budget.reset_backoff();
    deliver_prompt_with_readiness(
        herdr,
        &start_req.agent_name,
        &start_req.pane_id,
        prompt_text,
        &mut budget,
    )
    .await?;

    Ok(LaunchDeliveryOutcome {
        attempts: budget.attempts,
        retries: budget.retries,
    })
}

/// Production [`HerdrBackend`] talking directly over Herdr's Unix socket.
#[derive(Debug, Clone)]
pub struct SocketHerdrBackend {
    client: HerdrSocketClient,
    readiness_policy: ReadinessPolicy,
}

impl SocketHerdrBackend {
    pub fn new(client: HerdrSocketClient) -> Self {
        Self {
            client,
            readiness_policy: ReadinessPolicy::default(),
        }
    }

    pub fn from_env(config_override: Option<&str>) -> Self {
        Self {
            client: HerdrSocketClient::from_env(config_override),
            readiness_policy: ReadinessPolicy::from_env(),
        }
    }

    pub fn with_readiness_policy(mut self, policy: ReadinessPolicy) -> Self {
        self.readiness_policy = policy;
        self
    }

    pub fn readiness_policy(&self) -> ReadinessPolicy {
        self.readiness_policy
    }

    pub fn client(&self) -> &HerdrSocketClient {
        &self.client
    }
}

impl HerdrBackend for SocketHerdrBackend {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        Box::pin(async move {
            let agents = self.client.agent_list().await?;
            let found = agents.into_iter().find(|a| {
                a.name.as_deref() == Some(agent_name)
                    || recorded_pane_id
                        .filter(|p| !p.is_empty())
                        .is_some_and(|p| a.pane_id == p && a.agent.is_some())
            });
            Ok(found.map(|a| RunningAgent {
                name: a.name.unwrap_or_else(|| agent_name.to_string()),
                agent_kind: a.agent.unwrap_or_default(),
                status: a.agent_status,
                workspace_id: a.workspace_id,
                tab_id: a.tab_id,
                pane_id: a.pane_id,
                cwd: a.cwd,
            }))
        })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        Box::pin(async move {
            let want_path = clean_posix_path(&req.worktree_path);
            let workspaces = self.client.workspace_list().await?;
            let existing_ws = workspaces.into_iter().find(|ws| {
                ws.label == req.agent_name
                    || ws
                        .worktree
                        .as_ref()
                        .is_some_and(|wt| clean_posix_path(&wt.checkout_path) == want_path)
            });

            if let Some(ws) = existing_ws {
                // Creating a fresh tab inside the existing workspace passes `env`
                // (including QUARTERMASTER_TASK) directly to the spawned PTY
                // regardless of the user's interactive shell.
                let opened = self
                    .client
                    .tab_create(
                        &ws.workspace_id,
                        &req.worktree_path,
                        &req.tab_label,
                        &req.env,
                        req.focus,
                    )
                    .await?;
                return Ok(OpenedPane {
                    workspace_id: opened.workspace_id,
                    tab_id: Some(opened.tab_id),
                    pane_id: opened.pane_id,
                    reused_workspace: true,
                });
            }

            let opened = self
                .client
                .workspace_create(&req.worktree_path, &req.agent_name, &req.env, req.focus)
                .await?;
            if let Some(ref tab_id) = opened.tab_id {
                if !req.tab_label.trim().is_empty() {
                    let _ = self.client.tab_rename(tab_id, &req.tab_label).await;
                }
            }
            Ok(OpenedPane {
                workspace_id: opened.workspace_id,
                tab_id: opened.tab_id,
                pane_id: opened.pane_id,
                reused_workspace: false,
            })
        })
    }

    fn check_agent_readiness<'a>(
        &'a self,
        agent_name: &'a str,
        pane_id: &'a str,
    ) -> BoxFuture<'a, Result<AgentReadiness, HerdrError>> {
        Box::pin(async move {
            let primary = self.client.agent_readiness(agent_name).await?;
            if primary == AgentReadiness::NotFound && !pane_id.is_empty() && pane_id != agent_name {
                return self.client.agent_readiness(pane_id).await;
            }
            Ok(primary)
        })
    }

    fn start_agent_once<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        Box::pin(async move {
            let timeout_ms = if req.timeout_ms == 0 {
                DEFAULT_AGENT_START_TIMEOUT_MS
            } else {
                req.timeout_ms
            };
            self.client
                .agent_start(
                    &req.agent_name,
                    &req.kind,
                    &req.pane_id,
                    &req.args,
                    timeout_ms,
                )
                .await
        })
    }

    fn prompt_agent_once<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let _ = self.client.agent_prompt(target, text).await?;
            Ok(())
        })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        Box::pin(async move {
            let mut budget =
                RetryBudget::new(self.readiness_policy, Arc::new(TokioClock::default()));

            match start_agent_until_ready(self, req, &mut budget).await {
                Ok(Some(started)) => Ok(started),
                Ok(None) => {
                    let agent = self
                        .client
                        .agent_get(&req.agent_name)
                        .await
                        .unwrap_or_else(|_| AgentInfo {
                            name: Some(req.agent_name.clone()),
                            agent: Some(req.kind.clone()),
                            agent_status: "idle".to_string(),
                            pane_id: req.pane_id.clone(),
                            ..Default::default()
                        });
                    Ok(StartedAgent {
                        agent,
                        argv: req.args.clone(),
                    })
                }
                Err(err) => Err(err.error),
            }
        })
    }

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let mut budget =
                RetryBudget::new(self.readiness_policy, Arc::new(TokioClock::default()));

            wait_until_agent_ready(self, target, "", &mut budget)
                .await
                .map_err(|e| e.error)?;

            budget.reset_backoff();
            deliver_prompt_with_readiness(self, target, "", text, &mut budget)
                .await
                .map_err(|e| e.error)
        })
    }

    fn focus_dispatch<'a>(
        &'a self,
        workspace_id: &'a str,
        pane_id: &'a str,
        agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        Box::pin(async move {
            self.client
                .focus_dispatch(workspace_id, pane_id, agent_name)
                .await
        })
    }

    fn inspect_pane<'a>(
        &'a self,
        pane_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<InspectedPane>, HerdrError>> {
        Box::pin(async move {
            let target = pane_id.trim();
            if target.is_empty() {
                return Ok(None);
            }

            let pane = match self.client.pane_get(target).await {
                Ok(p) => p,
                Err(HerdrError::Rpc { ref code, .. }) if code == "pane_not_found" => {
                    return Ok(None);
                }
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "unknown_method" || code == "method_not_found" =>
                {
                    let panes = self.client.pane_list(None).await?;
                    match panes.into_iter().find(|p| p.pane_id == target) {
                        Some(p) => p,
                        None => return Ok(None),
                    }
                }
                Err(err) => return Err(err),
            };

            let agent = match self.client.agent_list().await {
                Ok(list) => list.into_iter().find(|a| a.pane_id == pane.pane_id),
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "unknown_method" || code == "method_not_found" =>
                {
                    None
                }
                Err(err) => return Err(err),
            };

            let workspace = if pane.workspace_id.trim().is_empty() {
                None
            } else {
                match self.client.workspace_get(&pane.workspace_id).await {
                    Ok(ws) => Some(ws),
                    Err(HerdrError::Rpc { ref code, .. }) if code == "workspace_not_found" => None,
                    Err(HerdrError::Rpc { ref code, .. })
                        if code == "unknown_method" || code == "method_not_found" =>
                    {
                        self.client.workspace_list().await.ok().and_then(|list| {
                            list.into_iter()
                                .find(|w| w.workspace_id == pane.workspace_id)
                        })
                    }
                    Err(err) => return Err(err),
                }
            };

            let (foreground_argv, shell_pid, foreground_pid, process_cwd, env_probe) =
                match self.client.pane_process_info(&pane.pane_id).await {
                    Ok(pinfo) => {
                        let primary_fg = primary_foreground_process(&pinfo);
                        let argv = primary_fg.map(|p| p.argv.clone()).unwrap_or_default();
                        let fg_pid = primary_fg.map(|p| p.pid).filter(|&pid| pid > 0);
                        let proc_cwd = primary_fg
                            .and_then(|p| p.cwd.clone())
                            .filter(|s| !s.trim().is_empty());
                        let probe = probe_pane_fence_env(&pinfo);
                        (argv, pinfo.shell_pid, fg_pid, proc_cwd, probe)
                    }
                    Err(HerdrError::Rpc { ref code, .. })
                        if code == "unknown_method" || code == "method_not_found" =>
                    {
                        (
                            Vec::new(),
                            None,
                            None,
                            None,
                            PaneFenceProbe::Unavailable {
                                reason: "herdr server does not support pane.process_info"
                                    .to_string(),
                            },
                        )
                    }
                    Err(err) => (
                        Vec::new(),
                        None,
                        None,
                        None,
                        PaneFenceProbe::Unavailable {
                            reason: format!("pane.process_info unavailable: {err}"),
                        },
                    ),
                };

            let workspace_id = if !pane.workspace_id.trim().is_empty() {
                pane.workspace_id
            } else {
                agent
                    .as_ref()
                    .map(|a| a.workspace_id.clone())
                    .unwrap_or_default()
            };
            let tab_id = non_empty_string(&pane.tab_id)
                .or_else(|| agent.as_ref().and_then(|a| non_empty_string(&a.tab_id)));
            let workspace_label = workspace.as_ref().and_then(|w| non_empty_string(&w.label));
            let workspace_worktree_path = workspace
                .as_ref()
                .and_then(|w| w.worktree.as_ref())
                .and_then(|wt| non_empty_string(&wt.checkout_path));
            let workspace_repo_root = workspace
                .as_ref()
                .and_then(|w| w.worktree.as_ref())
                .and_then(|wt| non_empty_string(&wt.repo_root));

            let cwd = pane.cwd.as_deref().and_then(non_empty_string).or_else(|| {
                agent
                    .as_ref()
                    .and_then(|a| a.cwd.as_deref())
                    .and_then(non_empty_string)
            });
            let foreground_cwd = pane
                .foreground_cwd
                .as_deref()
                .and_then(non_empty_string)
                .or(process_cwd);

            let agent_name = agent
                .as_ref()
                .and_then(|a| a.name.as_deref())
                .and_then(non_empty_string);
            let agent_kind = agent
                .as_ref()
                .and_then(|a| a.agent.as_deref())
                .and_then(non_empty_string)
                .or_else(|| pane.agent.as_deref().and_then(non_empty_string));
            let agent_status = agent
                .as_ref()
                .and_then(|a| non_empty_string(&a.agent_status))
                .or_else(|| non_empty_string(&pane.agent_status));

            Ok(Some(InspectedPane {
                pane_id: pane.pane_id,
                workspace_id,
                tab_id,
                workspace_label,
                workspace_worktree_path,
                workspace_repo_root,
                cwd,
                foreground_cwd,
                agent_name,
                agent_kind,
                agent_status,
                foreground_argv,
                shell_pid,
                foreground_pid,
                env_probe,
                restore_error: pane.restore_error.as_deref().and_then(non_empty_string),
            }))
        })
    }

    fn list_agents<'a>(&'a self) -> BoxFuture<'a, Result<Vec<AgentInfo>, HerdrError>> {
        Box::pin(async move { self.client.agent_list().await })
    }

    fn get_agent<'a>(
        &'a self,
        target: &'a str,
    ) -> BoxFuture<'a, Result<Option<AgentInfo>, HerdrError>> {
        Box::pin(async move {
            let trimmed = target.trim();
            if trimmed.is_empty() {
                return Ok(None);
            }
            match self.client.agent_get(trimmed).await {
                Ok(agent) => Ok(Some(agent)),
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "agent_not_found" || code == "pane_not_found" =>
                {
                    Ok(None)
                }
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "unknown_method" || code == "method_not_found" =>
                {
                    let agents = self.client.agent_list().await?;
                    Ok(agents
                        .into_iter()
                        .find(|a| a.name.as_deref() == Some(trimmed) || a.pane_id == trimmed))
                }
                Err(HerdrError::Protocol(_)) => {
                    // Minimal test socket stubs may return `{}` for unimplemented `agent.get`.
                    let agents = self.client.agent_list().await?;
                    Ok(agents
                        .into_iter()
                        .find(|a| a.name.as_deref() == Some(trimmed) || a.pane_id == trimmed))
                }
                Err(err) => Err(err),
            }
        })
    }

    fn get_workspace<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<WorkspaceInfo>, HerdrError>> {
        Box::pin(async move {
            let trimmed = workspace_id.trim();
            if trimmed.is_empty() {
                return Ok(None);
            }
            match self.client.workspace_get(trimmed).await {
                Ok(ws) => Ok(Some(ws)),
                Err(HerdrError::Rpc { ref code, .. }) if code == "workspace_not_found" => Ok(None),
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "unknown_method" || code == "method_not_found" =>
                {
                    let list = self.client.workspace_list().await?;
                    Ok(list.into_iter().find(|w| w.workspace_id == trimmed))
                }
                Err(HerdrError::Protocol(_)) => {
                    let list = self.client.workspace_list().await?;
                    Ok(list.into_iter().find(|w| w.workspace_id == trimmed))
                }
                Err(err) => Err(err),
            }
        })
    }

    fn list_workspace_panes<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<Vec<PaneInfo>>, HerdrError>> {
        Box::pin(async move {
            let trimmed = workspace_id.trim();
            if trimmed.is_empty() {
                return Ok(None);
            }
            match self.client.pane_list(Some(trimmed)).await {
                Ok(panes) => Ok(Some(panes)),
                Err(HerdrError::Rpc { ref code, .. }) if code == "workspace_not_found" => Ok(None),
                Err(err) => Err(err),
            }
        })
    }

    fn close_workspace<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move {
            let trimmed = workspace_id.trim();
            if trimmed.is_empty() {
                return Ok(false);
            }
            match self.client.workspace_close(trimmed).await {
                Ok(()) => Ok(true),
                Err(HerdrError::Rpc { ref code, .. }) if code == "workspace_not_found" => Ok(false),
                Err(err) => Err(err),
            }
        })
    }

    fn close_pane<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move {
            let trimmed = pane_id.trim();
            if trimmed.is_empty() {
                return Ok(false);
            }
            match self.client.pane_close(trimmed).await {
                Ok(()) => Ok(true),
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "pane_not_found" || code == "workspace_not_found" =>
                {
                    Ok(false)
                }
                Err(err) => Err(err),
            }
        })
    }

    fn report_pane_metadata<'a>(
        &'a self,
        pane_id: &'a str,
        metadata: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let trimmed = pane_id.trim();
            if trimmed.is_empty() {
                return Ok(());
            }
            match self.client.pane_report_metadata(trimmed, metadata).await {
                Ok(()) => Ok(()),
                Err(HerdrError::Rpc { ref code, .. })
                    if code == "unknown_method"
                        || code == "method_not_found"
                        || code == "pane_not_found"
                        || code == "workspace_not_found" =>
                {
                    Ok(())
                }
                Err(err) => Err(err),
            }
        })
    }

    fn is_pane_scrolled<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move { self.client.pane_is_scrolled(pane_id).await })
    }

    fn set_agent_view_recent<'a>(
        &'a self,
        source: &'a str,
        label: &'a str,
    ) -> BoxFuture<'a, Result<AgentViewStatus, HerdrError>> {
        Box::pin(async move { self.client.agent_view_set_recent(source, label).await })
    }

    fn clear_agent_view<'a>(
        &'a self,
        source: Option<&'a str>,
    ) -> BoxFuture<'a, Result<AgentViewStatus, HerdrError>> {
        Box::pin(async move { self.client.agent_view_clear(source).await })
    }
}

fn non_empty_string(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.to_string())
    }
}

fn primary_foreground_process(
    pinfo: &PaneProcessInfo,
) -> Option<&crate::protocol::PaneProcessEntry> {
    if let Some(pgid) = pinfo.foreground_process_group_id {
        if let Some(found) = pinfo.foreground_processes.iter().find(|p| p.pid == pgid) {
            return Some(found);
        }
    }
    pinfo.foreground_processes.first()
}

/// Parses a single environment variable value from a Linux `/proc/<pid>/environ`
/// NUL-delimited byte buffer, inspecting only `key` and ignoring all other entries.
pub fn parse_env_var_from_proc_environ(bytes: &[u8], key: &str) -> Option<String> {
    let prefix = format!("{key}=");
    let prefix_bytes = prefix.as_bytes();
    for entry in bytes.split(|&b| b == 0) {
        if let Some(val) = entry.strip_prefix(prefix_bytes) {
            let decoded = String::from_utf8_lossy(val);
            let trimmed = decoded.trim();
            if !trimmed.is_empty() {
                return Some(trimmed.to_string());
            }
            return None;
        }
    }
    None
}

#[cfg(target_os = "linux")]
fn read_proc_env_var(pid: u32, key: &str) -> Result<Option<String>, String> {
    let path = format!("/proc/{pid}/environ");
    let raw = std::fs::read(&path).map_err(|err| format!("cannot read {path}: {err}"))?;
    Ok(parse_env_var_from_proc_environ(&raw, key))
}

#[cfg(not(target_os = "linux"))]
fn read_proc_env_var(_pid: u32, _key: &str) -> Result<Option<String>, String> {
    Err("process environment inspection is only supported on Linux".to_string())
}

fn probe_pane_fence_env(pinfo: &PaneProcessInfo) -> PaneFenceProbe {
    let fg_candidates: Vec<(u32, String)> = {
        let mut out = Vec::new();
        if let Some(primary) = primary_foreground_process(pinfo) {
            if primary.pid > 0 {
                let name = if primary.name.trim().is_empty() {
                    "process".to_string()
                } else {
                    primary.name.trim().to_string()
                };
                out.push((primary.pid, name));
            }
        }
        for proc_entry in &pinfo.foreground_processes {
            if proc_entry.pid > 0 && !out.iter().any(|(pid, _)| *pid == proc_entry.pid) {
                let name = if proc_entry.name.trim().is_empty() {
                    "process".to_string()
                } else {
                    proc_entry.name.trim().to_string()
                };
                out.push((proc_entry.pid, name));
            }
        }
        out
    };

    if !fg_candidates.is_empty() {
        let mut first_observed_absent: Option<(u32, String)> = None;
        let mut last_err: Option<String> = None;
        for (pid, name) in fg_candidates {
            match read_proc_env_var(pid, QM_WORKER_TASK_ENV) {
                Ok(Some(val)) => {
                    return PaneFenceProbe::Observed {
                        value: Some(val),
                        pid: Some(pid),
                        process: name,
                    };
                }
                Ok(None) => {
                    if first_observed_absent.is_none() {
                        first_observed_absent = Some((pid, name));
                    }
                }
                Err(err) => {
                    last_err = Some(err);
                }
            }
        }
        if let Some((pid, name)) = first_observed_absent {
            return PaneFenceProbe::Observed {
                value: None,
                pid: Some(pid),
                process: name,
            };
        }
        return PaneFenceProbe::Unavailable {
            reason: last_err.unwrap_or_else(|| "unable to inspect foreground process".to_string()),
        };
    }

    if let Some(shell_pid) = pinfo.shell_pid.filter(|&pid| pid > 0) {
        return match read_proc_env_var(shell_pid, QM_WORKER_TASK_ENV) {
            Ok(value) => PaneFenceProbe::Observed {
                value,
                pid: Some(shell_pid),
                process: "shell".to_string(),
            },
            Err(reason) => PaneFenceProbe::Unavailable { reason },
        };
    }

    PaneFenceProbe::Unavailable {
        reason: "pane process_info reported no shell or foreground pid".to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_quartermaster_task_from_proc_environ_without_leaking_other_vars() {
        let buf = b"PATH=/usr/bin\0QUARTERMASTER_TASK=t-abc123\0SECRET_TOKEN=hidden\0";
        assert_eq!(
            parse_env_var_from_proc_environ(buf, QM_WORKER_TASK_ENV).as_deref(),
            Some("t-abc123")
        );

        let absent = b"PATH=/usr/bin\0HOME=/home/tj\0";
        assert_eq!(
            parse_env_var_from_proc_environ(absent, QM_WORKER_TASK_ENV),
            None
        );

        let empty = b"QUARTERMASTER_TASK=   \0PATH=/usr/bin\0";
        assert_eq!(
            parse_env_var_from_proc_environ(empty, QM_WORKER_TASK_ENV),
            None
        );

        let prefix_trap = b"OTHER_QUARTERMASTER_TASK=t-wrong1\0QUARTERMASTER_TASK_EXTRA=t-wrong2\0";
        assert_eq!(
            parse_env_var_from_proc_environ(prefix_trap, QM_WORKER_TASK_ENV),
            None
        );
    }
}
