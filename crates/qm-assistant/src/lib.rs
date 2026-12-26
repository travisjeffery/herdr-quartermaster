//! Core assistant runtime engine for Quartermaster Desk (Sprints 1–4).
//!
//! Provides:
//! - [`AssistantRunner`] trait with [`AgyStreamRunner`] (default) and [`PiRpcRunner`]
//! - [`ContextAssembler`] (cache-stable Tier 0 static prefix + pinned preferences,
//!   bounded Tier 1 carry/settled/foldback/TaskDag, and bounded Tier 2 progressive
//!   skill frontmatter catalog + hybrid 2-hop active memory graph)
//! - [`SkillLoader`] (read-only progressive loader for `~/.agents/skills/*/SKILL.md`
//!   with on-demand body loading and causal tracing)
//! - [`TurnCoordinator`] (non-blocking idempotent turn loop with main lane,
//!   bounded parallel lanes, steering vs FIFO queue, model-free fast-path router,
//!   disposable between-turn rotation, multi-candidate chat delegation, memory
//!   proposal interception, and crash recovery to `Uncertain` with zero auto-resend)
//! - [`ToolPolicyInterceptor`] (Sprint 2 policy gate rewriting mutating external
//!   calls to `PendingReview` drafts and hard-denying `admitter` / secret paths)
//! - [`connectors`] (`mcp-mux` allowlist client refusing `admitter`, Slack, Linear,
//!   Notion, GitHub `gh` CLI, Email adapter trait + `gws` CLI implementation)
//! - [`DraftExecutor`] (exclusive lease, write-ahead idempotency key, cryptographic
//!   `external_delivery` receipts, `SendUncertain` never auto-retry + reconcile)
//! - [`WatchEngine`] & [`NotificationDispatcher`] (Sprint 3 watches, routines,
//!   and coalesced desktop + Web Push notifications).

pub mod connectors;
pub mod context;
pub mod draft_executor;
pub mod notify;
pub mod policy;
pub mod probes;
pub mod runner;
pub mod runner_agy;
pub mod runner_pi;
pub mod skills;
pub mod turn_loop;
pub mod watch_engine;

pub use connectors::{
    is_forbidden_upstream, validate_allowed_upstream, CommandOutput, CommandRunner,
    ConnectorDeliveryOutcome, ConnectorError, ConnectorRegistry, ConnectorVerifyOutcome,
    DryRunEmailAdapter, EmailAdapter, EmailMessage, ExternalConnector, GithubConnector,
    GithubConnectorConfig, GmailConnector, GwsEmailAdapter, GwsEmailConfig, LinearConnector,
    LoopbackHttpMcpTransport, McpMuxClient, McpMuxConfig, McpMuxTransport, NotionConnector,
    SlackConnector, TokioCommandRunner, ZeroizedSecret, ALLOWED_MCP_UPSTREAMS,
    FORBIDDEN_MCP_UPSTREAMS,
};
pub use context::{
    AssembledContext, ContextAssembler, ContextInputs, SettledDecisionSummary,
    MAX_TIER0_PINNED_CHARS, MAX_TIER1_BUDGET_CHARS,
};
pub use draft_executor::{DraftExecutionResult, DraftExecutor, DraftReconcileResult};
pub use notify::{
    encrypt_web_push_aes128gcm, CurlWebPushTransport, DeliveryOutcome, DesktopNotifier,
    NotificationDispatcher, NotificationDispatcherConfig, NotifyFlushReport,
    PreparedWebPushRequest, VapidKeyPair, WebPushNotifier, WebPushTransport,
};
pub use policy::{
    detect_observed_external_write_tool, parse_draft_proposals, parse_memory_proposals,
    redact_json_secrets, AssistantMemoryProposal, DraftProposal, InterceptedToolCall,
    MalformedDraftProposal, ObservedExternalWriteFlag, ParsedDraftProposals, ParsedMemoryProposals,
    ToolPolicyInterceptor, DRAFT_PROPOSAL_FENCE_TAG, MEMORY_PROPOSAL_FENCE_TAG,
};
pub use probes::{
    check_public_ip, validate_public_url, CommandHttpTransport, CronRoutineProbe, GhPrProbe,
    GhReleaseProbe, GhRunProbe, GmailQueryProbe, HostResolver, HttpProbe, HttpResponse,
    HttpTransport, LinearIssueProbe, ProbeRegistry, ProbeResult, SlackThreadProbe,
    SystemHostResolver, TaskStateProbe, ValidatedPublicUrl, WatchProbe,
};
pub use qm_orchestrator::{CandidateWorktreePreparer, GitCandidateWorktreePreparer};
pub use runner::{
    read_proc_start_time_ticks, redact_secrets, AssistantRunner, RunnerError, RunnerEvent,
    RunnerSessionInfo, RunnerStateSnapshot, RunnerToolRecord, RunnerTurnOutcome, RunnerTurnRequest,
};
pub use runner_agy::{AgyRunnerConfig, AgyStreamRunner};
pub use runner_pi::{PiRpcRunner, PiRunnerConfig, DEFAULT_PI_EXCLUDED_TOOLS};
pub use skills::{default_skills_dir, SkillError, SkillLoader};
pub use turn_loop::{
    AdmitMessageRequest, AdmitMessageResult, AssistantError, CandidateChatDispatcher,
    ChatCandidateDispatchRequest, DeskStatus, OrchestratorCandidateChatDispatcher, TurnCoordinator,
};
pub use watch_engine::{
    WatchControlHandle, WatchControlHint, WatchEngine, WatchEngineConfig, WatchPassReport,
};
