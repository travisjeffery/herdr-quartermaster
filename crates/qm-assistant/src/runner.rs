//! Harness-agnostic [`AssistantRunner`] trait, streaming events, session info,
//! PID/start-time fencing helper, and output secret redaction.

use std::fmt;
use std::sync::Arc;

use async_trait::async_trait;
use qm_core::{RunnerKind, RunnerProcessFence};
use serde::{Deserialize, Serialize};
use tokio::sync::mpsc;

/// Errors returned by [`AssistantRunner`] implementations.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RunnerError {
    Spawn(String),
    Io(String),
    Protocol(String),
    Crashed {
        reason: String,
        exited_fence: Option<RunnerProcessFence>,
    },
    Timeout(String),
    Unsupported(String),
    Aborted(String),
}

impl fmt::Display for RunnerError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Spawn(msg) => write!(f, "runner spawn failed: {msg}"),
            Self::Io(msg) => write!(f, "runner I/O error: {msg}"),
            Self::Protocol(msg) => write!(f, "runner protocol error: {msg}"),
            Self::Crashed { reason, .. } => write!(f, "runner crashed: {reason}"),
            Self::Timeout(msg) => write!(f, "runner timed out: {msg}"),
            Self::Unsupported(msg) => write!(f, "unsupported runner operation: {msg}"),
            Self::Aborted(msg) => write!(f, "runner turn aborted: {msg}"),
        }
    }
}

impl std::error::Error for RunnerError {}

/// Request payload dispatched to an [`AssistantRunner`] for one turn.
#[derive(Debug, Clone)]
pub struct RunnerTurnRequest {
    pub turn_id: String,
    pub input_id: String,
    pub lane: String,
    pub system_prompt: String,
    pub user_prompt: String,
    pub model: String,
}

/// Summary of one tool call observed during a turn.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RunnerToolRecord {
    pub tool_name: String,
    pub ok: bool,
    pub summary: String,
}

/// Streaming events emitted by an [`AssistantRunner`] during a turn.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RunnerEvent {
    SessionStarted {
        session_id: String,
        model: String,
        fence: Option<RunnerProcessFence>,
    },
    ThinkingDelta(String),
    TextDelta(String),
    ToolStart {
        tool_name: String,
        summary: String,
    },
    ToolEnd {
        tool_name: String,
        ok: bool,
        summary: String,
    },
    TurnFinished {
        assistant_text: String,
        input_tokens: i64,
        output_tokens: i64,
        session_id: Option<String>,
    },
    Notice(String),
}

/// Final settled outcome returned by [`AssistantRunner::run_turn`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunnerTurnOutcome {
    pub assistant_text: String,
    pub tools: Vec<RunnerToolRecord>,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub session_id: Option<String>,
}

/// Live session metadata reported by an [`AssistantRunner`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RunnerSessionInfo {
    pub runner_kind: RunnerKind,
    pub model: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fence: Option<RunnerProcessFence>,
    pub supports_steering: bool,
    pub alive: bool,
}

/// Snapshot returned by `get_state` on runners that support inspection.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct RunnerStateSnapshot {
    pub busy: bool,
    pub queued_count: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_id: Option<String>,
}

/// Harness-agnostic model runner interface implemented by [`crate::AgyStreamRunner`],
/// [`crate::PiRpcRunner`], and deterministic/mock test runners.
#[async_trait]
pub trait AssistantRunner: Send + Sync {
    /// Returns the runner kind (`agy` or `pi`).
    fn kind(&self) -> RunnerKind;

    /// Returns true if this runner supports mid-turn steering.
    fn supports_steering(&self) -> bool {
        self.kind().supports_steering()
    }

    /// Returns current runner session metadata and process fence.
    async fn session_info(&self) -> RunnerSessionInfo;

    /// Runs a single turn to completion, streaming [`RunnerEvent`]s through `event_tx`.
    async fn run_turn(
        &self,
        req: RunnerTurnRequest,
        event_tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError>;

    /// Attempts to steer a currently running turn (`pi --mode rpc` only).
    /// Returns `Ok(true)` if steering was accepted into the active runner queue.
    async fn steer(&self, _text: &str) -> Result<bool, RunnerError> {
        Err(RunnerError::Unsupported(format!(
            "runner {} does not support mid-turn steering",
            self.kind()
        )))
    }

    /// Inspects runner state (`get_state`).
    async fn get_state(&self) -> Result<RunnerStateSnapshot, RunnerError> {
        let info = self.session_info().await;
        Ok(RunnerStateSnapshot {
            busy: false,
            queued_count: 0,
            session_id: info.session_id,
        })
    }

    /// Reclaims any undelivered steering messages after a turn settles (`clear_queue`).
    async fn clear_queue(&self) -> Result<Vec<String>, RunnerError> {
        Ok(Vec::new())
    }

    /// Aborts any in-flight turn on the runner cleanly.
    async fn abort(&self) -> Result<(), RunnerError>;

    /// Rotates the runner to a fresh disposable session, confirming the previous
    /// child exited and returning its [`RunnerProcessFence`] if one was running.
    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError>;

    /// Spawns an isolated short-lived runner instance for a `/parallel` lane.
    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError>;
}

/// Reads Linux `/proc/<pid>/stat` field 22 (`starttime` in clock ticks since boot)
/// to form a PID-reuse-safe [`RunnerProcessFence`].
pub fn read_proc_start_time_ticks(pid: u32) -> Option<u64> {
    let raw = std::fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
    // Field 2 (comm) is wrapped in parentheses and may contain spaces; split after last ')'.
    let after_comm = raw.rsplit_once(')')?.1;
    // After ') ', fields start at index 3 (state=0, ppid=1, ..., starttime=19).
    let field = after_comm.split_whitespace().nth(19)?;
    field.parse::<u64>().ok()
}

/// Redacts sensitive token shapes (`qm_sess_<hex>`, `Bearer <token>`) before
/// text is persisted to `qm.desk_stream_events` or `qm.desk_turns`.
pub fn redact_secrets(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if input[i..].starts_with("qm_sess_") {
            let start = i + "qm_sess_".len();
            let mut end = start;
            while end < bytes.len() && bytes[end].is_ascii_hexdigit() {
                end += 1;
            }
            if end - start >= 16 {
                out.push_str("[REDACTED_QM_SESSION_TOKEN]");
                i = end;
                continue;
            }
        }
        if input[i..].starts_with("Bearer ") || input[i..].starts_with("bearer ") {
            let start = i + 7;
            let mut end = start;
            while end < bytes.len()
                && !bytes[end].is_ascii_whitespace()
                && !matches!(bytes[end], b'"' | b'\'' | b',' | b'}' | b')')
            {
                end += 1;
            }
            if end - start >= 12 {
                out.push_str("Bearer [REDACTED]");
                i = end;
                continue;
            }
        }
        let ch = input[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn redact_secrets_strips_session_tokens_and_bearer_headers() {
        let tok = format!("qm_sess_{}", "ab".repeat(32));
        let text = format!("token={tok} auth=\"Bearer secret_token_1234567890\" ok");
        let redacted = redact_secrets(&text);
        assert!(!redacted.contains(&tok));
        assert!(!redacted.contains("secret_token_1234567890"));
        assert!(redacted.contains("[REDACTED_QM_SESSION_TOKEN]"));
        assert!(redacted.contains("Bearer [REDACTED]"));
    }

    #[test]
    fn read_proc_start_time_ticks_reads_current_process() {
        let pid = std::process::id();
        let ticks = read_proc_start_time_ticks(pid);
        assert!(ticks.is_some());
    }
}
