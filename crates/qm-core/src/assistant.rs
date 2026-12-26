//! Pure zero-I/O assistant domain types, state machines, carry ring,
//! fast-path command parser, and stream cursor primitives.
//!
//! Follows `qm-core/src/state.rs` conventions: exhaustive snake_case enums,
//! monotonic fencing/revision tokens (`lane_epoch`), deterministic canonical
//! payload digests, and pure transition functions with zero I/O.

use std::fmt;
use std::str::FromStr;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::envelope::VersionedEnvelope;
use crate::error::DomainError;
use crate::state::TransitionError;

/// Maximum input text body length (mirrors `qm.desk_inputs` CHECK constraint).
pub const MAX_INPUT_TEXT_BYTES: usize = 32_000;

/// Maximum input ID length (mirrors `qm.desk_inputs` CHECK constraint).
pub const MAX_INPUT_ID_BYTES: usize = 128;

/// Maximum client ID length (mirrors `qm.desk_inputs` CHECK constraint).
pub const MAX_CLIENT_ID_BYTES: usize = 128;

/// Maximum attachments allowed on a single chat input.
pub const MAX_INPUT_ATTACHMENTS: usize = 4;

/// Maximum operator exchanges kept in `CarryRing`.
pub const MAX_CARRY_OPERATOR_EXCHANGES: usize = 3;

/// Maximum bytes retained per carry exchange text (head + tail truncation).
pub const MAX_CARRY_EXCHANGE_BYTES: usize = 4_000;

/// Maximum pending parallel foldbacks retained in `CarryRing`.
pub const MAX_CARRY_FOLDBACKS: usize = 32;

/// Maximum parallel lanes configurable for `TurnCoordinator`.
pub const MAX_PARALLEL_LANES: usize = 32;

/// Default parallel lanes for `TurnCoordinator`.
pub const DEFAULT_PARALLEL_LANES: usize = 8;

/// Default character budget for `ContextAssembler`.
pub const DEFAULT_ASSISTANT_CONTEXT_BUDGET_CHARS: usize = 24_000;

/// Default bind address for `qm-desk`.
pub const DEFAULT_DESK_BIND: &str = "127.0.0.1:8642";

/// Default model for the `agy` coordinator runner.
pub const DEFAULT_ASSISTANT_MODEL: &str = "gemini-4-neon-high";

/// Default token threshold for between-turn session rotation.
pub const DEFAULT_ROTATE_THRESHOLD_TOKENS: u64 = 120_000;

/// Default tailscaled Unix socket path for Tailscale `whois`.
pub const DEFAULT_TAILSCALED_SOCKET: &str = "/run/tailscale/tailscaled.sock";

/// Default stream event retention count for catchup before `reset_required`.
pub const DEFAULT_STREAM_CATCHUP_LIMIT: usize = 500;

macro_rules! impl_assistant_str_compat {
    ($ty:ty) => {
        impl fmt::Display for $ty {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str(self.as_str())
            }
        }

        impl AsRef<str> for $ty {
            fn as_ref(&self) -> &str {
                self.as_str()
            }
        }

        impl FromStr for $ty {
            type Err = DomainError;
            fn from_str(s: &str) -> Result<Self, Self::Err> {
                Self::parse(s)
            }
        }
    };
}

// ---------------------------------------------------------------------------
// Exhaustive snake_case enums
// ---------------------------------------------------------------------------

/// Model runner kind (`qm.desk_threads.runner_kind` / `qm.desk_turns.runner_kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RunnerKind {
    Agy,
    Pi,
    FastPath,
}

impl RunnerKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Agy => "agy",
            Self::Pi => "pi",
            Self::FastPath => "fast_path",
        }
    }

    /// Whether this runner kind is a valid thread-level model runner (`agy` or `pi`).
    pub const fn is_model_runner(self) -> bool {
        matches!(self, Self::Agy | Self::Pi)
    }

    /// Whether this runner supports native mid-turn steering.
    pub const fn supports_steering(self) -> bool {
        matches!(self, Self::Pi)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "agy" => Ok(Self::Agy),
            "pi" => Ok(Self::Pi),
            "fast_path" => Ok(Self::FastPath),
            other => Err(DomainError::InvalidInput(format!(
                "invalid runner_kind {other:?}; must be one of agy, pi, fast_path"
            ))),
        }
    }
}

impl_assistant_str_compat!(RunnerKind);

/// Source of an admitted desk input (`qm.desk_inputs.source`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum InputSource {
    Operator,
    Automated,
}

impl InputSource {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Operator => "operator",
            Self::Automated => "automated",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "operator" => Ok(Self::Operator),
            "automated" => Ok(Self::Automated),
            other => Err(DomainError::InvalidInput(format!(
                "invalid input source {other:?}; must be operator or automated"
            ))),
        }
    }
}

impl_assistant_str_compat!(InputSource);

/// Delivery/scheduling mode for a desk input (`qm.desk_inputs.mode`).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum InputMode {
    #[default]
    Normal,
    Queue,
    Parallel,
}

impl InputMode {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Normal => "normal",
            Self::Queue => "queue",
            Self::Parallel => "parallel",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "normal" => Ok(Self::Normal),
            "queue" => Ok(Self::Queue),
            "parallel" => Ok(Self::Parallel),
            other => Err(DomainError::InvalidInput(format!(
                "invalid input mode {other:?}; must be normal, queue, or parallel"
            ))),
        }
    }
}

impl_assistant_str_compat!(InputMode);

/// Lifecycle state of a desk input (`qm.desk_inputs.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum InputState {
    Admitted,
    Queued,
    Steering,
    Running,
    Completed,
    Canceled,
    Uncertain,
    Reconciled,
}

impl InputState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Admitted => "admitted",
            Self::Queued => "queued",
            Self::Steering => "steering",
            Self::Running => "running",
            Self::Completed => "completed",
            Self::Canceled => "canceled",
            Self::Uncertain => "uncertain",
            Self::Reconciled => "reconciled",
        }
    }

    pub const fn is_terminal(self) -> bool {
        matches!(self, Self::Completed | Self::Canceled | Self::Reconciled)
    }

    pub const fn is_in_flight(self) -> bool {
        matches!(self, Self::Steering | Self::Running)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "admitted" => Ok(Self::Admitted),
            "queued" => Ok(Self::Queued),
            "steering" => Ok(Self::Steering),
            "running" => Ok(Self::Running),
            "completed" => Ok(Self::Completed),
            "canceled" => Ok(Self::Canceled),
            "uncertain" => Ok(Self::Uncertain),
            "reconciled" => Ok(Self::Reconciled),
            other => Err(DomainError::InvalidInput(format!(
                "invalid input state {other:?}"
            ))),
        }
    }
}

impl_assistant_str_compat!(InputState);

/// Persisted lifecycle state of a turn row (`qm.desk_turns.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TurnState {
    Assembling,
    Streaming,
    ToolWait,
    Settling,
    Completed,
    Aborted,
    Uncertain,
}

impl TurnState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Assembling => "assembling",
            Self::Streaming => "streaming",
            Self::ToolWait => "tool_wait",
            Self::Settling => "settling",
            Self::Completed => "completed",
            Self::Aborted => "aborted",
            Self::Uncertain => "uncertain",
        }
    }

    pub const fn is_terminal(self) -> bool {
        matches!(self, Self::Completed | Self::Aborted | Self::Uncertain)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "assembling" => Ok(Self::Assembling),
            "streaming" => Ok(Self::Streaming),
            "tool_wait" => Ok(Self::ToolWait),
            "settling" => Ok(Self::Settling),
            "completed" => Ok(Self::Completed),
            "aborted" => Ok(Self::Aborted),
            "uncertain" => Ok(Self::Uncertain),
            other => Err(DomainError::InvalidInput(format!(
                "invalid turn state {other:?}"
            ))),
        }
    }
}

impl_assistant_str_compat!(TurnState);

/// Coordinator lane lifecycle state (FSM 1).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TurnLaneState {
    #[default]
    Idle,
    AssemblingContext,
    Streaming,
    ToolWait,
    Settling,
    Rotating,
    Aborted,
    Uncertain,
}

impl TurnLaneState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Idle => "idle",
            Self::AssemblingContext => "assembling_context",
            Self::Streaming => "streaming",
            Self::ToolWait => "tool_wait",
            Self::Settling => "settling",
            Self::Rotating => "rotating",
            Self::Aborted => "aborted",
            Self::Uncertain => "uncertain",
        }
    }

    pub const fn is_steerable(self) -> bool {
        matches!(self, Self::Streaming | Self::ToolWait)
    }

    pub const fn is_settled(self) -> bool {
        matches!(self, Self::Idle)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "idle" => Ok(Self::Idle),
            "assembling_context" => Ok(Self::AssemblingContext),
            "streaming" => Ok(Self::Streaming),
            "tool_wait" => Ok(Self::ToolWait),
            "settling" => Ok(Self::Settling),
            "rotating" => Ok(Self::Rotating),
            "aborted" => Ok(Self::Aborted),
            "uncertain" => Ok(Self::Uncertain),
            other => Err(DomainError::InvalidInput(format!(
                "invalid turn lane state {other:?}"
            ))),
        }
    }
}

impl_assistant_str_compat!(TurnLaneState);

/// Render-only UI stream event kinds (`qm.desk_stream_events.kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum StreamEventKind {
    InputAdmitted,
    InputState,
    TurnStart,
    TurnEnd,
    AssistantThinkingDelta,
    AssistantTextDelta,
    AssistantMessage,
    ToolStart,
    ToolEnd,
    SessionRotated,
    HandoffRefs,
    DaemonNotice,
}

impl StreamEventKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::InputAdmitted => "input_admitted",
            Self::InputState => "input_state",
            Self::TurnStart => "turn_start",
            Self::TurnEnd => "turn_end",
            Self::AssistantThinkingDelta => "assistant_thinking_delta",
            Self::AssistantTextDelta => "assistant_text_delta",
            Self::AssistantMessage => "assistant_message",
            Self::ToolStart => "tool_start",
            Self::ToolEnd => "tool_end",
            Self::SessionRotated => "session_rotated",
            Self::HandoffRefs => "handoff_refs",
            Self::DaemonNotice => "daemon_notice",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "input_admitted" => Ok(Self::InputAdmitted),
            "input_state" => Ok(Self::InputState),
            "turn_start" => Ok(Self::TurnStart),
            "turn_end" => Ok(Self::TurnEnd),
            "assistant_thinking_delta" => Ok(Self::AssistantThinkingDelta),
            "assistant_text_delta" => Ok(Self::AssistantTextDelta),
            "assistant_message" => Ok(Self::AssistantMessage),
            "tool_start" => Ok(Self::ToolStart),
            "tool_end" => Ok(Self::ToolEnd),
            "session_rotated" => Ok(Self::SessionRotated),
            "handoff_refs" => Ok(Self::HandoffRefs),
            "daemon_notice" => Ok(Self::DaemonNotice),
            other => Err(DomainError::InvalidInput(format!(
                "invalid stream event kind {other:?}"
            ))),
        }
    }
}

impl_assistant_str_compat!(StreamEventKind);

/// Operator action to reconcile an `Uncertain` input (`POST /desk/reconcile`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ReconcileAction {
    Ack,
    RetryNewId,
}

impl ReconcileAction {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Ack => "ack",
            Self::RetryNewId => "retry_new_id",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "ack" => Ok(Self::Ack),
            "retry_new_id" => Ok(Self::RetryNewId),
            other => Err(DomainError::InvalidInput(format!(
                "invalid reconcile action {other:?}; must be ack or retry_new_id"
            ))),
        }
    }
}

impl_assistant_str_compat!(ReconcileAction);

// ---------------------------------------------------------------------------
// ID validators, cursor, and canonical payload digest
// ---------------------------------------------------------------------------

fn is_prefixed_hex12(id: &str, prefix: &str) -> bool {
    let Some(hex_part) = id.strip_prefix(prefix) else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

pub fn is_valid_thread_id(id: &str) -> bool {
    is_prefixed_hex12(id, "thr-")
}

pub fn is_valid_stream_id(id: &str) -> bool {
    is_prefixed_hex12(id, "str-")
}

pub fn is_valid_turn_id(id: &str) -> bool {
    is_prefixed_hex12(id, "trn-") || is_prefixed_hex12(id, "code-")
}

pub fn is_valid_input_id(id: &str) -> bool {
    let bytes = id.as_bytes();
    if bytes.is_empty() || bytes.len() > MAX_INPUT_ID_BYTES {
        return false;
    }
    bytes
        .iter()
        .all(|b| b.is_ascii_graphic() && !matches!(b, b'/' | b'\\'))
}

/// Reply-to reference attached to a chat input.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ReplyToRef {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub excerpt: String,
}

impl ReplyToRef {
    pub fn validate(&self) -> Result<(), DomainError> {
        if self.turn_id.is_none() && self.input_id.is_none() {
            return Err(DomainError::InvalidInput(
                "reply_to must specify at least turn_id or input_id".to_string(),
            ));
        }
        if let Some(tid) = &self.turn_id {
            if !is_valid_turn_id(tid) {
                return Err(DomainError::InvalidInput(format!(
                    "invalid reply_to.turn_id {tid:?}"
                )));
            }
        }
        if let Some(iid) = &self.input_id {
            if !is_valid_input_id(iid) {
                return Err(DomainError::InvalidInput(format!(
                    "invalid reply_to.input_id {iid:?}"
                )));
            }
        }
        if self.excerpt.len() > 512 {
            return Err(DomainError::InvalidInput(
                "reply_to.excerpt exceeds 512 bytes".to_string(),
            ));
        }
        Ok(())
    }
}

/// Computes the canonical SHA-256 digest for idempotent input admission.
pub fn compute_input_payload_sha256(
    thread_id: &str,
    mode: InputMode,
    text_body: &str,
    reply_to: Option<&ReplyToRef>,
    attachment_ids: &[String],
) -> Result<String, DomainError> {
    let env = VersionedEnvelope::v1(json!({
        "thread_id": thread_id,
        "mode": mode.as_str(),
        "text_body": text_body,
        "reply_to": reply_to,
        "attachment_ids": attachment_ids,
    }));
    env.canonical_sha256()
}

/// Monotonic SSE/UI stream cursor (`<stream_id>:<seq>`).
#[derive(Debug, Clone, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct StreamCursor {
    pub stream_id: String,
    pub seq: i64,
}

impl StreamCursor {
    pub fn new(stream_id: impl Into<String>, seq: i64) -> Result<Self, DomainError> {
        let stream_id = stream_id.into();
        if !is_valid_stream_id(&stream_id) {
            return Err(DomainError::InvalidInput(format!(
                "invalid stream_id {stream_id:?}"
            )));
        }
        if seq < 0 {
            return Err(DomainError::InvalidInput(format!(
                "stream cursor seq must be >= 0, got {seq}"
            )));
        }
        Ok(Self { stream_id, seq })
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        let trimmed = raw.trim();
        let Some((stream_id, seq_str)) = trimmed.split_once(':') else {
            return Err(DomainError::InvalidInput(format!(
                "invalid stream cursor {raw:?}; expected <stream_id>:<seq>"
            )));
        };
        let seq: i64 = seq_str.parse().map_err(|_| {
            DomainError::InvalidInput(format!("invalid stream cursor seq in {raw:?}"))
        })?;
        Self::new(stream_id, seq)
    }
}

impl fmt::Display for StreamCursor {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}:{}", self.stream_id, self.seq)
    }
}

// ---------------------------------------------------------------------------
// Thread, Input, Turn, and Stream records
// ---------------------------------------------------------------------------

/// Persistent conversation thread (`qm.desk_threads`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DeskThread {
    pub thread_id: String,
    pub title: String,
    pub stream_id: String,
    pub runner_kind: RunnerKind,
    pub model: String,
    pub lane_epoch: i64,
    pub created_at: String,
    pub updated_at: String,
}

/// Pure aggregate for thread-level transitions.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ThreadAggregate {
    pub thread_id: String,
    pub title: String,
    pub stream_id: String,
    pub runner_kind: RunnerKind,
    pub model: String,
    pub lane_epoch: i64,
}

/// Commands accepted by [`transition_thread`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ThreadCommand {
    /// Advance fencing token when starting a new turn on the thread.
    AdvanceLaneEpoch { expected_epoch: i64 },
    /// Change configured model runner (`agy` or `pi`) when idle.
    SetRunner {
        runner_kind: RunnerKind,
        model: String,
        lane_is_idle: bool,
    },
    /// Rename thread title.
    Rename { title: String },
}

/// Result of [`transition_thread`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ThreadTransition {
    pub thread: ThreadAggregate,
    pub new_lane_epoch: i64,
}

/// Pure transition function for a [`ThreadAggregate`].
pub fn transition_thread(
    current: &ThreadAggregate,
    cmd: ThreadCommand,
    _now: SystemTime,
) -> Result<ThreadTransition, TransitionError> {
    if !is_valid_thread_id(&current.thread_id) {
        return Err(TransitionError::InvalidInput(format!(
            "invalid thread_id {:?}",
            current.thread_id
        )));
    }
    if !is_valid_stream_id(&current.stream_id) {
        return Err(TransitionError::InvalidInput(format!(
            "invalid stream_id {:?}",
            current.stream_id
        )));
    }
    let mut next = current.clone();
    match cmd {
        ThreadCommand::AdvanceLaneEpoch { expected_epoch } => {
            if expected_epoch != current.lane_epoch {
                return Err(TransitionError::FencingMismatch {
                    task_id: current.thread_id.clone(),
                    expected: expected_epoch,
                    actual: current.lane_epoch,
                });
            }
            next.lane_epoch = current.lane_epoch.checked_add(1).ok_or_else(|| {
                TransitionError::InvariantViolation("lane_epoch overflow".to_string())
            })?;
        }
        ThreadCommand::SetRunner {
            runner_kind,
            model,
            lane_is_idle,
        } => {
            if !runner_kind.is_model_runner() {
                return Err(TransitionError::InvalidInput(format!(
                    "thread runner_kind must be agy or pi, got {runner_kind}"
                )));
            }
            if !lane_is_idle {
                return Err(TransitionError::InvalidTransition(
                    "cannot switch thread runner while lane is not idle".to_string(),
                ));
            }
            next.runner_kind = runner_kind;
            next.model = model.trim().to_string();
        }
        ThreadCommand::Rename { title } => {
            let trimmed = title.trim();
            if trimmed.is_empty() || trimmed.len() > 256 {
                return Err(TransitionError::InvalidInput(
                    "thread title must be 1..=256 bytes".to_string(),
                ));
            }
            next.title = trimmed.to_string();
        }
    }
    let new_lane_epoch = next.lane_epoch;
    Ok(ThreadTransition {
        thread: next,
        new_lane_epoch,
    })
}

// ---------------------------------------------------------------------------
// FSM 1A: Input Lifecycle (`qm.desk_inputs`)
// ---------------------------------------------------------------------------

/// Pure aggregate representing one desk input in FSM 1.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DeskInputAggregate {
    pub input_id: String,
    pub thread_id: String,
    pub client_id: String,
    pub source: InputSource,
    pub mode: InputMode,
    pub lane: String,
    pub state: InputState,
    pub text_body: String,
    pub payload_sha256: String,
    pub reply_to: Option<ReplyToRef>,
    pub attachment_ids: Vec<String>,
    pub turn_id: Option<String>,
    pub lane_epoch: i64,
    pub causation_event_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: i32,
    pub reconcile_note: String,
    pub admitted_at: SystemTime,
    pub started_at: Option<SystemTime>,
    pub ended_at: Option<SystemTime>,
}

/// Admission command creating a fresh [`DeskInputAggregate`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AdmitInputCommand {
    pub input_id: String,
    pub thread_id: String,
    pub client_id: String,
    pub source: InputSource,
    pub mode: InputMode,
    pub text_body: String,
    pub reply_to: Option<ReplyToRef>,
    pub attachment_ids: Vec<String>,
    pub causation_event_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: i32,
}

/// Commands transitioning an existing [`DeskInputAggregate`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InputCommand {
    RouteFastPath {
        turn_id: String,
        lane_epoch: i64,
        main_lane_idle: bool,
        auth_satisfied: bool,
    },
    EnqueueMain,
    EnqueueParallel {
        lane: String,
    },
    BeginSteer {
        steered_turn_id: String,
        main_lane_state: TurnLaneState,
        runner_supports_steer: bool,
    },
    StartTurn {
        turn_id: String,
        lane: String,
        lane_epoch: i64,
    },
    SteerDelivered {
        turn_id: String,
    },
    TurnEndedBeforeSteer,
    TurnSettled,
    OperatorCancel,
    RunnerCrash {
        reason: String,
    },
    DaemonRestart {
        reason: String,
    },
    Timeout {
        reason: String,
    },
    OperatorReconcile {
        action: ReconcileAction,
        note: String,
        new_input_id: Option<String>,
    },
}

/// Domain event emitted by an input transition.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InputTransition {
    pub input: DeskInputAggregate,
    pub stream_kind: StreamEventKind,
    pub detail: String,
    pub retry_input_id: Option<String>,
}

/// Pure admission function for a brand-new input (`(none) -> Admitted`).
pub fn admit_input(
    cmd: AdmitInputCommand,
    now: SystemTime,
) -> Result<InputTransition, TransitionError> {
    if !is_valid_input_id(&cmd.input_id) {
        return Err(TransitionError::InvalidInput(format!(
            "invalid input_id {:?}",
            cmd.input_id
        )));
    }
    if !is_valid_thread_id(&cmd.thread_id) {
        return Err(TransitionError::InvalidInput(format!(
            "invalid thread_id {:?}",
            cmd.thread_id
        )));
    }
    if cmd.client_id.len() > MAX_CLIENT_ID_BYTES {
        return Err(TransitionError::InvalidInput(format!(
            "client_id exceeds {MAX_CLIENT_ID_BYTES} bytes"
        )));
    }
    if cmd.text_body.len() > MAX_INPUT_TEXT_BYTES {
        return Err(TransitionError::InvalidInput(format!(
            "text_body exceeds {MAX_INPUT_TEXT_BYTES} bytes"
        )));
    }
    if cmd.attachment_ids.len() > MAX_INPUT_ATTACHMENTS {
        return Err(TransitionError::InvalidInput(format!(
            "too many attachments: {} (max {MAX_INPUT_ATTACHMENTS})",
            cmd.attachment_ids.len()
        )));
    }
    if cmd.text_body.trim().is_empty() && cmd.attachment_ids.is_empty() {
        return Err(TransitionError::InvalidInput(
            "input requires non-empty text or 1..=4 attachments".to_string(),
        ));
    }
    if let Some(reply) = &cmd.reply_to {
        reply
            .validate()
            .map_err(|e| TransitionError::InvalidInput(e.to_string()))?;
    }
    if cmd.causal_depth < 0 {
        return Err(TransitionError::InvalidInput(
            "causal_depth must be >= 0".to_string(),
        ));
    }

    let payload_sha256 = compute_input_payload_sha256(
        &cmd.thread_id,
        cmd.mode,
        &cmd.text_body,
        cmd.reply_to.as_ref(),
        &cmd.attachment_ids,
    )
    .map_err(|e| TransitionError::InvalidInput(e.to_string()))?;

    let lane = match cmd.mode {
        InputMode::Parallel => "parallel".to_string(),
        InputMode::Normal | InputMode::Queue => "main".to_string(),
    };

    let input = DeskInputAggregate {
        input_id: cmd.input_id,
        thread_id: cmd.thread_id,
        client_id: cmd.client_id,
        source: cmd.source,
        mode: cmd.mode,
        lane,
        state: InputState::Admitted,
        text_body: cmd.text_body,
        payload_sha256,
        reply_to: cmd.reply_to,
        attachment_ids: cmd.attachment_ids,
        turn_id: None,
        lane_epoch: 0,
        causation_event_id: cmd.causation_event_id,
        root_correlation_id: cmd.root_correlation_id,
        causal_depth: cmd.causal_depth,
        reconcile_note: String::new(),
        admitted_at: now,
        started_at: None,
        ended_at: None,
    };

    Ok(InputTransition {
        input,
        stream_kind: StreamEventKind::InputAdmitted,
        detail: "admitted".to_string(),
        retry_input_id: None,
    })
}

/// Pure FSM 1 transition function for [`DeskInputAggregate`].
///
/// Enforces the hard invariant: an `Uncertain` input can NEVER be re-dispatched,
/// re-queued, or auto-resent; it can only transition to `Reconciled` via an
/// explicit `OperatorReconcile` command.
pub fn transition_input(
    current: &DeskInputAggregate,
    cmd: InputCommand,
    now: SystemTime,
) -> Result<InputTransition, TransitionError> {
    // Hard invariant guard on Uncertain inputs.
    if current.state == InputState::Uncertain
        && !matches!(cmd, InputCommand::OperatorReconcile { .. })
    {
        return Err(TransitionError::InvariantViolation(format!(
            "input {} is uncertain and must never be auto-resent or re-dispatched without explicit operator reconcile",
            current.input_id
        )));
    }

    let mut next = current.clone();
    match (current.state, cmd) {
        (
            InputState::Admitted,
            InputCommand::RouteFastPath {
                turn_id,
                lane_epoch,
                main_lane_idle,
                auth_satisfied,
            },
        ) => {
            if !main_lane_idle {
                return Err(TransitionError::InvalidTransition(
                    "fast-path routing requires main lane to be idle".to_string(),
                ));
            }
            if !auth_satisfied {
                return Err(TransitionError::InvalidTransition(
                    "fast-path command requires satisfied auth".to_string(),
                ));
            }
            if !turn_id.starts_with("code-") || !is_valid_turn_id(&turn_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "fast-path turn_id must match code-<12 hex>, got {turn_id:?}"
                )));
            }
            if lane_epoch < 1 {
                return Err(TransitionError::InvalidInput(
                    "lane_epoch must be >= 1".to_string(),
                ));
            }
            next.state = InputState::Running;
            next.turn_id = Some(turn_id);
            next.lane = "main".to_string();
            next.lane_epoch = lane_epoch;
            next.started_at = Some(now);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "fast_path".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Admitted, InputCommand::EnqueueMain) => {
            next.state = InputState::Queued;
            next.lane = "main".to_string();
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "queued_main".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Admitted, InputCommand::EnqueueParallel { lane }) => {
            if current.mode != InputMode::Parallel {
                return Err(TransitionError::InvalidTransition(
                    "EnqueueParallel requires mode=parallel".to_string(),
                ));
            }
            if lane.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "parallel lane name must be non-empty".to_string(),
                ));
            }
            next.state = InputState::Queued;
            next.lane = lane;
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "queued_parallel".to_string(),
                retry_input_id: None,
            })
        }
        (
            InputState::Admitted,
            InputCommand::BeginSteer {
                steered_turn_id,
                main_lane_state,
                runner_supports_steer,
            },
        ) => {
            if current.mode != InputMode::Normal {
                return Err(TransitionError::InvalidTransition(
                    "steering requires mode=normal".to_string(),
                ));
            }
            if current.source == InputSource::Automated {
                return Err(TransitionError::InvalidTransition(
                    "automated wakes must never steer into a live human turn".to_string(),
                ));
            }
            if !runner_supports_steer {
                return Err(TransitionError::InvalidTransition(
                    "active runner does not support mid-turn steering".to_string(),
                ));
            }
            if !main_lane_state.is_steerable() {
                return Err(TransitionError::InvalidTransition(format!(
                    "main lane in state {main_lane_state} cannot be steered"
                )));
            }
            if !is_valid_turn_id(&steered_turn_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "invalid steered_turn_id {steered_turn_id:?}"
                )));
            }
            next.state = InputState::Steering;
            next.turn_id = Some(steered_turn_id);
            next.lane = "main".to_string();
            next.started_at = Some(now);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "steering".to_string(),
                retry_input_id: None,
            })
        }
        (
            InputState::Admitted | InputState::Queued,
            InputCommand::StartTurn {
                turn_id,
                lane,
                lane_epoch,
            },
        ) => {
            if !is_valid_turn_id(&turn_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "invalid turn_id {turn_id:?}"
                )));
            }
            if lane.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "lane name must be non-empty".to_string(),
                ));
            }
            if lane_epoch < 1 {
                return Err(TransitionError::InvalidInput(
                    "lane_epoch must be >= 1".to_string(),
                ));
            }
            next.state = InputState::Running;
            next.turn_id = Some(turn_id);
            next.lane = lane;
            next.lane_epoch = lane_epoch;
            next.started_at = Some(now);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "running".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Steering, InputCommand::SteerDelivered { turn_id }) => {
            if !is_valid_turn_id(&turn_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "invalid turn_id {turn_id:?}"
                )));
            }
            next.state = InputState::Running;
            next.turn_id = Some(turn_id);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "steer_delivered".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Steering, InputCommand::TurnEndedBeforeSteer) => {
            next.state = InputState::Queued;
            next.turn_id = None;
            next.started_at = None;
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "requeued_after_steer_reclaim".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Steering | InputState::Running, InputCommand::TurnSettled) => {
            next.state = InputState::Completed;
            next.ended_at = Some(now);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "completed".to_string(),
                retry_input_id: None,
            })
        }
        (InputState::Queued | InputState::Running, InputCommand::OperatorCancel) => {
            next.state = InputState::Canceled;
            next.ended_at = Some(now);
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "canceled".to_string(),
                retry_input_id: None,
            })
        }
        (
            InputState::Steering | InputState::Running,
            InputCommand::RunnerCrash { reason }
            | InputCommand::DaemonRestart { reason }
            | InputCommand::Timeout { reason },
        ) => {
            next.state = InputState::Uncertain;
            next.ended_at = Some(now);
            if !reason.trim().is_empty() {
                next.reconcile_note = reason;
            }
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: "uncertain".to_string(),
                retry_input_id: None,
            })
        }
        (
            InputState::Uncertain,
            InputCommand::OperatorReconcile {
                action,
                note,
                new_input_id,
            },
        ) => {
            let retry_id = match action {
                ReconcileAction::Ack => {
                    if new_input_id.is_some() {
                        return Err(TransitionError::InvalidInput(
                            "ack reconcile must not specify new_input_id".to_string(),
                        ));
                    }
                    None
                }
                ReconcileAction::RetryNewId => {
                    let Some(new_id) = new_input_id else {
                        return Err(TransitionError::InvalidInput(
                            "retry_new_id reconcile requires a brand-new new_input_id".to_string(),
                        ));
                    };
                    if !is_valid_input_id(&new_id) {
                        return Err(TransitionError::InvalidInput(format!(
                            "invalid retry new_input_id {new_id:?}"
                        )));
                    }
                    if new_id == current.input_id {
                        return Err(TransitionError::InvariantViolation(
                            "retry_new_id must create a brand-new input_id distinct from the uncertain input_id"
                                .to_string(),
                        ));
                    }
                    Some(new_id)
                }
            };
            next.state = InputState::Reconciled;
            next.ended_at = Some(now);
            next.reconcile_note = if note.trim().is_empty() {
                format!("reconciled:{}", action.as_str())
            } else {
                note.trim().to_string()
            };
            Ok(InputTransition {
                input: next,
                stream_kind: StreamEventKind::InputState,
                detail: format!("reconciled:{}", action.as_str()),
                retry_input_id: retry_id,
            })
        }
        (state, cmd) => Err(TransitionError::InvalidTransition(format!(
            "cannot apply {cmd:?} to input {} in state {state}",
            current.input_id
        ))),
    }
}

// ---------------------------------------------------------------------------
// FSM 1B: Coordinator Lane Lifecycle (`TurnLaneAggregate`)
// ---------------------------------------------------------------------------

/// PID + start-time fencing tuple identifying a spawned runner OS child process.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct RunnerProcessFence {
    pub pid: u32,
    pub start_time_ticks: u64,
}

/// Pure aggregate representing a coordinator turn lane (FSM 1).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TurnLaneAggregate {
    pub lane: String,
    pub state: TurnLaneState,
    pub lane_epoch: i64,
    pub active_turn_id: Option<String>,
    pub active_input_id: Option<String>,
    pub active_tool: Option<String>,
    pub runner_fence: Option<RunnerProcessFence>,
}

impl TurnLaneAggregate {
    pub fn new(lane: impl Into<String>) -> Self {
        Self {
            lane: lane.into(),
            state: TurnLaneState::Idle,
            lane_epoch: 0,
            active_turn_id: None,
            active_input_id: None,
            active_tool: None,
            runner_fence: None,
        }
    }
}

/// Commands accepted by [`transition_turn_lane`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TurnLaneCommand {
    BeginAssemble {
        turn_id: String,
        input_id: String,
    },
    BeginStreaming {
        runner_fence: Option<RunnerProcessFence>,
    },
    EnterToolWait {
        tool_name: String,
    },
    ExitToolWait {
        tool_name: String,
    },
    BeginSettling,
    BeginRotating {
        queue_empty: bool,
    },
    FinishSettling,
    FinishRotating,
    AbortTurn {
        reason: String,
    },
    MarkUncertain {
        reason: String,
    },
    /// Recover from `Aborted` or `Uncertain` back to `Idle`.
    /// Requires PID/start-time confirmation that the previous runner child exited
    /// whenever a runner child was spawned.
    RecoverToIdle {
        exited_fence: Option<RunnerProcessFence>,
    },
}

/// Result of [`transition_turn_lane`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TurnLaneTransition {
    pub lane: TurnLaneAggregate,
    pub detail: String,
}

/// Pure FSM 1 transition function for [`TurnLaneAggregate`].
pub fn transition_turn_lane(
    current: &TurnLaneAggregate,
    cmd: TurnLaneCommand,
    _now: SystemTime,
) -> Result<TurnLaneTransition, TransitionError> {
    let mut next = current.clone();
    match (current.state, cmd) {
        (TurnLaneState::Idle, TurnLaneCommand::BeginAssemble { turn_id, input_id }) => {
            if !is_valid_turn_id(&turn_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "invalid turn_id {turn_id:?}"
                )));
            }
            if !is_valid_input_id(&input_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "invalid input_id {input_id:?}"
                )));
            }
            next.state = TurnLaneState::AssemblingContext;
            next.lane_epoch = current.lane_epoch.checked_add(1).ok_or_else(|| {
                TransitionError::InvariantViolation("lane_epoch overflow".to_string())
            })?;
            next.active_turn_id = Some(turn_id);
            next.active_input_id = Some(input_id);
            next.active_tool = None;
            next.runner_fence = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "assembling_context".to_string(),
            })
        }
        (TurnLaneState::AssemblingContext, TurnLaneCommand::BeginStreaming { runner_fence }) => {
            next.state = TurnLaneState::Streaming;
            next.runner_fence = runner_fence;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "streaming".to_string(),
            })
        }
        (TurnLaneState::Streaming, TurnLaneCommand::EnterToolWait { tool_name }) => {
            if tool_name.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "tool_name must be non-empty".to_string(),
                ));
            }
            next.state = TurnLaneState::ToolWait;
            next.active_tool = Some(tool_name);
            Ok(TurnLaneTransition {
                lane: next,
                detail: "tool_wait".to_string(),
            })
        }
        (TurnLaneState::ToolWait, TurnLaneCommand::ExitToolWait { tool_name }) => {
            if let Some(active) = &current.active_tool {
                if !tool_name.is_empty() && active != &tool_name {
                    return Err(TransitionError::InvalidTransition(format!(
                        "tool mismatch on ExitToolWait: active={active}, got={tool_name}"
                    )));
                }
            }
            next.state = TurnLaneState::Streaming;
            next.active_tool = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "streaming".to_string(),
            })
        }
        (TurnLaneState::Streaming, TurnLaneCommand::BeginSettling) => {
            next.state = TurnLaneState::Settling;
            next.active_tool = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "settling".to_string(),
            })
        }
        (TurnLaneState::Settling, TurnLaneCommand::BeginRotating { queue_empty }) => {
            if !queue_empty {
                return Err(TransitionError::InvalidTransition(
                    "cannot rotate session while lane queue is non-empty".to_string(),
                ));
            }
            next.state = TurnLaneState::Rotating;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "rotating".to_string(),
            })
        }
        (TurnLaneState::Settling, TurnLaneCommand::FinishSettling) => {
            next.state = TurnLaneState::Idle;
            next.active_turn_id = None;
            next.active_input_id = None;
            next.active_tool = None;
            next.runner_fence = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "idle".to_string(),
            })
        }
        (TurnLaneState::Rotating, TurnLaneCommand::FinishRotating) => {
            next.state = TurnLaneState::Idle;
            next.active_turn_id = None;
            next.active_input_id = None;
            next.active_tool = None;
            next.runner_fence = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "rotated_idle".to_string(),
            })
        }
        (
            TurnLaneState::AssemblingContext
            | TurnLaneState::Streaming
            | TurnLaneState::ToolWait
            | TurnLaneState::Settling,
            TurnLaneCommand::AbortTurn { reason },
        ) => {
            next.state = TurnLaneState::Aborted;
            next.active_tool = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: format!("aborted:{reason}"),
            })
        }
        (
            TurnLaneState::AssemblingContext
            | TurnLaneState::Streaming
            | TurnLaneState::ToolWait
            | TurnLaneState::Settling
            | TurnLaneState::Rotating,
            TurnLaneCommand::MarkUncertain { reason },
        ) => {
            next.state = TurnLaneState::Uncertain;
            next.active_tool = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: format!("uncertain:{reason}"),
            })
        }
        (
            TurnLaneState::Aborted | TurnLaneState::Uncertain,
            TurnLaneCommand::RecoverToIdle { exited_fence },
        ) => {
            if let Some(expected) = current.runner_fence {
                match exited_fence {
                    Some(actual) if actual == expected => {}
                    Some(actual) => {
                        return Err(TransitionError::InvariantViolation(format!(
                            "runner PID/start-time fence mismatch on recovery: expected pid={} ticks={}, got pid={} ticks={}",
                            expected.pid,
                            expected.start_time_ticks,
                            actual.pid,
                            actual.start_time_ticks
                        )));
                    }
                    None => {
                        return Err(TransitionError::InvariantViolation(format!(
                            "cannot recover lane {} to idle before confirming runner pid={} (ticks={}) exited",
                            current.lane, expected.pid, expected.start_time_ticks
                        )));
                    }
                }
            }
            next.state = TurnLaneState::Idle;
            next.active_turn_id = None;
            next.active_input_id = None;
            next.active_tool = None;
            next.runner_fence = None;
            Ok(TurnLaneTransition {
                lane: next,
                detail: "recovered_idle".to_string(),
            })
        }
        (state, cmd) => Err(TransitionError::InvalidTransition(format!(
            "cannot apply {cmd:?} to lane {} in state {state}",
            current.lane
        ))),
    }
}

// ---------------------------------------------------------------------------
// Carry Ring & Parallel Fold-backs (`qm.desk_carry`)
// ---------------------------------------------------------------------------

/// One bounded operator or automated exchange preserved across disposable rotations.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct CarryExchange {
    pub input_id: String,
    pub turn_id: String,
    pub user_text: String,
    pub assistant_text: String,
    pub completed_at: String,
}

/// Completed parallel-lane summary awaiting fold-in into the next main-lane turn.
/// Stored in `qm.desk_carry.pending_foldbacks` (JSONB).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ParallelFoldback {
    pub input_id: String,
    pub turn_id: String,
    pub lane: String,
    pub prompt_summary: String,
    pub assistant_summary: String,
    pub completed_at: String,
}

/// Bounded ring buffer of recent exchanges + pending parallel fold-backs.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct CarryRing {
    #[serde(default)]
    pub operator_exchanges: Vec<CarryExchange>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_automated: Option<CarryExchange>,
    #[serde(default)]
    pub pending_foldbacks: Vec<ParallelFoldback>,
}

impl CarryRing {
    /// Appends an operator exchange, truncating long fields and retaining at most
    /// [`MAX_CARRY_OPERATOR_EXCHANGES`] entries.
    pub fn push_operator(&mut self, mut exchange: CarryExchange) {
        exchange.user_text = truncate_head_tail(&exchange.user_text, MAX_CARRY_EXCHANGE_BYTES);
        exchange.assistant_text =
            truncate_head_tail(&exchange.assistant_text, MAX_CARRY_EXCHANGE_BYTES);
        self.operator_exchanges.push(exchange);
        if self.operator_exchanges.len() > MAX_CARRY_OPERATOR_EXCHANGES {
            let excess = self.operator_exchanges.len() - MAX_CARRY_OPERATOR_EXCHANGES;
            self.operator_exchanges.drain(0..excess);
        }
    }

    /// Replaces the single automated wake carry slot with a bounded exchange.
    pub fn set_automated(&mut self, mut exchange: CarryExchange) {
        exchange.user_text = truncate_head_tail(&exchange.user_text, MAX_CARRY_EXCHANGE_BYTES);
        exchange.assistant_text =
            truncate_head_tail(&exchange.assistant_text, MAX_CARRY_EXCHANGE_BYTES);
        self.latest_automated = Some(exchange);
    }

    /// Appends a bounded parallel-lane summary for fold-back into the next main turn.
    pub fn push_foldback(&mut self, mut foldback: ParallelFoldback) {
        foldback.prompt_summary = truncate_head_tail(&foldback.prompt_summary, 512);
        foldback.assistant_summary =
            truncate_head_tail(&foldback.assistant_summary, MAX_CARRY_EXCHANGE_BYTES / 2);
        self.pending_foldbacks.push(foldback);
        if self.pending_foldbacks.len() > MAX_CARRY_FOLDBACKS {
            let excess = self.pending_foldbacks.len() - MAX_CARRY_FOLDBACKS;
            self.pending_foldbacks.drain(0..excess);
        }
    }

    /// Drains all pending parallel fold-backs after folding them into a main turn.
    pub fn drain_foldbacks(&mut self) -> Vec<ParallelFoldback> {
        std::mem::take(&mut self.pending_foldbacks)
    }
}

/// UTF-8 safe head+tail truncation keeping both start and end context within `max_bytes`.
pub fn truncate_head_tail(input: &str, max_bytes: usize) -> String {
    if input.len() <= max_bytes {
        return input.to_string();
    }
    const MARKER: &str = "\n...[truncated]...\n";
    if max_bytes <= MARKER.len() + 2 {
        let mut end = max_bytes.min(input.len());
        while end > 0 && !input.is_char_boundary(end) {
            end -= 1;
        }
        return input[..end].to_string();
    }
    let budget = max_bytes - MARKER.len();
    let head_budget = budget / 2;
    let tail_budget = budget - head_budget;

    let mut head_end = head_budget.min(input.len());
    while head_end > 0 && !input.is_char_boundary(head_end) {
        head_end -= 1;
    }
    let mut tail_start = input.len().saturating_sub(tail_budget);
    while tail_start < input.len() && !input.is_char_boundary(tail_start) {
        tail_start += 1;
    }
    format!("{}{MARKER}{}", &input[..head_end], &input[tail_start..])
}

// ---------------------------------------------------------------------------
// Model-Free Fast-Path Command Router
// ---------------------------------------------------------------------------

/// Exact single-line plain commands handled directly in Rust without invoking a model.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub enum FastPathCommand {
    Status,
    Ack {
        ids: Vec<String>,
    },
    Answer {
        target_id: String,
        answer: String,
    },
    Approve {
        draft_id: String,
    },
    Reject {
        draft_id: String,
        reason: String,
    },
    Close {
        task_id: String,
        reason: String,
    },
    WatchList,
    DispatchCandidates {
        task_id: String,
        count: usize,
        agents: Vec<String>,
        models: Vec<String>,
    },
}

impl FastPathCommand {
    /// Parses exact single-line plain commands. Multi-line text or free-form
    /// prose always returns `None` so it routes to the model runner.
    pub fn parse(raw: &str) -> Option<Self> {
        if raw.contains('\n') || raw.contains('\r') {
            return None;
        }
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return None;
        }
        if trimmed == "status" {
            return Some(Self::Status);
        }
        if trimmed == "watch list" {
            return Some(Self::WatchList);
        }

        let mut parts = trimmed.split_whitespace();
        let verb = parts.next()?;
        match verb {
            "ack" => {
                let ids: Vec<String> = parts.map(ToString::to_string).collect();
                if ids.is_empty() {
                    return None;
                }
                Some(Self::Ack { ids })
            }
            "answer" => {
                let target_id = parts.next()?.to_string();
                let rest = trimmed
                    .strip_prefix("answer")?
                    .trim_start()
                    .strip_prefix(&target_id)?
                    .trim();
                if rest.is_empty() {
                    return None;
                }
                Some(Self::Answer {
                    target_id,
                    answer: rest.to_string(),
                })
            }
            "approve" => {
                let draft_id = parts.next()?.to_string();
                if parts.next().is_some() {
                    return None;
                }
                Some(Self::Approve { draft_id })
            }
            "reject" => {
                let draft_id = parts.next()?.to_string();
                let reason = trimmed
                    .strip_prefix("reject")?
                    .trim_start()
                    .strip_prefix(&draft_id)?
                    .trim()
                    .to_string();
                Some(Self::Reject { draft_id, reason })
            }
            "close" => {
                let task_id = parts.next()?.to_string();
                let after_id = trimmed
                    .strip_prefix("close")?
                    .trim_start()
                    .strip_prefix(&task_id)?
                    .trim_start();
                let reason = after_id.strip_prefix("--reason")?.trim();
                if reason.is_empty() {
                    return None;
                }
                Some(Self::Close {
                    task_id,
                    reason: reason.to_string(),
                })
            }
            "dispatch" | "/candidates" => {
                let task_id = parts.next()?.to_string();
                if !crate::ids::valid_task_id(&task_id) {
                    return None;
                }
                let tokens: Vec<&str> = parts.collect();
                let mut count: Option<usize> = None;
                let mut agents = Vec::new();
                let mut models = Vec::new();
                let mut i = 0;
                if verb == "/candidates" && !tokens.is_empty() && !tokens[0].starts_with("--") {
                    count = tokens[0].parse::<usize>().ok();
                    i = 1;
                }
                while i < tokens.len() {
                    match tokens[i] {
                        "--candidates" | "-n" => {
                            i += 1;
                            if i >= tokens.len() {
                                return None;
                            }
                            count = tokens[i].parse::<usize>().ok();
                        }
                        "--agent" | "--candidate-agent" => {
                            i += 1;
                            if i >= tokens.len() {
                                return None;
                            }
                            for part in tokens[i].split(',') {
                                let p = part.trim();
                                if !p.is_empty() {
                                    agents.push(p.to_string());
                                }
                            }
                        }
                        "--model" | "--candidate-model" => {
                            i += 1;
                            if i >= tokens.len() {
                                return None;
                            }
                            for part in tokens[i].split(',') {
                                let p = part.trim();
                                if !p.is_empty() {
                                    models.push(p.to_string());
                                }
                            }
                        }
                        _ => return None,
                    }
                    i += 1;
                }
                let count = count?;
                if crate::candidates::validate_candidate_count(count).is_err() {
                    return None;
                }
                Some(Self::DispatchCandidates {
                    task_id,
                    count,
                    agents,
                    models,
                })
            }
            _ => None,
        }
    }

    /// Returns true if the command requires explicit elevated/passkey confirmation
    /// rather than unauthenticated fast-path execution.
    pub const fn requires_elevated_auth(&self) -> bool {
        matches!(self, Self::Approve { .. } | Self::Close { .. })
    }
}

// ---------------------------------------------------------------------------
// Persisted Desk Records (Store / API DTOs)
// ---------------------------------------------------------------------------

/// Persisted desk input row (`qm.desk_inputs`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DeskInput {
    pub input_id: String,
    pub thread_id: String,
    pub client_id: String,
    pub source: InputSource,
    pub mode: InputMode,
    pub lane: String,
    pub state: InputState,
    pub text_body: String,
    pub payload_sha256: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<ReplyToRef>,
    #[serde(default)]
    pub attachment_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub causation_event_id: Option<String>,
    #[serde(default)]
    pub root_correlation_id: String,
    pub causal_depth: i32,
    #[serde(default)]
    pub reconcile_note: String,
    pub admitted_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub started_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    pub updated_at: String,
}

/// Persisted desk turn row (`qm.desk_turns`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DeskTurn {
    pub turn_id: String,
    pub thread_id: String,
    pub lane: String,
    pub lane_epoch: i64,
    pub runner_kind: RunnerKind,
    pub model: String,
    pub runner_session_id: String,
    pub state: TurnState,
    pub assistant_text: String,
    pub tool_summary: Value,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub causation_event_id: Option<String>,
    #[serde(default)]
    pub root_correlation_id: String,
    pub causal_depth: i32,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub started_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
}

/// Persisted render-only stream event row (`qm.desk_stream_events`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DeskStreamEvent {
    pub seq: i64,
    pub stream_id: String,
    pub thread_id: String,
    pub kind: StreamEventKind,
    pub lane: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_id: Option<String>,
    pub payload: Value,
    pub created_at: String,
}

impl DeskStreamEvent {
    pub fn cursor(&self) -> String {
        format!("{}:{}", self.stream_id, self.seq)
    }
}

/// Resolved runtime configuration for the assistant coordinator.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct AssistantConfig {
    pub runner: RunnerKind,
    pub model: String,
    pub disposable_sessions: bool,
    pub parallel_lanes: usize,
    pub rotate_threshold_tokens: u64,
    pub context_budget_chars: usize,
    pub bind_addr: String,
    pub tailscaled_socket: String,
    pub allowed_devices: Vec<String>,
    #[serde(default)]
    pub trust_loopback_proxy_headers: bool,
    #[serde(default)]
    pub passkey_policy: crate::drafts::PasskeyPolicy,
    #[serde(default = "default_passkey_threshold")]
    pub passkey_high_risk_threshold: u8,
    #[serde(default = "default_webauthn_rp_id")]
    pub webauthn_rp_id: String,
    #[serde(default = "default_webauthn_rp_origin")]
    pub webauthn_rp_origin: String,
    #[serde(default = "default_mcp_mux_url")]
    pub mcp_mux_url: String,
    #[serde(default)]
    pub mcp_mux_env_file: Option<String>,
    #[serde(default = "default_email_adapter")]
    pub email_adapter: String,
    #[serde(default = "default_gws_bin")]
    pub gws_bin: String,
    #[serde(default = "default_gh_bin")]
    pub gh_bin: String,
    #[serde(default = "default_watch_concurrency")]
    pub watch_concurrency: usize,
    #[serde(default = "default_watch_probe_timeout_secs")]
    pub watch_probe_timeout_secs: u64,
    #[serde(default = "default_notify_cooldown_secs")]
    pub notify_cooldown_secs: u64,
    #[serde(default)]
    pub quiet_hours: Option<crate::watches::QuietHoursConfig>,
    #[serde(default = "default_notify_send_bin")]
    pub notify_send_bin: String,
    #[serde(default)]
    pub vapid_public_key: Option<String>,
    #[serde(default)]
    pub vapid_private_key_file: Option<String>,
    #[serde(default)]
    pub vapid_subject: Option<String>,
    #[serde(default)]
    pub skills_dir: Option<String>,
    #[serde(default = "default_tier2_budget_chars")]
    pub tier2_budget_chars: usize,
}

fn default_tier2_budget_chars() -> usize {
    crate::memory::DEFAULT_TIER2_BUDGET_CHARS
}

fn default_passkey_threshold() -> u8 {
    crate::drafts::DEFAULT_PASSKEY_HIGH_RISK_THRESHOLD
}

fn default_webauthn_rp_id() -> String {
    "localhost".to_string()
}

fn default_webauthn_rp_origin() -> String {
    "https://localhost:8642".to_string()
}

fn default_mcp_mux_url() -> String {
    "http://127.0.0.1:9444".to_string()
}

fn default_email_adapter() -> String {
    "gws".to_string()
}

fn default_gws_bin() -> String {
    "gws".to_string()
}

fn default_gh_bin() -> String {
    "gh".to_string()
}

fn default_watch_concurrency() -> usize {
    crate::watches::DEFAULT_WATCH_CONCURRENCY
}

fn default_watch_probe_timeout_secs() -> u64 {
    crate::watches::DEFAULT_WATCH_PROBE_TIMEOUT_SECS
}

fn default_notify_cooldown_secs() -> u64 {
    crate::watches::DEFAULT_NOTIFY_COOLDOWN_SECS
}

fn default_notify_send_bin() -> String {
    "notify-send".to_string()
}

impl Default for AssistantConfig {
    fn default() -> Self {
        Self {
            runner: RunnerKind::Agy,
            model: DEFAULT_ASSISTANT_MODEL.to_string(),
            disposable_sessions: true,
            parallel_lanes: DEFAULT_PARALLEL_LANES,
            rotate_threshold_tokens: DEFAULT_ROTATE_THRESHOLD_TOKENS,
            context_budget_chars: DEFAULT_ASSISTANT_CONTEXT_BUDGET_CHARS,
            bind_addr: DEFAULT_DESK_BIND.to_string(),
            tailscaled_socket: DEFAULT_TAILSCALED_SOCKET.to_string(),
            allowed_devices: Vec::new(),
            trust_loopback_proxy_headers: false,
            passkey_policy: crate::drafts::PasskeyPolicy::HighRisk,
            passkey_high_risk_threshold: crate::drafts::DEFAULT_PASSKEY_HIGH_RISK_THRESHOLD,
            webauthn_rp_id: default_webauthn_rp_id(),
            webauthn_rp_origin: default_webauthn_rp_origin(),
            mcp_mux_url: default_mcp_mux_url(),
            mcp_mux_env_file: None,
            email_adapter: default_email_adapter(),
            gws_bin: default_gws_bin(),
            gh_bin: default_gh_bin(),
            watch_concurrency: default_watch_concurrency(),
            watch_probe_timeout_secs: default_watch_probe_timeout_secs(),
            notify_cooldown_secs: default_notify_cooldown_secs(),
            quiet_hours: None,
            notify_send_bin: default_notify_send_bin(),
            vapid_public_key: None,
            vapid_private_key_file: None,
            vapid_subject: None,
            skills_dir: None,
            tier2_budget_chars: default_tier2_budget_chars(),
        }
    }
}

impl AssistantConfig {
    pub fn clamp_parallel_lanes(n: usize) -> usize {
        n.clamp(1, MAX_PARALLEL_LANES)
    }

    pub fn passkey_policy_config(&self) -> crate::drafts::PasskeyPolicyConfig {
        crate::drafts::PasskeyPolicyConfig::new(
            self.passkey_policy,
            self.passkey_high_risk_threshold,
        )
    }
}

#[cfg(test)]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use super::*;

    fn t(secs: u64) -> SystemTime {
        UNIX_EPOCH + Duration::from_secs(1_700_000_000 + secs)
    }

    fn sample_admit(mode: InputMode) -> AdmitInputCommand {
        AdmitInputCommand {
            input_id: "inp-001".to_string(),
            thread_id: "thr-0123456789ab".to_string(),
            client_id: "web-1".to_string(),
            source: InputSource::Operator,
            mode,
            text_body: "hello assistant".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "corr-1".to_string(),
            causal_depth: 0,
        }
    }

    #[test]
    fn input_fsm_happy_paths_normal_queue_fastpath_steer_cancel() {
        // Normal -> StartTurn -> TurnSettled
        let admitted = admit_input(sample_admit(InputMode::Normal), t(1))
            .unwrap()
            .input;
        assert_eq!(admitted.state, InputState::Admitted);

        let running = transition_input(
            &admitted,
            InputCommand::StartTurn {
                turn_id: "trn-0123456789ab".to_string(),
                lane: "main".to_string(),
                lane_epoch: 1,
            },
            t(2),
        )
        .unwrap()
        .input;
        assert_eq!(running.state, InputState::Running);
        assert_eq!(running.started_at, Some(t(2)));

        let done = transition_input(&running, InputCommand::TurnSettled, t(3))
            .unwrap()
            .input;
        assert_eq!(done.state, InputState::Completed);
        assert_eq!(done.ended_at, Some(t(3)));

        // FastPath
        let fp = transition_input(
            &admitted,
            InputCommand::RouteFastPath {
                turn_id: "code-0123456789ab".to_string(),
                lane_epoch: 1,
                main_lane_idle: true,
                auth_satisfied: true,
            },
            t(2),
        )
        .unwrap()
        .input;
        assert_eq!(fp.state, InputState::Running);
        assert_eq!(fp.turn_id.as_deref(), Some("code-0123456789ab"));

        // Queue -> OperatorCancel
        let queued = transition_input(&admitted, InputCommand::EnqueueMain, t(2))
            .unwrap()
            .input;
        assert_eq!(queued.state, InputState::Queued);
        let canceled = transition_input(&queued, InputCommand::OperatorCancel, t(3))
            .unwrap()
            .input;
        assert_eq!(canceled.state, InputState::Canceled);

        // Steer -> TurnEndedBeforeSteer -> Queued -> StartTurn -> TurnSettled
        let steering = transition_input(
            &admitted,
            InputCommand::BeginSteer {
                steered_turn_id: "trn-aaaaaaaaaaaa".to_string(),
                main_lane_state: TurnLaneState::Streaming,
                runner_supports_steer: true,
            },
            t(2),
        )
        .unwrap()
        .input;
        assert_eq!(steering.state, InputState::Steering);
        let requeued = transition_input(&steering, InputCommand::TurnEndedBeforeSteer, t(3))
            .unwrap()
            .input;
        assert_eq!(requeued.state, InputState::Queued);
        assert_eq!(requeued.turn_id, None);

        // Steer -> SteerDelivered -> Running -> Completed
        let delivered = transition_input(
            &steering,
            InputCommand::SteerDelivered {
                turn_id: "trn-aaaaaaaaaaaa".to_string(),
            },
            t(3),
        )
        .unwrap()
        .input;
        assert_eq!(delivered.state, InputState::Running);
        let finished = transition_input(&delivered, InputCommand::TurnSettled, t(4))
            .unwrap()
            .input;
        assert_eq!(finished.state, InputState::Completed);

        // Parallel enqueue
        let par_admitted = admit_input(sample_admit(InputMode::Parallel), t(1))
            .unwrap()
            .input;
        let par_queued = transition_input(
            &par_admitted,
            InputCommand::EnqueueParallel {
                lane: "parallel-1".to_string(),
            },
            t(2),
        )
        .unwrap()
        .input;
        assert_eq!(par_queued.state, InputState::Queued);
        assert_eq!(par_queued.lane, "parallel-1");
    }

    #[test]
    fn input_fsm_uncertain_invariant_never_auto_resends() {
        let admitted = admit_input(sample_admit(InputMode::Normal), t(1))
            .unwrap()
            .input;
        let running = transition_input(
            &admitted,
            InputCommand::StartTurn {
                turn_id: "trn-0123456789ab".to_string(),
                lane: "main".to_string(),
                lane_epoch: 1,
            },
            t(2),
        )
        .unwrap()
        .input;
        let uncertain = transition_input(
            &running,
            InputCommand::RunnerCrash {
                reason: "sigkill".to_string(),
            },
            t(3),
        )
        .unwrap()
        .input;
        assert_eq!(uncertain.state, InputState::Uncertain);

        // Every non-reconcile command MUST fail with InvariantViolation!
        for bad_cmd in [
            InputCommand::StartTurn {
                turn_id: "trn-bbbbbbbbbbbb".to_string(),
                lane: "main".to_string(),
                lane_epoch: 2,
            },
            InputCommand::EnqueueMain,
            InputCommand::TurnSettled,
            InputCommand::OperatorCancel,
            InputCommand::BeginSteer {
                steered_turn_id: "trn-bbbbbbbbbbbb".to_string(),
                main_lane_state: TurnLaneState::Streaming,
                runner_supports_steer: true,
            },
        ] {
            let err = transition_input(&uncertain, bad_cmd, t(4)).unwrap_err();
            assert!(matches!(err, TransitionError::InvariantViolation(_)));
        }

        // retry_new_id with the SAME input_id is refused.
        let same_id_err = transition_input(
            &uncertain,
            InputCommand::OperatorReconcile {
                action: ReconcileAction::RetryNewId,
                note: "retry".to_string(),
                new_input_id: Some(uncertain.input_id.clone()),
            },
            t(5),
        )
        .unwrap_err();
        assert!(matches!(
            same_id_err,
            TransitionError::InvariantViolation(_)
        ));

        // retry_new_id with a brand-new input_id succeeds.
        let reconciled = transition_input(
            &uncertain,
            InputCommand::OperatorReconcile {
                action: ReconcileAction::RetryNewId,
                note: "retry after crash".to_string(),
                new_input_id: Some("inp-002".to_string()),
            },
            t(6),
        )
        .unwrap();
        assert_eq!(reconciled.input.state, InputState::Reconciled);
        assert_eq!(reconciled.retry_input_id.as_deref(), Some("inp-002"));

        // Ack reconcile succeeds without new_input_id.
        let acked = transition_input(
            &uncertain,
            InputCommand::OperatorReconcile {
                action: ReconcileAction::Ack,
                note: "already landed".to_string(),
                new_input_id: None,
            },
            t(6),
        )
        .unwrap();
        assert_eq!(acked.input.state, InputState::Reconciled);
        assert_eq!(acked.retry_input_id, None);
    }

    #[test]
    fn input_fsm_rejects_illegal_transitions_and_guards() {
        // Empty input with no attachments refused.
        let mut empty = sample_admit(InputMode::Normal);
        empty.text_body = "   ".to_string();
        assert!(admit_input(empty, t(1)).is_err());

        // > 4 attachments refused.
        let mut too_many = sample_admit(InputMode::Normal);
        too_many.attachment_ids = vec!["a".into(), "b".into(), "c".into(), "d".into(), "e".into()];
        assert!(admit_input(too_many, t(1)).is_err());

        // Automated input cannot steer.
        let mut auto_cmd = sample_admit(InputMode::Normal);
        auto_cmd.source = InputSource::Automated;
        let auto_admitted = admit_input(auto_cmd, t(1)).unwrap().input;
        assert!(transition_input(
            &auto_admitted,
            InputCommand::BeginSteer {
                steered_turn_id: "trn-0123456789ab".to_string(),
                main_lane_state: TurnLaneState::Streaming,
                runner_supports_steer: true,
            },
            t(2),
        )
        .is_err());

        // Steer refused when runner doesn't support steering (agy).
        let admitted = admit_input(sample_admit(InputMode::Normal), t(1))
            .unwrap()
            .input;
        assert!(transition_input(
            &admitted,
            InputCommand::BeginSteer {
                steered_turn_id: "trn-0123456789ab".to_string(),
                main_lane_state: TurnLaneState::Streaming,
                runner_supports_steer: false,
            },
            t(2),
        )
        .is_err());

        // Fast-path refused when lane not idle or auth missing.
        assert!(transition_input(
            &admitted,
            InputCommand::RouteFastPath {
                turn_id: "code-0123456789ab".to_string(),
                lane_epoch: 1,
                main_lane_idle: false,
                auth_satisfied: true,
            },
            t(2),
        )
        .is_err());
        assert!(transition_input(
            &admitted,
            InputCommand::RouteFastPath {
                turn_id: "code-0123456789ab".to_string(),
                lane_epoch: 1,
                main_lane_idle: true,
                auth_satisfied: false,
            },
            t(2),
        )
        .is_err());

        // Completed input cannot transition further.
        let running = transition_input(
            &admitted,
            InputCommand::StartTurn {
                turn_id: "trn-0123456789ab".to_string(),
                lane: "main".to_string(),
                lane_epoch: 1,
            },
            t(2),
        )
        .unwrap()
        .input;
        let done = transition_input(&running, InputCommand::TurnSettled, t(3))
            .unwrap()
            .input;
        assert!(transition_input(&done, InputCommand::OperatorCancel, t(4)).is_err());
    }

    #[test]
    fn turn_lane_fsm_lifecycle_and_pid_fencing_recovery() {
        let lane = TurnLaneAggregate::new("main");
        assert_eq!(lane.state, TurnLaneState::Idle);
        assert_eq!(lane.lane_epoch, 0);

        let assembling = transition_turn_lane(
            &lane,
            TurnLaneCommand::BeginAssemble {
                turn_id: "trn-0123456789ab".to_string(),
                input_id: "inp-1".to_string(),
            },
            t(1),
        )
        .unwrap()
        .lane;
        assert_eq!(assembling.state, TurnLaneState::AssemblingContext);
        assert_eq!(assembling.lane_epoch, 1);

        let fence = RunnerProcessFence {
            pid: 4242,
            start_time_ticks: 987654,
        };
        let streaming = transition_turn_lane(
            &assembling,
            TurnLaneCommand::BeginStreaming {
                runner_fence: Some(fence),
            },
            t(2),
        )
        .unwrap()
        .lane;
        assert_eq!(streaming.state, TurnLaneState::Streaming);

        let tool_wait = transition_turn_lane(
            &streaming,
            TurnLaneCommand::EnterToolWait {
                tool_name: "read_file".to_string(),
            },
            t(3),
        )
        .unwrap()
        .lane;
        assert_eq!(tool_wait.state, TurnLaneState::ToolWait);

        // Wrong tool name rejected.
        assert!(transition_turn_lane(
            &tool_wait,
            TurnLaneCommand::ExitToolWait {
                tool_name: "other_tool".to_string(),
            },
            t(4),
        )
        .is_err());

        let back_streaming = transition_turn_lane(
            &tool_wait,
            TurnLaneCommand::ExitToolWait {
                tool_name: "read_file".to_string(),
            },
            t(4),
        )
        .unwrap()
        .lane;
        assert_eq!(back_streaming.state, TurnLaneState::Streaming);

        let settling = transition_turn_lane(&back_streaming, TurnLaneCommand::BeginSettling, t(5))
            .unwrap()
            .lane;
        assert_eq!(settling.state, TurnLaneState::Settling);

        // Cannot rotate while queue is non-empty.
        assert!(transition_turn_lane(
            &settling,
            TurnLaneCommand::BeginRotating { queue_empty: false },
            t(6),
        )
        .is_err());

        let rotating = transition_turn_lane(
            &settling,
            TurnLaneCommand::BeginRotating { queue_empty: true },
            t(6),
        )
        .unwrap()
        .lane;
        let idle = transition_turn_lane(&rotating, TurnLaneCommand::FinishRotating, t(7))
            .unwrap()
            .lane;
        assert_eq!(idle.state, TurnLaneState::Idle);
        assert_eq!(idle.lane_epoch, 1);

        // Uncertain recovery requires exact PID/start-time fence confirmation!
        let uncertain = transition_turn_lane(
            &streaming,
            TurnLaneCommand::MarkUncertain {
                reason: "child died".to_string(),
            },
            t(8),
        )
        .unwrap()
        .lane;
        assert_eq!(uncertain.state, TurnLaneState::Uncertain);

        // Without exit confirmation -> error.
        assert!(transition_turn_lane(
            &uncertain,
            TurnLaneCommand::RecoverToIdle { exited_fence: None },
            t(9),
        )
        .is_err());

        // Wrong PID/ticks -> error.
        assert!(transition_turn_lane(
            &uncertain,
            TurnLaneCommand::RecoverToIdle {
                exited_fence: Some(RunnerProcessFence {
                    pid: 4242,
                    start_time_ticks: 111,
                }),
            },
            t(9),
        )
        .is_err());

        // Exact matching PID/ticks -> recovered to Idle.
        let recovered = transition_turn_lane(
            &uncertain,
            TurnLaneCommand::RecoverToIdle {
                exited_fence: Some(fence),
            },
            t(10),
        )
        .unwrap()
        .lane;
        assert_eq!(recovered.state, TurnLaneState::Idle);
        assert_eq!(recovered.runner_fence, None);
    }

    #[test]
    fn thread_fsm_fencing_and_runner_switch() {
        let thr = ThreadAggregate {
            thread_id: "thr-0123456789ab".to_string(),
            title: "Main".to_string(),
            stream_id: "str-0123456789ab".to_string(),
            runner_kind: RunnerKind::Agy,
            model: DEFAULT_ASSISTANT_MODEL.to_string(),
            lane_epoch: 0,
        };
        assert!(transition_thread(
            &thr,
            ThreadCommand::AdvanceLaneEpoch { expected_epoch: 9 },
            t(1),
        )
        .is_err());
        let adv = transition_thread(
            &thr,
            ThreadCommand::AdvanceLaneEpoch { expected_epoch: 0 },
            t(1),
        )
        .unwrap();
        assert_eq!(adv.new_lane_epoch, 1);

        assert!(transition_thread(
            &adv.thread,
            ThreadCommand::SetRunner {
                runner_kind: RunnerKind::Pi,
                model: "claude".to_string(),
                lane_is_idle: false,
            },
            t(2),
        )
        .is_err());
        assert!(transition_thread(
            &adv.thread,
            ThreadCommand::SetRunner {
                runner_kind: RunnerKind::FastPath,
                model: String::new(),
                lane_is_idle: true,
            },
            t(2),
        )
        .is_err());
        let switched = transition_thread(
            &adv.thread,
            ThreadCommand::SetRunner {
                runner_kind: RunnerKind::Pi,
                model: "anthropic/claude-sonnet".to_string(),
                lane_is_idle: true,
            },
            t(2),
        )
        .unwrap()
        .thread;
        assert_eq!(switched.runner_kind, RunnerKind::Pi);
    }

    #[test]
    fn carry_ring_bounds_and_foldback_drain() {
        let mut ring = CarryRing::default();
        for i in 0..5 {
            ring.push_operator(CarryExchange {
                input_id: format!("inp-{i}"),
                turn_id: format!("trn-00000000000{i}"),
                user_text: "x".repeat(5_000),
                assistant_text: "y".repeat(5_000),
                completed_at: "2026-12-25T00:00:00Z".to_string(),
            });
        }
        assert_eq!(ring.operator_exchanges.len(), MAX_CARRY_OPERATOR_EXCHANGES);
        assert_eq!(ring.operator_exchanges[0].input_id, "inp-2");
        assert!(ring.operator_exchanges[0].user_text.len() <= MAX_CARRY_EXCHANGE_BYTES);

        ring.push_foldback(ParallelFoldback {
            input_id: "inp-p1".to_string(),
            turn_id: "trn-abcdef012345".to_string(),
            lane: "parallel-1".to_string(),
            prompt_summary: "check ci".to_string(),
            assistant_summary: "all green".to_string(),
            completed_at: "2026-12-25T00:01:00Z".to_string(),
        });
        assert_eq!(ring.pending_foldbacks.len(), 1);
        let drained = ring.drain_foldbacks();
        assert_eq!(drained.len(), 1);
        assert!(ring.pending_foldbacks.is_empty());
    }

    #[test]
    fn fast_path_command_parser_exact_single_line() {
        assert_eq!(
            FastPathCommand::parse("status"),
            Some(FastPathCommand::Status)
        );
        assert_eq!(
            FastPathCommand::parse("watch list"),
            Some(FastPathCommand::WatchList)
        );
        assert_eq!(
            FastPathCommand::parse("ack inp-1 inp-2"),
            Some(FastPathCommand::Ack {
                ids: vec!["inp-1".into(), "inp-2".into()]
            })
        );
        assert_eq!(
            FastPathCommand::parse("answer dec-0123456789ab ship it now"),
            Some(FastPathCommand::Answer {
                target_id: "dec-0123456789ab".into(),
                answer: "ship it now".into()
            })
        );
        assert_eq!(
            FastPathCommand::parse("approve drf-0123456789ab"),
            Some(FastPathCommand::Approve {
                draft_id: "drf-0123456789ab".into()
            })
        );
        assert_eq!(
            FastPathCommand::parse("close t-abc123 --reason verified green"),
            Some(FastPathCommand::Close {
                task_id: "t-abc123".into(),
                reason: "verified green".into()
            })
        );
        // Multi-line or prose never triggers fast-path.
        assert_eq!(FastPathCommand::parse("status\nplease"), None);
        assert_eq!(FastPathCommand::parse("status of the build?"), None);
        assert_eq!(FastPathCommand::parse("ack"), None);
    }

    #[test]
    fn stream_cursor_round_trip() {
        let cur = StreamCursor::parse("str-0123456789ab:42").unwrap();
        assert_eq!(cur.stream_id, "str-0123456789ab");
        assert_eq!(cur.seq, 42);
        assert_eq!(cur.to_string(), "str-0123456789ab:42");
        assert!(StreamCursor::parse("bad:42").is_err());
        assert!(StreamCursor::parse("str-0123456789ab:-1").is_err());
    }
}
