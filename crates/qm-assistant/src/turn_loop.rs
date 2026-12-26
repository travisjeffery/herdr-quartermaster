//! Non-blocking, idempotent [`TurnCoordinator`] implementing Loop 1 and FSM 1:
//! - O(1) transactional admission (`admit_message`)
//! - Main lane + bounded parallel lanes (`Arc<tokio::sync::Semaphore>`, default 8, max 32)
//! - Steering (`pi --mode rpc`) vs FIFO queue (`agy` or `mode=queue`)
//! - Model-free fast-path command router when main lane is idle
//! - Disposable between-turn session rotation preserving `(stream_id, seq)` and `thread_id`
//! - Crash recovery transitioning in-flight inputs to `Uncertain` with ZERO auto-resend

use std::collections::VecDeque;
use std::fmt;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, RwLock};

use async_trait::async_trait;
use qm_core::{
    extract_seed_entities, transition_turn_lane, AnswerDecisionInput, AssistantConfig,
    CandidateRun, CandidateRunState, CandidateSlotSpec, CandidateState, Clock, DeskInput,
    DeskStreamEvent, DeskThread, FastPathCommand, InputMode, InputSource, InputState,
    MemoryNodeKind, MemoryProposalState, PrimeData, QmConfig, ReconcileAction, ReplyToRef,
    RunnerKind, RunnerProcessFence, StreamEventKind, SystemClock, ToolCallSpec, TurnLaneAggregate,
    TurnLaneCommand, TurnLaneState, TurnState, CURRENT_SCHEMA_VERSION, DEFAULT_MEMORY_SEARCH_LIMIT,
    QM_WORKER_TASK_ENV,
};
use qm_herdr::{AsyncClock, HerdrBackend, HerdrError, ReadinessPolicy, TokioClock};
use qm_orchestrator::{
    execute_multi_candidate_dispatch_with_clock, CandidateWorktreePreparer,
    MultiCandidateDispatchRequest, OrchestratorError,
};
use qm_store::{
    AdmitDeskInputRequest, CompleteDeskTurnRequest, CreateMemoryProposalInput, MemorySearchRequest,
    ReconcileDeskInputResult, StartDeskTurnRequest, StoreError, WatchListFilter, WriteStore,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio::sync::{broadcast, mpsc, Mutex, Notify, Semaphore};

use crate::context::{ContextAssembler, ContextInputs, SettledDecisionSummary};
use crate::policy::{
    detect_observed_external_write_tool, parse_draft_proposals, parse_memory_proposals,
    InterceptedToolCall, ToolPolicyInterceptor,
};
use crate::runner::{redact_secrets, AssistantRunner, RunnerError, RunnerEvent, RunnerTurnRequest};
use crate::skills::SkillLoader;

const BROADCAST_CAPACITY: usize = 1024;

/// Errors returned by [`TurnCoordinator`].
#[derive(Debug)]
pub enum AssistantError {
    Store(StoreError),
    Runner(RunnerError),
    Conflict(String),
    InvalidInput(String),
    NotFound(String),
    Unavailable(String),
}

impl fmt::Display for AssistantError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Store(e) => write!(f, "{e}"),
            Self::Runner(e) => write!(f, "{e}"),
            Self::Conflict(msg) => write!(f, "conflict: {msg}"),
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::NotFound(msg) => write!(f, "not found: {msg}"),
            Self::Unavailable(msg) => write!(f, "unavailable: {msg}"),
        }
    }
}

impl std::error::Error for AssistantError {}

impl From<StoreError> for AssistantError {
    fn from(err: StoreError) -> Self {
        match err {
            StoreError::KeyConflict { family, key } => {
                Self::Conflict(format!("idempotency conflict on {family}:{key}"))
            }
            StoreError::Conflict(msg) | StoreError::InvalidTransition(msg) => Self::Conflict(msg),
            StoreError::NotFound(msg) | StoreError::TaskNotFound(msg) => Self::NotFound(msg),
            StoreError::Domain(d) => Self::InvalidInput(d.to_string()),
            other => Self::Store(other),
        }
    }
}

impl From<RunnerError> for AssistantError {
    fn from(err: RunnerError) -> Self {
        Self::Runner(err)
    }
}

/// Request accepted by [`TurnCoordinator::admit_message`].
#[derive(Debug, Clone)]
pub struct AdmitMessageRequest {
    pub input_id: String,
    pub client_id: String,
    pub source: InputSource,
    pub mode: InputMode,
    pub text: String,
    pub reply_to: Option<ReplyToRef>,
    pub attachment_ids: Vec<String>,
    pub causation_event_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: i32,
}

/// Result returned by [`TurnCoordinator::admit_message`].
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AdmitMessageResult {
    pub input: DeskInput,
    pub deduped: bool,
    pub fast_path: bool,
    pub steered: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stream_seq: Option<i64>,
}

/// Live status snapshot returned by `GET /desk/status` and `quartermaster-rs desk status`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DeskStatus {
    pub thread_id: String,
    pub stream_id: String,
    pub runner_kind: RunnerKind,
    pub model: String,
    pub supports_steering: bool,
    pub main_lane_state: TurnLaneState,
    pub main_lane_epoch: i64,
    pub main_queue_len: usize,
    pub parallel_running: usize,
    pub parallel_queued: usize,
    pub parallel_max: usize,
    pub uncertain_count: usize,
    pub schema_version: i32,
    pub herdr_connected: bool,
}

struct MainLaneState {
    lane: TurnLaneAggregate,
    queue: VecDeque<DeskInput>,
    steered_inputs: Vec<DeskInput>,
    session_tokens: u64,
}

impl MainLaneState {
    fn new(initial_epoch: i64) -> Self {
        let mut lane = TurnLaneAggregate::new("main");
        lane.lane_epoch = initial_epoch;
        Self {
            lane,
            queue: VecDeque::new(),
            steered_inputs: Vec::new(),
            session_tokens: 0,
        }
    }
}

/// Request to dispatch a multi-candidate speculative workflow from assistant chat or PWA.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChatCandidateDispatchRequest {
    pub task_id: String,
    pub candidate_count: usize,
    #[serde(default)]
    pub candidate_agents: Vec<String>,
    #[serde(default)]
    pub candidate_models: Vec<String>,
    #[serde(default)]
    pub actor: String,
    #[serde(default)]
    pub source_turn_id: Option<String>,
}

/// Pluggable dispatcher executing `--candidates N` workflows from assistant chat
/// and the Desk API.
///
/// Production installs [`OrchestratorCandidateChatDispatcher`], which invokes
/// [`qm_orchestrator::execute_multi_candidate_dispatch_with_clock`] to create
/// isolated worktrees and launch real Herdr candidate panes. If no dispatcher is
/// configured on [`TurnCoordinator`], multi-candidate dispatch fails closed
/// without creating a phantom `running` run.
#[async_trait]
pub trait CandidateChatDispatcher: Send + Sync {
    async fn dispatch_candidates(
        &self,
        req: &ChatCandidateDispatchRequest,
    ) -> Result<CandidateRun, AssistantError>;
}

/// Orchestrator-backed multi-candidate dispatcher executing the same
/// [`qm_orchestrator::execute_multi_candidate_dispatch_with_clock`] pipeline
/// as `quartermaster-rs dispatch <task> --candidates N`, with injectable
/// [`HerdrBackend`], [`CandidateWorktreePreparer`], [`QmConfig`], and
/// `worktree_root`.
///
/// Never merges, pushes, or sends anything externally.
pub struct OrchestratorCandidateChatDispatcher {
    store: WriteStore,
    qm_config: QmConfig,
    worktree_root: PathBuf,
    herdr: Arc<dyn HerdrBackend>,
    worktrees: Arc<dyn CandidateWorktreePreparer>,
    readiness: ReadinessPolicy,
    clock: Arc<dyn AsyncClock>,
    notes_limit: i64,
    agy_settings_path: Option<PathBuf>,
}

impl OrchestratorCandidateChatDispatcher {
    pub fn new(
        store: WriteStore,
        qm_config: QmConfig,
        worktree_root: PathBuf,
        herdr: Arc<dyn HerdrBackend>,
        worktrees: Arc<dyn CandidateWorktreePreparer>,
    ) -> Self {
        Self {
            store,
            qm_config,
            worktree_root,
            herdr,
            worktrees,
            readiness: ReadinessPolicy::from_env(),
            clock: Arc::new(TokioClock::default()),
            notes_limit: 20,
            agy_settings_path: None,
        }
    }

    pub fn with_readiness(mut self, readiness: ReadinessPolicy) -> Self {
        self.readiness = readiness;
        self
    }

    pub fn with_clock(mut self, clock: Arc<dyn AsyncClock>) -> Self {
        self.clock = clock;
        self
    }

    pub fn with_notes_limit(mut self, notes_limit: i64) -> Self {
        self.notes_limit = notes_limit;
        self
    }

    pub fn with_agy_settings_path(mut self, path: Option<PathBuf>) -> Self {
        self.agy_settings_path = path;
        self
    }
}

fn render_chat_candidate_brief(
    data: &PrimeData,
    slot: &CandidateSlotSpec,
    total_candidates: usize,
    worktree_path: &str,
    branch: &str,
    fencing: i64,
) -> String {
    use std::fmt::Write as _;

    let mut out = String::new();
    let model_note = slot
        .model
        .as_deref()
        .map(|m| format!(" model={m}"))
        .unwrap_or_default();
    let _ = writeln!(
        out,
        "You are speculative candidate {}/{total_candidates} ({}{model_note}) working on task {}: {}",
        slot.index,
        slot.agent_kind,
        data.id,
        data.title.trim()
    );
    let _ = writeln!(
        out,
        "Isolated candidate worktree: {worktree_path} (branch {branch}, claim fencing {fencing})."
    );
    let _ = writeln!(
        out,
        "{QM_WORKER_TASK_ENV}={} is set. Work independently on your own branch; when finished, commit all changes cleanly and run `quartermaster-rs exec --receipt -- <test-cmd>` to record verifiable evidence.",
        data.id
    );
    let _ = writeln!(
        out,
        "All candidates will be filtered by deterministic conformance gates and compared by an independent reviewer; only the winning candidate will be kept.\n"
    );
    if !data.description.trim().is_empty() {
        let _ = writeln!(out, "## Description\n{}\n", data.description.trim());
    }
    if !data.criteria.criteria.is_empty() {
        let _ = writeln!(out, "## Acceptance Criteria");
        for item in &data.criteria.criteria {
            let _ = writeln!(out, "- {item}");
        }
        out.push('\n');
    }
    if !data.notes.is_empty() {
        let _ = writeln!(out, "## Recent Notes");
        for note in &data.notes {
            let _ = writeln!(out, "- ({}) {}", note.created_at, note.body.trim());
        }
    }
    out
}

fn map_orchestrator_error(err: OrchestratorError) -> AssistantError {
    match err {
        OrchestratorError::Store(e) => AssistantError::from(e),
        OrchestratorError::Herdr(HerdrError::InvalidInput(msg)) => {
            AssistantError::InvalidInput(msg)
        }
        OrchestratorError::Herdr(e) => AssistantError::Unavailable(redact_secrets(&e.to_string())),
    }
}

#[async_trait]
impl CandidateChatDispatcher for OrchestratorCandidateChatDispatcher {
    async fn dispatch_candidates(
        &self,
        req: &ChatCandidateDispatchRequest,
    ) -> Result<CandidateRun, AssistantError> {
        let actor = if req.actor.trim().is_empty() {
            "operator".to_string()
        } else {
            req.actor.trim().to_string()
        };

        let dispatch_req = MultiCandidateDispatchRequest {
            task_id: req.task_id.clone(),
            count: req.candidate_count,
            agent_kind: None,
            model: None,
            candidate_agents: req.candidate_agents.clone(),
            candidate_models: req.candidate_models.clone(),
            focus: false,
            actor: Some(actor),
            ttl_seconds: None,
            notes_limit: self.notes_limit,
            readiness: self.readiness,
            agy_settings_path: self.agy_settings_path.clone(),
        };

        let mut brief_fn = render_chat_candidate_brief;
        let report = execute_multi_candidate_dispatch_with_clock(
            &self.store,
            &self.qm_config,
            &self.worktree_root,
            self.herdr.as_ref(),
            self.worktrees.as_ref(),
            Arc::clone(&self.clock),
            &dispatch_req,
            &mut brief_fn,
        )
        .await
        .map_err(map_orchestrator_error)?;

        if report.launched == 0 || report.run.state == CandidateRunState::Failed {
            return Err(AssistantError::Unavailable(format!(
                "failed to launch any candidates for {} (run {}, {} failed; run marked failed)",
                report.run.task_id, report.run.run_id, report.failed
            )));
        }

        Ok(report.run)
    }
}

/// Non-blocking, idempotent coordinator driving the main lane, bounded parallel
/// lanes, fast-path command router, disposable session rotation, policy gate,
/// progressive skill loader, bi-temporal memory context, and SSE fanout.
pub struct TurnCoordinator {
    store: WriteStore,
    runner: Arc<dyn AssistantRunner>,
    config: AssistantConfig,
    policy_interceptor: ToolPolicyInterceptor,
    assembler: ContextAssembler,
    skill_loader: Arc<SkillLoader>,
    candidate_dispatcher: RwLock<Option<Arc<dyn CandidateChatDispatcher>>>,
    thread: DeskThread,
    clock: Arc<dyn Clock>,
    main: Mutex<MainLaneState>,
    main_notify: Notify,
    parallel_sem: Arc<Semaphore>,
    parallel_running: AtomicUsize,
    parallel_queued: AtomicUsize,
    parallel_seq: AtomicU64,
    startup_recovered: AtomicBool,
    stream_tx: broadcast::Sender<DeskStreamEvent>,
}

impl TurnCoordinator {
    /// Initializes a [`TurnCoordinator`] against `store` and `runner`, ensuring
    /// the default thread exists and immediately performing crash recovery
    /// (marking any previously in-flight `running`/`steering` inputs `Uncertain`
    /// without ever re-sending them, and resuming any stranded `admitted`/`queued`
    /// inputs in admission order).
    pub async fn start(
        store: WriteStore,
        runner: Arc<dyn AssistantRunner>,
        config: AssistantConfig,
    ) -> Result<Arc<Self>, AssistantError> {
        let policy_interceptor =
            ToolPolicyInterceptor::new(store.clone(), config.passkey_policy_config());
        Self::start_with_policy_and_clock(
            store,
            runner,
            config,
            policy_interceptor,
            Arc::new(SystemClock),
        )
        .await
    }

    pub async fn start_with_policy(
        store: WriteStore,
        runner: Arc<dyn AssistantRunner>,
        config: AssistantConfig,
        policy_interceptor: ToolPolicyInterceptor,
    ) -> Result<Arc<Self>, AssistantError> {
        Self::start_with_policy_and_clock(
            store,
            runner,
            config,
            policy_interceptor,
            Arc::new(SystemClock),
        )
        .await
    }

    pub async fn start_with_clock(
        store: WriteStore,
        runner: Arc<dyn AssistantRunner>,
        config: AssistantConfig,
        clock: Arc<dyn Clock>,
    ) -> Result<Arc<Self>, AssistantError> {
        let policy_interceptor =
            ToolPolicyInterceptor::new(store.clone(), config.passkey_policy_config());
        Self::start_with_policy_and_clock(store, runner, config, policy_interceptor, clock).await
    }

    pub async fn start_with_policy_and_clock(
        store: WriteStore,
        runner: Arc<dyn AssistantRunner>,
        config: AssistantConfig,
        policy_interceptor: ToolPolicyInterceptor,
        clock: Arc<dyn Clock>,
    ) -> Result<Arc<Self>, AssistantError> {
        Self::start_with_policy_clock_and_dispatcher(
            store,
            runner,
            config,
            policy_interceptor,
            clock,
            None,
        )
        .await
    }

    pub async fn start_with_policy_clock_and_dispatcher(
        store: WriteStore,
        runner: Arc<dyn AssistantRunner>,
        mut config: AssistantConfig,
        policy_interceptor: ToolPolicyInterceptor,
        clock: Arc<dyn Clock>,
        candidate_dispatcher: Option<Arc<dyn CandidateChatDispatcher>>,
    ) -> Result<Arc<Self>, AssistantError> {
        config.parallel_lanes = AssistantConfig::clamp_parallel_lanes(config.parallel_lanes);
        let thread = store
            .ensure_default_desk_thread(config.runner, &config.model)
            .await?;
        let (stream_tx, _) = broadcast::channel(BROADCAST_CAPACITY);
        let assembler = ContextAssembler::new(config.context_budget_chars)
            .with_tier2_budget(config.tier2_budget_chars);
        let skill_loader = Arc::new(SkillLoader::from_optional_dir(config.skills_dir.as_deref()));
        let parallel_sem = Arc::new(Semaphore::new(config.parallel_lanes));

        let coord = Arc::new(Self {
            store,
            runner,
            config,
            policy_interceptor,
            assembler,
            skill_loader,
            candidate_dispatcher: RwLock::new(candidate_dispatcher),
            main: Mutex::new(MainLaneState::new(thread.lane_epoch)),
            thread,
            clock,
            main_notify: Notify::new(),
            parallel_sem,
            parallel_running: AtomicUsize::new(0),
            parallel_queued: AtomicUsize::new(0),
            parallel_seq: AtomicU64::new(1),
            startup_recovered: AtomicBool::new(false),
            stream_tx,
        });

        // Hard crash-recovery invariant: mark any prior in-flight inputs Uncertain, NEVER resend;
        // then re-enqueue any stranded admitted/queued inputs in admission order.
        coord.recover_in_flight_on_startup().await?;

        // Spawn background main-lane worker loop.
        let worker = Arc::clone(&coord);
        tokio::spawn(async move {
            worker.main_lane_worker_loop().await;
        });

        Ok(coord)
    }

    pub fn thread(&self) -> &DeskThread {
        &self.thread
    }

    pub fn store(&self) -> &WriteStore {
        &self.store
    }

    pub fn config(&self) -> &AssistantConfig {
        &self.config
    }

    pub fn policy_interceptor(&self) -> &ToolPolicyInterceptor {
        &self.policy_interceptor
    }

    pub fn skill_loader(&self) -> &Arc<SkillLoader> {
        &self.skill_loader
    }

    /// Installs or replaces the multi-candidate launcher used by chat fast-path
    /// commands (`dispatch <task> --candidates N`, `/candidates <task> N`) and
    /// `POST /v1/candidates/dispatch`.
    pub fn set_candidate_dispatcher(&self, dispatcher: Arc<dyn CandidateChatDispatcher>) {
        if let Ok(mut guard) = self.candidate_dispatcher.write() {
            *guard = Some(dispatcher);
        }
    }

    /// Removes any configured multi-candidate launcher so dispatch fails closed.
    pub fn clear_candidate_dispatcher(&self) {
        if let Ok(mut guard) = self.candidate_dispatcher.write() {
            *guard = None;
        }
    }

    /// Dispatches a multi-candidate speculative workflow (`--candidates N`)
    /// from chat or the Desk API and broadcasts a `daemon_notice` stream event.
    /// Fails closed if no launcher is configured or if no candidates were
    /// launched. Never merges or sends anything externally.
    pub async fn dispatch_candidates_from_chat(
        &self,
        req: &ChatCandidateDispatchRequest,
        lane: &str,
        input_id: Option<&str>,
    ) -> Result<CandidateRun, AssistantError> {
        let dispatcher = self
            .candidate_dispatcher
            .read()
            .ok()
            .and_then(|guard| guard.clone())
            .ok_or_else(|| {
                AssistantError::Unavailable(
                    "multi-candidate launcher is not configured on this Desk supervisor"
                        .to_string(),
                )
            })?;
        let run = dispatcher.dispatch_candidates(req).await?;
        let launched_count = run
            .candidates
            .iter()
            .filter(|c| c.state != CandidateState::Failed)
            .count();
        if run.state == CandidateRunState::Failed || launched_count == 0 {
            return Err(AssistantError::Unavailable(format!(
                "failed to launch any candidates for {} (run {}, state={})",
                run.task_id,
                run.run_id,
                run.state.as_str()
            )));
        }
        let message = format!(
            "Started multi-candidate run {} for {} ({}/{} launched, state={}).",
            run.run_id,
            run.task_id,
            launched_count,
            run.candidate_count,
            run.state.as_str()
        );
        if let Ok(ev) = self
            .store
            .append_desk_stream_event(
                &self.thread.thread_id,
                StreamEventKind::DaemonNotice,
                lane,
                req.source_turn_id.as_deref(),
                input_id,
                &json!({
                    "notice_kind": "candidate_run_started",
                    "refresh_candidates": true,
                    "run_id": run.run_id,
                    "task_id": run.task_id,
                    "candidate_count": run.candidate_count,
                    "launched_count": launched_count,
                    "message": message,
                }),
            )
            .await
        {
            let _ = self.stream_tx.send(ev);
        }
        Ok(run)
    }

    /// Routes a coordinator-proposed or host-executed tool call through
    /// [`ToolPolicyInterceptor`], persisting any intercepted external mutation as
    /// a `PendingReview` draft (with secrets redacted) and emitting a
    /// `daemon_notice` stream event for drafts and policy denials.
    ///
    /// Never delivers anything externally.
    pub async fn intercept_tool_call(
        &self,
        spec: &ToolCallSpec,
        lane: &str,
        source_turn_id: Option<&str>,
        input_id: Option<&str>,
        task_id: Option<&str>,
        actor: &str,
    ) -> Result<InterceptedToolCall, AssistantError> {
        let outcome = self
            .policy_interceptor
            .intercept(spec, source_turn_id, task_id, actor)
            .await?;

        match &outcome {
            InterceptedToolCall::DraftCreated {
                draft,
                requires_passkey,
                destructive,
            } => {
                let message = format!(
                    "Created pending draft {} ({}:{} -> {}) awaiting human approval{}",
                    draft.draft_id,
                    draft.connector,
                    draft.action_kind,
                    draft.target_summary,
                    if *requires_passkey {
                        " (passkey required)"
                    } else {
                        ""
                    }
                );
                if let Ok(ev) = self
                    .store
                    .append_desk_stream_event(
                        &self.thread.thread_id,
                        StreamEventKind::DaemonNotice,
                        lane,
                        source_turn_id,
                        input_id,
                        &json!({
                            "notice_kind": "draft_pending_review",
                            "refresh_drafts": true,
                            "draft_id": draft.draft_id,
                            "connector": draft.connector.as_str(),
                            "action_kind": draft.action_kind,
                            "risk_class": draft.risk_class.as_u8(),
                            "revision": draft.revision,
                            "payload_sha256": draft.payload_sha256,
                            "target_summary": draft.target_summary,
                            "requires_passkey": requires_passkey,
                            "destructive": destructive,
                            "message": message,
                        }),
                    )
                    .await
                {
                    let _ = self.stream_tx.send(ev);
                }
            }
            InterceptedToolCall::Denied { risk_class, reason } => {
                let safe_conn = redact_secrets(&spec.connector);
                let safe_tool = redact_secrets(&spec.tool_name);
                let safe_reason = redact_secrets(reason);
                let message = format!(
                    "Policy denied {safe_conn}:{safe_tool} (class {}): {safe_reason}",
                    risk_class.as_u8()
                );
                if let Ok(ev) = self
                    .store
                    .append_desk_stream_event(
                        &self.thread.thread_id,
                        StreamEventKind::DaemonNotice,
                        lane,
                        source_turn_id,
                        input_id,
                        &json!({
                            "notice_kind": "policy_denied",
                            "connector": safe_conn,
                            "tool_name": safe_tool,
                            "risk_class": risk_class.as_u8(),
                            "reason": safe_reason,
                            "message": message,
                        }),
                    )
                    .await
                {
                    let _ = self.stream_tx.send(ev);
                }
            }
            InterceptedToolCall::Allowed { .. } => {}
        }

        Ok(outcome)
    }

    pub fn subscribe_stream(&self) -> broadcast::Receiver<DeskStreamEvent> {
        self.stream_tx.subscribe()
    }

    fn broadcast_events(&self, events: Vec<DeskStreamEvent>) {
        for ev in events {
            let _ = self.stream_tx.send(ev);
        }
    }

    async fn recover_in_flight_on_startup(self: &Arc<Self>) -> Result<(), AssistantError> {
        if self.startup_recovered.swap(true, Ordering::SeqCst) {
            return Ok(());
        }

        // 1. Mark any previously in-flight (`running`/`steering`) inputs Uncertain.
        //    NEVER auto-resend them.
        let (_uncertain, events) = self
            .store
            .mark_in_flight_inputs_uncertain(
                &self.thread.thread_id,
                "coordinator restarted while input was in flight; fate unknown",
            )
            .await?;
        self.broadcast_events(events);

        // 2. Resume any stranded `admitted`/`queued` inputs in admission order so a restart
        //    never drops queued user messages.
        let pending = self
            .store
            .list_desk_inputs_in_states(
                &self.thread.thread_id,
                &[InputState::Admitted, InputState::Queued],
            )
            .await?;

        let mut main_to_enqueue: Vec<DeskInput> = Vec::new();
        let mut parallel_to_spawn: Vec<(DeskInput, String)> = Vec::new();

        for input in pending {
            let is_parallel =
                input.mode == InputMode::Parallel || input.lane.starts_with("parallel-");
            if is_parallel {
                let lane_name = if let Some(suffix) = input
                    .lane
                    .strip_prefix("parallel-")
                    .filter(|s| !s.is_empty())
                {
                    if let Ok(n) = suffix.parse::<u64>() {
                        self.parallel_seq
                            .fetch_max(n.saturating_add(1), Ordering::Relaxed);
                    }
                    input.lane.clone()
                } else {
                    let lane_num = self.parallel_seq.fetch_add(1, Ordering::Relaxed);
                    format!("parallel-{lane_num}")
                };

                let queued = if input.state == InputState::Admitted || input.lane != lane_name {
                    let (q, ev) = self
                        .store
                        .set_desk_input_state(
                            &input.input_id,
                            InputState::Queued,
                            Some(&lane_name),
                            None,
                            None,
                        )
                        .await?;
                    let _ = self.stream_tx.send(ev);
                    q
                } else {
                    input
                };
                parallel_to_spawn.push((queued, lane_name));
            } else {
                let queued = if input.state == InputState::Admitted || input.lane != "main" {
                    let (q, ev) = self
                        .store
                        .set_desk_input_state(
                            &input.input_id,
                            InputState::Queued,
                            Some("main"),
                            None,
                            None,
                        )
                        .await?;
                    let _ = self.stream_tx.send(ev);
                    q
                } else {
                    input
                };
                main_to_enqueue.push(queued);
            }
        }

        if !main_to_enqueue.is_empty() {
            let mut enqueued_any = false;
            {
                let mut main = self.main.lock().await;
                for queued in main_to_enqueue {
                    let already_queued = main
                        .queue
                        .iter()
                        .any(|existing| existing.input_id == queued.input_id);
                    let already_active =
                        main.lane.active_input_id.as_deref() == Some(queued.input_id.as_str());
                    if !already_queued && !already_active {
                        main.queue.push_back(queued);
                        enqueued_any = true;
                    }
                }
            }
            if enqueued_any {
                self.main_notify.notify_one();
            }
        }

        for (queued, lane_name) in parallel_to_spawn {
            self.parallel_queued.fetch_add(1, Ordering::Relaxed);
            let coord = Arc::clone(self);
            tokio::spawn(async move {
                coord.run_parallel_lane(queued, lane_name).await;
            });
        }

        Ok(())
    }

    /// Returns live status for `/desk/status` and `quartermaster-rs desk status`.
    pub async fn status(&self, herdr_connected: bool) -> Result<DeskStatus, AssistantError> {
        let uncertain = self
            .store
            .list_uncertain_desk_inputs(Some(&self.thread.thread_id))
            .await?;
        let main = self.main.lock().await;
        Ok(DeskStatus {
            thread_id: self.thread.thread_id.clone(),
            stream_id: self.thread.stream_id.clone(),
            runner_kind: self.runner.kind(),
            model: self.config.model.clone(),
            supports_steering: self.runner.supports_steering(),
            main_lane_state: main.lane.state,
            main_lane_epoch: main.lane.lane_epoch,
            main_queue_len: main.queue.len(),
            parallel_running: self.parallel_running.load(Ordering::Relaxed),
            parallel_queued: self.parallel_queued.load(Ordering::Relaxed),
            parallel_max: self.config.parallel_lanes,
            uncertain_count: uncertain.len(),
            schema_version: CURRENT_SCHEMA_VERSION,
            herdr_connected,
        })
    }

    /// O(1) transactional admission + non-blocking scheduling onto main lane,
    /// fast-path router, steering, or bounded parallel lane.
    pub async fn admit_message(
        self: &Arc<Self>,
        req: AdmitMessageRequest,
    ) -> Result<AdmitMessageResult, AssistantError> {
        let admitted = self
            .store
            .admit_desk_input(&AdmitDeskInputRequest {
                input_id: req.input_id,
                thread_id: self.thread.thread_id.clone(),
                client_id: req.client_id,
                source: req.source,
                mode: req.mode,
                text_body: req.text,
                reply_to: req.reply_to,
                attachment_ids: req.attachment_ids,
                causation_event_id: req.causation_event_id,
                root_correlation_id: req.root_correlation_id,
                causal_depth: req.causal_depth,
            })
            .await?;

        let stream_seq = admitted.stream_event.as_ref().map(|e| e.seq);
        if let Some(ev) = admitted.stream_event {
            let _ = self.stream_tx.send(ev);
        }
        if admitted.deduped {
            return Ok(AdmitMessageResult {
                input: admitted.input,
                deduped: true,
                fast_path: false,
                steered: false,
                stream_seq,
            });
        }

        self.schedule_admitted_input(admitted.input, stream_seq)
            .await
    }

    async fn schedule_admitted_input(
        self: &Arc<Self>,
        input: DeskInput,
        stream_seq: Option<i64>,
    ) -> Result<AdmitMessageResult, AssistantError> {
        // 1. Parallel lane mode.
        if input.mode == InputMode::Parallel {
            let lane_num = self.parallel_seq.fetch_add(1, Ordering::Relaxed);
            let lane_name = format!("parallel-{lane_num}");
            let (queued, ev) = self
                .store
                .set_desk_input_state(
                    &input.input_id,
                    InputState::Queued,
                    Some(&lane_name),
                    None,
                    None,
                )
                .await?;
            let _ = self.stream_tx.send(ev);

            self.parallel_queued.fetch_add(1, Ordering::Relaxed);
            let coord = Arc::clone(self);
            let queued_clone = queued.clone();
            tokio::spawn(async move {
                coord.run_parallel_lane(queued_clone, lane_name).await;
            });

            return Ok(AdmitMessageResult {
                input: queued,
                deduped: false,
                fast_path: false,
                steered: false,
                stream_seq,
            });
        }

        // 2. Check main lane state for fast-path or steering.
        let mut fast_path_cmd: Option<FastPathCommand> = None;
        let mut try_steer_turn_id: Option<String> = None;
        {
            let main = self.main.lock().await;
            if main.lane.state == TurnLaneState::Idle
                && main.queue.is_empty()
                && input.mode == InputMode::Normal
                && input.source == InputSource::Operator
            {
                fast_path_cmd = FastPathCommand::parse(&input.text_body);
            } else if input.mode == InputMode::Normal
                && input.source == InputSource::Operator
                && main.lane.state.is_steerable()
                && self.runner.supports_steering()
            {
                try_steer_turn_id = main.lane.active_turn_id.clone();
            }
        }

        // 2a. Model-free fast-path execution (zero LLM tokens).
        if let Some(cmd) = fast_path_cmd {
            let coord = Arc::clone(self);
            let inp = input.clone();
            tokio::spawn(async move {
                coord.execute_fast_path(inp, cmd).await;
            });
            return Ok(AdmitMessageResult {
                input,
                deduped: false,
                fast_path: true,
                steered: false,
                stream_seq,
            });
        }

        // 2b. Native mid-turn steering (pi --mode rpc only).
        if let Some(active_turn_id) = try_steer_turn_id {
            if let Ok(true) = self.runner.steer(&input.text_body).await {
                let (steering, ev) = self
                    .store
                    .set_desk_input_state(
                        &input.input_id,
                        InputState::Steering,
                        Some("main"),
                        Some(&active_turn_id),
                        None,
                    )
                    .await?;
                let _ = self.stream_tx.send(ev);
                self.main.lock().await.steered_inputs.push(steering.clone());
                return Ok(AdmitMessageResult {
                    input: steering,
                    deduped: false,
                    fast_path: false,
                    steered: true,
                    stream_seq,
                });
            }
        }

        // 2c. Enqueue onto main FIFO queue.
        let (queued, ev) = self
            .store
            .set_desk_input_state(
                &input.input_id,
                InputState::Queued,
                Some("main"),
                None,
                None,
            )
            .await?;
        let _ = self.stream_tx.send(ev);
        {
            let mut main = self.main.lock().await;
            main.queue.push_back(queued.clone());
        }
        self.main_notify.notify_one();

        Ok(AdmitMessageResult {
            input: queued,
            deduped: false,
            fast_path: false,
            steered: false,
            stream_seq,
        })
    }

    /// Explicitly rotates the main runner session when settled (`Idle` + empty queue).
    /// Returns `AssistantError::Conflict` (HTTP 409) if unsettled.
    pub async fn rotate_now(&self) -> Result<DeskStreamEvent, AssistantError> {
        let now = self.clock.now();
        {
            let main = self.main.lock().await;
            if main.lane.state != TurnLaneState::Idle || !main.queue.is_empty() {
                return Err(AssistantError::Conflict(format!(
                    "cannot rotate while main lane is {} (queue_len={})",
                    main.lane.state,
                    main.queue.len()
                )));
            }
        }

        let _prev_fence = self.runner.rotate().await?;
        {
            let mut main = self.main.lock().await;
            main.session_tokens = 0;
        }
        let ev = self
            .store
            .append_desk_stream_event(
                &self.thread.thread_id,
                StreamEventKind::SessionRotated,
                "main",
                None,
                None,
                &json!({
                    "reason": "operator_requested",
                    "thread_id": self.thread.thread_id,
                    "stream_id": self.thread.stream_id,
                    "rotated_at": qm_core::format_system_time_rfc3339(now),
                }),
            )
            .await?;
        let _ = self.stream_tx.send(ev.clone());
        Ok(ev)
    }

    /// Explicitly reconciles an `Uncertain` input (`ack` or `retry_new_id`).
    /// For `retry_new_id`, schedules the newly minted `retry_input` with its brand-new `input_id`.
    pub async fn reconcile_input(
        self: &Arc<Self>,
        input_id: &str,
        action: ReconcileAction,
        note: &str,
        new_input_id: Option<&str>,
    ) -> Result<ReconcileDeskInputResult, AssistantError> {
        let res = self
            .store
            .reconcile_uncertain_input(input_id, action, note, new_input_id)
            .await?;
        self.broadcast_events(res.stream_events.clone());

        if let Some(retry) = &res.retry_input {
            let _ = self.schedule_admitted_input(retry.clone(), None).await?;
        }
        Ok(res)
    }

    async fn execute_fast_path(self: Arc<Self>, input: DeskInput, cmd: FastPathCommand) {
        let started = match self
            .store
            .start_desk_turn(&StartDeskTurnRequest {
                thread_id: self.thread.thread_id.clone(),
                input_id: input.input_id.clone(),
                lane: "main".to_string(),
                runner_kind: RunnerKind::FastPath,
                model: "fast_path".to_string(),
                runner_session_id: String::new(),
                causation_event_id: input.causation_event_id.clone(),
                root_correlation_id: input.root_correlation_id.clone(),
                causal_depth: input.causal_depth,
            })
            .await
        {
            Ok(s) => s,
            Err(_) => return,
        };
        self.broadcast_events(started.stream_events);

        let reply = match cmd {
            FastPathCommand::Status => match self.status(false).await {
                Ok(st) => format!(
                    "Desk status: runner={} model={} lane={} epoch={} queue={} parallel={}/{} uncertain={}",
                    st.runner_kind,
                    st.model,
                    st.main_lane_state,
                    st.main_lane_epoch,
                    st.main_queue_len,
                    st.parallel_running,
                    st.parallel_max,
                    st.uncertain_count
                ),
                Err(e) => format!("Failed to read status: {e}"),
            },
            FastPathCommand::Ack { ids } => {
                let mut results = Vec::new();
                for id in ids {
                    match self
                        .store
                        .reconcile_uncertain_input(&id, ReconcileAction::Ack, "fast_path_ack", None)
                        .await
                    {
                        Ok(r) => {
                            self.broadcast_events(r.stream_events);
                            results.push(format!("{id}: reconciled"));
                        }
                        Err(e) => results.push(format!("{id}: {e}")),
                    }
                }
                results.join("\n")
            }
            FastPathCommand::Answer { target_id, answer } => {
                match self
                    .store
                    .answer_decision(&AnswerDecisionInput {
                        decision_id: target_id.clone(),
                        answer: answer.clone(),
                        actor: "operator".to_string(),
                        via: "desk_fast_path".to_string(),
                        now: Some(self.clock.now()),
                    })
                    .await
                {
                    Ok(dec) => format!("Answered decision {}: {}", dec.id, dec.answer),
                    Err(e) => format!("Failed to answer {target_id}: {e}"),
                }
            }
            FastPathCommand::WatchList => match self
                .store
                .list_watches(&WatchListFilter {
                    include_terminal: false,
                    limit: 50,
                    ..Default::default()
                })
                .await
            {
                Ok(watches) if watches.is_empty() => "No active watches.".to_string(),
                Ok(watches) => {
                    let mut lines = Vec::with_capacity(watches.len() + 1);
                    lines.push(format!("Active watches ({}):", watches.len()));
                    for w in watches {
                        let exp = w
                            .expires_at
                            .as_deref()
                            .map(|e| format!(" ttl={e}"))
                            .unwrap_or_default();
                        lines.push(format!(
                            "- {} [{} / {}] triggers={} next={}{} — {}",
                            w.watch_id,
                            w.state,
                            w.probe_kind,
                            w.trigger_count,
                            w.next_check_at,
                            exp,
                            w.label
                        ));
                    }
                    lines.join("\n")
                }
                Err(e) => format!("Failed to list active watches: {e}"),
            },
            FastPathCommand::Approve { draft_id } => {
                format!(
                    "Refused fast-path approve for {draft_id}: elevated approval gate is required (approve in the Approvals view or via `quartermaster-rs draft approve`)."
                )
            }
            FastPathCommand::Reject { draft_id, reason } => {
                let effective_reason = if reason.trim().is_empty() {
                    "rejected via desk_fast_path".to_string()
                } else {
                    format!("{} (via desk_fast_path)", reason.trim())
                };
                match self
                    .store
                    .reject_draft(&draft_id, "operator", &effective_reason)
                    .await
                {
                    Ok(draft) => {
                        if let Ok(ev) = self
                            .store
                            .append_desk_stream_event(
                                &self.thread.thread_id,
                                StreamEventKind::DaemonNotice,
                                "main",
                                Some(&started.turn.turn_id),
                                Some(&input.input_id),
                                &json!({
                                    "notice_kind": "draft_rejected",
                                    "refresh_drafts": true,
                                    "draft_id": draft.draft_id,
                                    "connector": draft.connector.as_str(),
                                    "action_kind": draft.action_kind,
                                    "reason": draft.error_detail,
                                    "message": format!(
                                        "Rejected draft {} ({}:{}) via desk_fast_path.",
                                        draft.draft_id, draft.connector, draft.action_kind
                                    ),
                                }),
                            )
                            .await
                        {
                            let _ = self.stream_tx.send(ev);
                        }
                        format!(
                            "Rejected draft {} ({}:{}).",
                            draft.draft_id, draft.connector, draft.action_kind
                        )
                    }
                    Err(e) => format!("Failed to reject draft {draft_id}: {e}"),
                }
            }
            FastPathCommand::Close { task_id, .. } => {
                format!(
                    "Refused fast-path close for {task_id}: operator close/attest requires explicit confirmation."
                )
            }
            FastPathCommand::DispatchCandidates {
                task_id,
                count,
                agents,
                models,
            } => {
                let req = ChatCandidateDispatchRequest {
                    task_id: task_id.clone(),
                    candidate_count: count,
                    candidate_agents: agents,
                    candidate_models: models,
                    actor: "operator".to_string(),
                    source_turn_id: Some(started.turn.turn_id.clone()),
                };
                match self
                    .dispatch_candidates_from_chat(&req, "main", Some(&input.input_id))
                    .await
                {
                    Ok(run) => {
                        let launched = run
                            .candidates
                            .iter()
                            .filter(|c| c.state != CandidateState::Failed)
                            .count();
                        let failed = run
                            .candidates
                            .iter()
                            .filter(|c| c.state == CandidateState::Failed)
                            .count();
                        let mut lines = vec![format!(
                            "Dispatched multi-candidate run {} for {} ({} launched, {} failed, state={}):",
                            run.run_id,
                            run.task_id,
                            launched,
                            failed,
                            run.state.as_str()
                        )];
                        for c in &run.candidates {
                            let model = c.model.as_deref().unwrap_or("default");
                            lines.push(format!(
                                "- c{} {} [{}] {}/{} branch={} pane={} worktree={}",
                                c.candidate_index,
                                c.candidate_id,
                                c.state.as_str(),
                                c.agent_kind,
                                model,
                                c.branch,
                                c.pane_id,
                                c.worktree_path
                            ));
                        }
                        lines.join("\n")
                    }
                    Err(e) => format!("Failed to dispatch candidates for {task_id}: {e}"),
                }
            }
        };

        if let Ok(done) = self
            .store
            .complete_desk_turn(&CompleteDeskTurnRequest {
                turn_id: started.turn.turn_id,
                input_id: input.input_id,
                assistant_text: reply,
                tool_summary: json!([]),
                input_tokens: 0,
                output_tokens: 0,
                runner_session_id: None,
                is_parallel: false,
            })
            .await
        {
            self.broadcast_events(done.stream_events);
        }
    }

    async fn main_lane_worker_loop(self: Arc<Self>) {
        loop {
            let next_input = {
                let mut main = self.main.lock().await;
                if main.lane.state == TurnLaneState::Idle {
                    main.queue.pop_front()
                } else {
                    None
                }
            };

            let Some(input) = next_input else {
                self.main_notify.notified().await;
                continue;
            };

            self.execute_main_turn(input).await;
        }
    }

    async fn execute_main_turn(&self, input: DeskInput) {
        let now = self.clock.now();

        // 1. Persist turn binding and `started_at` BEFORE dispatching prompt to runner!
        let session_info = self.runner.session_info().await;
        let started = match self
            .store
            .start_desk_turn(&StartDeskTurnRequest {
                thread_id: self.thread.thread_id.clone(),
                input_id: input.input_id.clone(),
                lane: "main".to_string(),
                runner_kind: self.runner.kind(),
                model: self.config.model.clone(),
                runner_session_id: session_info.session_id.unwrap_or_default(),
                causation_event_id: input.causation_event_id.clone(),
                root_correlation_id: input.root_correlation_id.clone(),
                causal_depth: input.causal_depth,
            })
            .await
        {
            Ok(s) => s,
            Err(_) => return,
        };
        let turn_id = started.turn.turn_id.clone();
        self.broadcast_events(started.stream_events);

        // Advance pure lane FSM: Idle -> AssemblingContext.
        {
            let mut main = self.main.lock().await;
            if let Ok(tr) = transition_turn_lane(
                &main.lane,
                TurnLaneCommand::BeginAssemble {
                    turn_id: turn_id.clone(),
                    input_id: input.input_id.clone(),
                },
                now,
            ) {
                main.lane = tr.lane;
            }
        }

        // 2. Assemble context (including draining pending parallel fold-backs into `[quartermaster.desk-lanes]`).
        let ctx = self.build_context(&input, true).await;

        // Advance lane FSM: AssemblingContext -> Streaming.
        let pre_fence = self.runner.session_info().await.fence;
        let _ = self
            .store
            .update_desk_turn_state(&turn_id, TurnState::Streaming, None)
            .await;
        {
            let mut main = self.main.lock().await;
            if let Ok(tr) = transition_turn_lane(
                &main.lane,
                TurnLaneCommand::BeginStreaming {
                    runner_fence: pre_fence,
                },
                self.clock.now(),
            ) {
                main.lane = tr.lane;
            }
        }

        // 3. Dispatch turn to runner and stream deltas live into Postgres + broadcast channel.
        let (ev_tx, mut ev_rx) = mpsc::unbounded_channel::<RunnerEvent>();
        let store_clone = self.store.clone();
        let stream_tx = self.stream_tx.clone();
        let thread_id = self.thread.thread_id.clone();
        let turn_id_for_stream = turn_id.clone();
        let input_id_for_stream = input.input_id.clone();
        let stream_pump = tokio::spawn(async move {
            let mut flagged_tools: Vec<Value> = Vec::new();
            while let Some(ev) = ev_rx.recv().await {
                match ev {
                    RunnerEvent::ThinkingDelta(delta) => {
                        if let Ok(se) = store_clone
                            .append_desk_stream_event(
                                &thread_id,
                                StreamEventKind::AssistantThinkingDelta,
                                "main",
                                Some(&turn_id_for_stream),
                                Some(&input_id_for_stream),
                                &json!({ "delta": delta }),
                            )
                            .await
                        {
                            let _ = stream_tx.send(se);
                        }
                    }
                    RunnerEvent::TextDelta(delta) => {
                        if let Ok(se) = store_clone
                            .append_desk_stream_event(
                                &thread_id,
                                StreamEventKind::AssistantTextDelta,
                                "main",
                                Some(&turn_id_for_stream),
                                Some(&input_id_for_stream),
                                &json!({ "delta": delta }),
                            )
                            .await
                        {
                            let _ = stream_tx.send(se);
                        }
                    }
                    RunnerEvent::ToolStart { tool_name, summary } => {
                        let safe_tool = redact_secrets(&tool_name);
                        let safe_summary = redact_secrets(&summary);
                        if let Ok(se) = store_clone
                            .append_desk_stream_event(
                                &thread_id,
                                StreamEventKind::ToolStart,
                                "main",
                                Some(&turn_id_for_stream),
                                Some(&input_id_for_stream),
                                &json!({ "tool_name": safe_tool, "summary": safe_summary }),
                            )
                            .await
                        {
                            let _ = stream_tx.send(se);
                        }
                        if let Some(flag) =
                            detect_observed_external_write_tool(&tool_name, &summary)
                        {
                            let notice = json!({
                                "notice_kind": "observed_external_write_tool",
                                "severity": flag.severity,
                                "connector": flag.connector,
                                "tool_name": safe_tool,
                                "reason": flag.reason,
                                "message": format!(
                                    "Policy warning: runner invoked restricted/external-write tool `{safe_tool}` ({}). Outgoing writes must use quartermaster-draft proposals.",
                                    flag.reason
                                ),
                            });
                            if let Ok(se) = store_clone
                                .append_desk_stream_event(
                                    &thread_id,
                                    StreamEventKind::DaemonNotice,
                                    "main",
                                    Some(&turn_id_for_stream),
                                    Some(&input_id_for_stream),
                                    &notice,
                                )
                                .await
                            {
                                let _ = stream_tx.send(se);
                            }
                            flagged_tools.push(notice);
                        }
                    }
                    RunnerEvent::ToolEnd {
                        tool_name,
                        ok,
                        summary,
                    } => {
                        let safe_tool = redact_secrets(&tool_name);
                        let safe_summary = redact_secrets(&summary);
                        if let Ok(se) = store_clone
                            .append_desk_stream_event(
                                &thread_id,
                                StreamEventKind::ToolEnd,
                                "main",
                                Some(&turn_id_for_stream),
                                Some(&input_id_for_stream),
                                &json!({ "tool_name": safe_tool, "ok": ok, "summary": safe_summary }),
                            )
                            .await
                        {
                            let _ = stream_tx.send(se);
                        }
                    }
                    RunnerEvent::SessionStarted { .. }
                    | RunnerEvent::TurnFinished { .. }
                    | RunnerEvent::Notice(_) => {}
                }
            }
            flagged_tools
        });

        let turn_res = self
            .runner
            .run_turn(
                RunnerTurnRequest {
                    turn_id: turn_id.clone(),
                    input_id: input.input_id.clone(),
                    lane: "main".to_string(),
                    system_prompt: ctx.system_prompt,
                    user_prompt: ctx.user_prompt,
                    model: self.config.model.clone(),
                },
                ev_tx,
            )
            .await;

        // Wait for all streamed delta events to flush before emitting TurnEnd/Uncertain!
        let mut observed_flags = stream_pump.await.unwrap_or_default();

        match turn_res {
            Ok(outcome) => {
                // Reclaim any undelivered steering inputs via clear_queue so none are dropped.
                let reclaimed_texts = self.runner.clear_queue().await.unwrap_or_default();
                let steered_pending: Vec<DeskInput> = {
                    let mut main = self.main.lock().await;
                    std::mem::take(&mut main.steered_inputs)
                };
                let mut steered_delivered_untrusted = false;
                for steered in steered_pending {
                    if reclaimed_texts.iter().any(|t| t == &steered.text_body) {
                        if let Ok((requeued, ev)) = self
                            .store
                            .set_desk_input_state(
                                &steered.input_id,
                                InputState::Queued,
                                Some("main"),
                                None,
                                None,
                            )
                            .await
                        {
                            let _ = self.stream_tx.send(ev);
                            self.main.lock().await.queue.push_front(requeued);
                        }
                    } else {
                        if input_is_external_untrusted(&steered) {
                            steered_delivered_untrusted = true;
                        }
                        if let Ok((_done, ev)) = self
                            .store
                            .set_desk_input_state(
                                &steered.input_id,
                                InputState::Completed,
                                Some("main"),
                                Some(&turn_id),
                                None,
                            )
                            .await
                        {
                            let _ = self.stream_tx.send(ev);
                        }
                    }
                }

                // Flag any external-write tool records returned in `outcome.tools` that were
                // not already flagged via streaming ToolStart events.
                self.flag_unseen_outcome_tools(
                    &turn_id,
                    &input.input_id,
                    "main",
                    &outcome.tools,
                    &mut observed_flags,
                )
                .await;

                // Intercept coordinator-proposed ```quartermaster-draft blocks through
                // ToolPolicyInterceptor BEFORE emitting TurnEnd so newly created
                // PendingReview drafts are immediately durable and visible in snapshot/API.
                self.process_turn_draft_proposals(
                    &turn_id,
                    &input.input_id,
                    "main",
                    &outcome.assistant_text,
                )
                .await;

                // Persist any coordinator-proposed ```quartermaster-memory blocks strictly
                // as `pending` proposals in `qm.memory_proposals` (never active directly).
                // Force `source_untrusted = true` when the turn's input came from automated
                // or untrusted external ingress.
                let force_untrusted =
                    input_is_external_untrusted(&input) || steered_delivered_untrusted;
                self.process_turn_memory_proposals(
                    &turn_id,
                    &input.input_id,
                    "main",
                    &outcome.assistant_text,
                    force_untrusted,
                )
                .await;

                let tool_summary = build_tool_summary_json(&outcome.tools, &observed_flags);
                if let Ok(done) = self
                    .store
                    .complete_desk_turn(&CompleteDeskTurnRequest {
                        turn_id: turn_id.clone(),
                        input_id: input.input_id.clone(),
                        assistant_text: outcome.assistant_text,
                        tool_summary,
                        input_tokens: outcome.input_tokens,
                        output_tokens: outcome.output_tokens,
                        runner_session_id: outcome.session_id,
                        is_parallel: false,
                    })
                    .await
                {
                    self.broadcast_events(done.stream_events);
                }

                // Settling -> (optional Rotating) -> Idle.
                let should_rotate = {
                    let mut main = self.main.lock().await;
                    main.session_tokens = main
                        .session_tokens
                        .saturating_add(outcome.input_tokens.max(0) as u64)
                        .saturating_add(outcome.output_tokens.max(0) as u64);
                    if let Ok(tr) = transition_turn_lane(
                        &main.lane,
                        TurnLaneCommand::BeginSettling,
                        self.clock.now(),
                    ) {
                        main.lane = tr.lane;
                    }
                    let queue_empty = main.queue.is_empty();
                    let want_rotate = queue_empty
                        && (self.config.disposable_sessions
                            || main.session_tokens >= self.config.rotate_threshold_tokens);
                    if want_rotate {
                        if let Ok(tr) = transition_turn_lane(
                            &main.lane,
                            TurnLaneCommand::BeginRotating { queue_empty: true },
                            self.clock.now(),
                        ) {
                            main.lane = tr.lane;
                        }
                    } else if let Ok(tr) = transition_turn_lane(
                        &main.lane,
                        TurnLaneCommand::FinishSettling,
                        self.clock.now(),
                    ) {
                        main.lane = tr.lane;
                    }
                    want_rotate
                };

                if should_rotate {
                    let _ = self.runner.rotate().await;
                    {
                        let mut main = self.main.lock().await;
                        main.session_tokens = 0;
                        if let Ok(tr) = transition_turn_lane(
                            &main.lane,
                            TurnLaneCommand::FinishRotating,
                            self.clock.now(),
                        ) {
                            main.lane = tr.lane;
                        }
                    }
                    if let Ok(ev) = self
                        .store
                        .append_desk_stream_event(
                            &self.thread.thread_id,
                            StreamEventKind::SessionRotated,
                            "main",
                            Some(&turn_id),
                            None,
                            &json!({
                                "reason": "disposable_between_turn",
                                "thread_id": self.thread.thread_id,
                                "stream_id": self.thread.stream_id,
                            }),
                        )
                        .await
                    {
                        let _ = self.stream_tx.send(ev);
                    }
                }
            }
            Err(err) => {
                // Runner crash / disconnect / error -> mark input & turn Uncertain, NEVER resend!
                let (reason, exited_fence): (String, Option<RunnerProcessFence>) = match &err {
                    RunnerError::Crashed {
                        reason,
                        exited_fence,
                    } => (reason.clone(), *exited_fence),
                    other => (other.to_string(), None),
                };

                let _ = self
                    .store
                    .update_desk_turn_state(&turn_id, TurnState::Uncertain, None)
                    .await;
                if let Ok((_unc, ev)) = self
                    .store
                    .set_desk_input_state(
                        &input.input_id,
                        InputState::Uncertain,
                        Some("main"),
                        Some(&turn_id),
                        Some(&reason),
                    )
                    .await
                {
                    let _ = self.stream_tx.send(ev);
                }

                // Also mark any in-flight steered inputs Uncertain (never resend).
                let steered_pending: Vec<DeskInput> = {
                    let mut main = self.main.lock().await;
                    std::mem::take(&mut main.steered_inputs)
                };
                for steered in steered_pending {
                    if let Ok((_unc, ev)) = self
                        .store
                        .set_desk_input_state(
                            &steered.input_id,
                            InputState::Uncertain,
                            Some("main"),
                            Some(&turn_id),
                            Some(&reason),
                        )
                        .await
                    {
                        let _ = self.stream_tx.send(ev);
                    }
                }

                // Ensure runner child has exited before recovering lane back to Idle.
                let confirmed_fence = match exited_fence {
                    Some(f) => Some(f),
                    None => self.runner.rotate().await.ok().flatten(),
                };
                let mut main = self.main.lock().await;
                if let Ok(tr) = transition_turn_lane(
                    &main.lane,
                    TurnLaneCommand::MarkUncertain { reason },
                    self.clock.now(),
                ) {
                    main.lane = tr.lane;
                }
                let fence_to_use = confirmed_fence.or(main.lane.runner_fence);
                if let Ok(tr) = transition_turn_lane(
                    &main.lane,
                    TurnLaneCommand::RecoverToIdle {
                        exited_fence: fence_to_use,
                    },
                    self.clock.now(),
                ) {
                    main.lane = tr.lane;
                }
            }
        }

        // Wake worker loop if another item is waiting in the FIFO queue.
        if !self.main.lock().await.queue.is_empty() {
            self.main_notify.notify_one();
        }
    }

    async fn run_parallel_lane(self: Arc<Self>, input: DeskInput, lane_name: String) {
        let Ok(_permit) = self.parallel_sem.acquire().await else {
            self.parallel_queued.fetch_sub(1, Ordering::Relaxed);
            return;
        };
        self.parallel_queued.fetch_sub(1, Ordering::Relaxed);
        self.parallel_running.fetch_add(1, Ordering::Relaxed);

        let result = async {
            let ephemeral = self.runner.spawn_ephemeral().await?;
            let started = self
                .store
                .start_desk_turn(&StartDeskTurnRequest {
                    thread_id: self.thread.thread_id.clone(),
                    input_id: input.input_id.clone(),
                    lane: lane_name.clone(),
                    runner_kind: ephemeral.kind(),
                    model: self.config.model.clone(),
                    runner_session_id: String::new(),
                    causation_event_id: input.causation_event_id.clone(),
                    root_correlation_id: input.root_correlation_id.clone(),
                    causal_depth: input.causal_depth,
                })
                .await?;
            self.broadcast_events(started.stream_events);

            let ctx = self.build_context(&input, false).await;
            let (ev_tx, mut ev_rx) = mpsc::unbounded_channel::<RunnerEvent>();
            let store_clone = self.store.clone();
            let stream_tx = self.stream_tx.clone();
            let thread_id = self.thread.thread_id.clone();
            let lane_clone = lane_name.clone();
            let turn_id = started.turn.turn_id.clone();
            let input_id = input.input_id.clone();
            let pump = tokio::spawn(async move {
                let mut flagged_tools: Vec<Value> = Vec::new();
                while let Some(ev) = ev_rx.recv().await {
                    match ev {
                        RunnerEvent::TextDelta(delta) => {
                            if let Ok(se) = store_clone
                                .append_desk_stream_event(
                                    &thread_id,
                                    StreamEventKind::AssistantTextDelta,
                                    &lane_clone,
                                    Some(&turn_id),
                                    Some(&input_id),
                                    &json!({ "delta": delta }),
                                )
                                .await
                            {
                                let _ = stream_tx.send(se);
                            }
                        }
                        RunnerEvent::ToolStart { tool_name, summary } => {
                            let safe_tool = redact_secrets(&tool_name);
                            let safe_summary = redact_secrets(&summary);
                            if let Ok(se) = store_clone
                                .append_desk_stream_event(
                                    &thread_id,
                                    StreamEventKind::ToolStart,
                                    &lane_clone,
                                    Some(&turn_id),
                                    Some(&input_id),
                                    &json!({ "tool_name": safe_tool, "summary": safe_summary }),
                                )
                                .await
                            {
                                let _ = stream_tx.send(se);
                            }
                            if let Some(flag) =
                                detect_observed_external_write_tool(&tool_name, &summary)
                            {
                                let notice = json!({
                                    "notice_kind": "observed_external_write_tool",
                                    "severity": flag.severity,
                                    "connector": flag.connector,
                                    "tool_name": safe_tool,
                                    "reason": flag.reason,
                                    "message": format!(
                                        "Policy warning: runner invoked restricted/external-write tool `{safe_tool}` ({}). Outgoing writes must use quartermaster-draft proposals.",
                                        flag.reason
                                    ),
                                });
                                if let Ok(se) = store_clone
                                    .append_desk_stream_event(
                                        &thread_id,
                                        StreamEventKind::DaemonNotice,
                                        &lane_clone,
                                        Some(&turn_id),
                                        Some(&input_id),
                                        &notice,
                                    )
                                    .await
                                {
                                    let _ = stream_tx.send(se);
                                }
                                flagged_tools.push(notice);
                            }
                        }
                        RunnerEvent::ToolEnd {
                            tool_name,
                            ok,
                            summary,
                        } => {
                            let safe_tool = redact_secrets(&tool_name);
                            let safe_summary = redact_secrets(&summary);
                            if let Ok(se) = store_clone
                                .append_desk_stream_event(
                                    &thread_id,
                                    StreamEventKind::ToolEnd,
                                    &lane_clone,
                                    Some(&turn_id),
                                    Some(&input_id),
                                    &json!({ "tool_name": safe_tool, "ok": ok, "summary": safe_summary }),
                                )
                                .await
                            {
                                let _ = stream_tx.send(se);
                            }
                        }
                        _ => {}
                    }
                }
                flagged_tools
            });

            let turn_res = ephemeral
                .run_turn(
                    RunnerTurnRequest {
                        turn_id: started.turn.turn_id.clone(),
                        input_id: input.input_id.clone(),
                        lane: lane_name.clone(),
                        system_prompt: ctx.system_prompt,
                        user_prompt: ctx.user_prompt,
                        model: self.config.model.clone(),
                    },
                    ev_tx,
                )
                .await;
            let mut observed_flags = pump.await.unwrap_or_default();

            match turn_res {
                Ok(outcome) => {
                    self.flag_unseen_outcome_tools(
                        &started.turn.turn_id,
                        &input.input_id,
                        &lane_name,
                        &outcome.tools,
                        &mut observed_flags,
                    )
                    .await;

                    self.process_turn_draft_proposals(
                        &started.turn.turn_id,
                        &input.input_id,
                        &lane_name,
                        &outcome.assistant_text,
                    )
                    .await;

                    self.process_turn_memory_proposals(
                        &started.turn.turn_id,
                        &input.input_id,
                        &lane_name,
                        &outcome.assistant_text,
                        input_is_external_untrusted(&input),
                    )
                    .await;

                    let tool_summary = build_tool_summary_json(&outcome.tools, &observed_flags);
                    let done = self
                        .store
                        .complete_desk_turn(&CompleteDeskTurnRequest {
                            turn_id: started.turn.turn_id,
                            input_id: input.input_id.clone(),
                            assistant_text: outcome.assistant_text,
                            tool_summary,
                            input_tokens: outcome.input_tokens,
                            output_tokens: outcome.output_tokens,
                            runner_session_id: outcome.session_id,
                            is_parallel: true,
                        })
                        .await?;
                    self.broadcast_events(done.stream_events);
                }
                Err(err) => {
                    let reason = err.to_string();
                    let _ = self
                        .store
                        .update_desk_turn_state(&started.turn.turn_id, TurnState::Uncertain, None)
                        .await;
                    if let Ok((_unc, ev)) = self
                        .store
                        .set_desk_input_state(
                            &input.input_id,
                            InputState::Uncertain,
                            Some(&lane_name),
                            Some(&started.turn.turn_id),
                            Some(&reason),
                        )
                        .await
                    {
                        let _ = self.stream_tx.send(ev);
                    }
                }
            }
            Ok::<(), AssistantError>(())
        }
        .await;

        let _ = result;
        self.parallel_running.fetch_sub(1, Ordering::Relaxed);
    }

    async fn build_context(
        &self,
        input: &DeskInput,
        drain_foldbacks: bool,
    ) -> crate::context::AssembledContext {
        let carry = self
            .store
            .get_desk_carry(&self.thread.thread_id)
            .await
            .unwrap_or_default();
        let foldbacks = if drain_foldbacks {
            self.store
                .drain_desk_foldbacks(&self.thread.thread_id)
                .await
                .unwrap_or_default()
        } else {
            carry.pending_foldbacks.clone()
        };

        let (ready_tasks, active_repos) = match self.store.load_task_dag_at(self.clock.now()).await
        {
            Ok(dag) => {
                let ranked = dag.ready_ranked(None);
                let mut repos = Vec::new();
                for t in ranked.iter().take(6) {
                    if let Some(node) = dag.node(&t.task_id) {
                        if let Some(r) = node.repo.as_deref().filter(|s| !s.is_empty()) {
                            repos.push(r.to_string());
                        }
                    }
                }
                (ranked, repos)
            }
            Err(_) => (Vec::new(), Vec::new()),
        };

        let all_decisions = self
            .store
            .list_decisions(true, None, 32)
            .await
            .unwrap_or_default();
        let mut open_decisions = Vec::new();
        let mut settled_decisions = Vec::new();
        for d in all_decisions {
            if d.state.as_str() == "open" {
                open_decisions.push(qm_core::OpenDecision {
                    id: d.id,
                    kind: d.kind,
                    task_id: d.task_id,
                    task_status: d.task_status,
                    subject: d.subject,
                    class: d.class,
                    question: d.question,
                    opened_at: d.opened_at,
                });
            } else if let Some(resolved_at) = d.resolved_at {
                settled_decisions.push(SettledDecisionSummary {
                    id: d.id,
                    subject: d.subject,
                    answer: d.answer,
                    resolved_at,
                });
            }
        }

        let now = self.clock.now();

        // Tier 0 pinned active preferences (sorted deterministically for byte-identical Tier 0).
        let pinned_memories = self
            .store
            .list_pinned_memory_nodes(Some(now), 24)
            .await
            .unwrap_or_default();

        // Tier 1 pending memory proposals for `[quartermaster.desk-settled]`.
        let pending_memory_proposals = self
            .store
            .list_memory_proposals(Some(MemoryProposalState::Pending), 16)
            .await
            .unwrap_or_default();

        // Tier 2 hybrid memory + 2-hop graph retrieval over active bi-temporal nodes.
        let active_task_ids: Vec<String> = ready_tasks
            .iter()
            .take(6)
            .map(|t| t.task_id.clone())
            .collect();
        let seed_entities =
            extract_seed_entities(&input.text_body, &active_task_ids, &active_repos);
        let memory_hits = self
            .store
            .search_memory(&MemorySearchRequest {
                query: input.text_body.clone(),
                seed_entities,
                limit: DEFAULT_MEMORY_SEARCH_LIMIT,
                include_superseded: false,
                as_of: Some(now),
            })
            .await
            .map(|r| r.hits)
            .unwrap_or_default();

        // Tier 2 progressive skill frontmatter catalog (read-only, tolerates missing dir).
        let skill_catalog = self.skill_loader.list_catalog();

        self.assembler.assemble(&ContextInputs {
            carry,
            foldbacks,
            settled_decisions,
            pending_memory_proposals,
            ready_tasks,
            open_decisions,
            pinned_memories,
            memory_hits,
            skill_catalog,
            user_message: input.text_body.clone(),
            reply_to_excerpt: input.reply_to.as_ref().map(|r| r.excerpt.clone()),
        })
    }

    async fn process_turn_memory_proposals(
        &self,
        turn_id: &str,
        input_id: &str,
        lane: &str,
        assistant_text: &str,
        force_untrusted: bool,
    ) {
        let parsed = parse_memory_proposals(assistant_text);
        for bad in parsed.malformed {
            if let Ok(ev) = self
                .store
                .append_desk_stream_event(
                    &self.thread.thread_id,
                    StreamEventKind::DaemonNotice,
                    lane,
                    Some(turn_id),
                    Some(input_id),
                    &json!({
                        "notice_kind": "malformed_memory_proposal",
                        "block_index": bad.block_index,
                        "error": bad.error,
                        "snippet": bad.snippet,
                        "message": format!("Ignored malformed quartermaster-memory block #{}: {}", bad.block_index, bad.error),
                    }),
                )
                .await
            {
                let _ = self.stream_tx.send(ev);
            }
        }

        for prop in parsed.proposals {
            let Ok(kind) = MemoryNodeKind::parse(&prop.kind) else {
                continue;
            };
            let safe_summary = redact_secrets(&prop.summary);
            let safe_body = redact_secrets(&prop.body);
            let source_untrusted = prop.source_untrusted || force_untrusted;
            if let Ok(created) = self
                .store
                .create_memory_proposal(&CreateMemoryProposalInput {
                    kind,
                    canonical_key: prop.canonical_key.clone(),
                    summary: safe_summary,
                    body: safe_body,
                    edges: prop.edges.clone(),
                    supersedes_id: prop.supersedes_id.clone(),
                    source_turn_id: Some(turn_id.to_string()),
                    source_untrusted,
                    actor: "assistant_coordinator".to_string(),
                    now: Some(self.clock.now()),
                })
                .await
            {
                if let Ok(ev) = self
                    .store
                    .append_desk_stream_event(
                        &self.thread.thread_id,
                        StreamEventKind::DaemonNotice,
                        lane,
                        Some(turn_id),
                        Some(input_id),
                        &json!({
                            "notice_kind": "memory_proposal_created",
                            "refresh_memory": true,
                            "proposal_id": created.proposal_id,
                            "kind": created.kind.as_str(),
                            "canonical_key": created.canonical_key,
                            "summary": created.summary,
                            "message": format!(
                                "Proposed memory {} [{}]: {} (awaiting operator approval).",
                                created.proposal_id, created.kind, created.summary
                            ),
                        }),
                    )
                    .await
                {
                    let _ = self.stream_tx.send(ev);
                }
            }
        }
    }

    async fn process_turn_draft_proposals(
        &self,
        turn_id: &str,
        input_id: &str,
        lane: &str,
        assistant_text: &str,
    ) {
        let parsed = parse_draft_proposals(assistant_text);

        for bad in parsed.malformed {
            let message = format!(
                "Ignored malformed quartermaster-draft block #{}: {}",
                bad.block_index, bad.error
            );
            if let Ok(ev) = self
                .store
                .append_desk_stream_event(
                    &self.thread.thread_id,
                    StreamEventKind::DaemonNotice,
                    lane,
                    Some(turn_id),
                    Some(input_id),
                    &json!({
                        "notice_kind": "malformed_draft_proposal",
                        "block_index": bad.block_index,
                        "error": bad.error,
                        "snippet": bad.snippet,
                        "message": message,
                    }),
                )
                .await
            {
                let _ = self.stream_tx.send(ev);
            }
        }

        for proposal in parsed.proposals {
            let spec = proposal.to_tool_call_spec();
            if let Err(err) = self
                .intercept_tool_call(
                    &spec,
                    lane,
                    Some(turn_id),
                    Some(input_id),
                    proposal.task_id.as_deref(),
                    "assistant_coordinator",
                )
                .await
            {
                let safe_err = redact_secrets(&err.to_string());
                if let Ok(ev) = self
                    .store
                    .append_desk_stream_event(
                        &self.thread.thread_id,
                        StreamEventKind::DaemonNotice,
                        lane,
                        Some(turn_id),
                        Some(input_id),
                        &json!({
                            "notice_kind": "draft_proposal_error",
                            "connector": redact_secrets(&spec.connector),
                            "tool_name": redact_secrets(&spec.tool_name),
                            "error": safe_err,
                            "message": format!(
                                "Failed to record draft proposal for {}:{}: {safe_err}",
                                redact_secrets(&spec.connector),
                                redact_secrets(&spec.tool_name)
                            ),
                        }),
                    )
                    .await
                {
                    let _ = self.stream_tx.send(ev);
                }
            }
        }
    }

    async fn flag_unseen_outcome_tools(
        &self,
        turn_id: &str,
        input_id: &str,
        lane: &str,
        tools: &[crate::runner::RunnerToolRecord],
        observed_flags: &mut Vec<Value>,
    ) {
        for rec in tools {
            let Some(flag) = detect_observed_external_write_tool(&rec.tool_name, &rec.summary)
            else {
                continue;
            };
            let safe_tool = redact_secrets(&rec.tool_name);
            let already_flagged = observed_flags.iter().any(|existing| {
                existing.get("tool_name").and_then(Value::as_str) == Some(safe_tool.as_str())
                    && existing.get("reason").and_then(Value::as_str) == Some(flag.reason.as_str())
            });
            if already_flagged {
                continue;
            }
            let notice = json!({
                "notice_kind": "observed_external_write_tool",
                "severity": flag.severity,
                "connector": flag.connector,
                "tool_name": safe_tool,
                "reason": flag.reason,
                "message": format!(
                    "Policy warning: runner invoked restricted/external-write tool `{safe_tool}` ({}). Outgoing writes must use quartermaster-draft proposals.",
                    flag.reason
                ),
            });
            if let Ok(se) = self
                .store
                .append_desk_stream_event(
                    &self.thread.thread_id,
                    StreamEventKind::DaemonNotice,
                    lane,
                    Some(turn_id),
                    Some(input_id),
                    &notice,
                )
                .await
            {
                let _ = self.stream_tx.send(se);
            }
            observed_flags.push(notice);
        }
    }
}

fn input_is_external_untrusted(input: &DeskInput) -> bool {
    input.source == InputSource::Automated
        || input.text_body.contains("[external-untrusted")
        || input
            .reply_to
            .as_ref()
            .is_some_and(|r| r.excerpt.contains("[external-untrusted"))
}

fn build_tool_summary_json(
    tools: &[crate::runner::RunnerToolRecord],
    observed_flags: &[Value],
) -> Value {
    let mut entries: Vec<Value> = tools
        .iter()
        .filter_map(|t| serde_json::to_value(t).ok())
        .collect();
    for flag in observed_flags {
        entries.push(json!({
            "policy_flag": true,
            "severity": flag.get("severity").cloned().unwrap_or(Value::Null),
            "connector": flag.get("connector").cloned().unwrap_or(Value::Null),
            "tool_name": flag.get("tool_name").cloned().unwrap_or(Value::Null),
            "reason": flag.get("reason").cloned().unwrap_or(Value::Null),
        }));
    }
    Value::Array(entries)
}
