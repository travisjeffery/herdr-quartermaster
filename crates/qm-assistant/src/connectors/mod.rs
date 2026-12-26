//! Isolated connector plane for executing human-approved drafts and performing
//! read-only `SendUncertain` verification checks.
//!
//! Security boundaries:
//! - Strict upstream allowlist: `"admitter"` is unconditionally refused at
//!   construction AND at call time.
//! - Supervisor-held bearer tokens live inside [`ZeroizedSecret`] and are never
//!   printed, serialized, or passed to worker panes.
//! - Tests always inject fake/mock transports or [`CommandRunner`] implementations
//!   and NEVER send real Slack messages, emails, GitHub writes, or Linear/Notion writes.

pub mod github;
pub mod gmail;
pub mod mcp_mux;

use std::collections::HashMap;
use std::fmt;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use qm_core::{DraftAction, DraftConnector};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use zeroize::Zeroize;

pub use github::{GithubConnector, GithubConnectorConfig};
pub use gmail::{
    DryRunEmailAdapter, EmailAdapter, EmailMessage, GmailConnector, GwsEmailAdapter, GwsEmailConfig,
};
pub use mcp_mux::{
    is_forbidden_upstream, validate_allowed_upstream, LinearConnector, LoopbackHttpMcpTransport,
    McpMuxClient, McpMuxConfig, McpMuxTransport, NotionConnector, SlackConnector,
    ALLOWED_MCP_UPSTREAMS, FORBIDDEN_MCP_UPSTREAMS,
};

/// Zeroized wrapper for supervisor-held secrets (e.g. `mcp-mux` bearer token).
/// `Debug` and `Display` always emit `[REDACTED]` and memory is wiped on drop.
#[derive(Clone)]
pub struct ZeroizedSecret {
    inner: String,
}

impl Drop for ZeroizedSecret {
    fn drop(&mut self) {
        self.inner.zeroize();
    }
}

impl ZeroizedSecret {
    pub fn new(raw: impl Into<String>) -> Self {
        Self { inner: raw.into() }
    }

    pub fn expose(&self) -> &str {
        &self.inner
    }

    pub fn is_empty(&self) -> bool {
        self.inner.is_empty()
    }
}

impl fmt::Debug for ZeroizedSecret {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("[REDACTED]")
    }
}

impl fmt::Display for ZeroizedSecret {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("[REDACTED]")
    }
}

/// Errors raised while constructing or invoking a connector.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ConnectorError {
    /// Upstream is explicitly forbidden (`"admitter"`).
    ForbiddenUpstream(String),
    /// Upstream is not present in the configured allowlist.
    UpstreamNotAllowed(String),
    /// Malformed or non-loopback configuration URL.
    InvalidConfig(String),
    /// Invalid draft payload fields.
    InvalidPayload(String),
    /// Underlying transport or CLI error.
    Transport(String),
}

impl fmt::Display for ConnectorError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::ForbiddenUpstream(u) => {
                write!(
                    f,
                    "forbidden upstream {u:?}: admitter is strictly disallowed"
                )
            }
            Self::UpstreamNotAllowed(u) => {
                write!(f, "upstream {u:?} is not in the connector allowlist")
            }
            Self::InvalidConfig(msg) => write!(f, "invalid connector config: {msg}"),
            Self::InvalidPayload(msg) => write!(f, "invalid draft payload: {msg}"),
            Self::Transport(msg) => write!(f, "connector transport error: {msg}"),
        }
    }
}

impl std::error::Error for ConnectorError {}

/// Outcome of executing an approved draft against an external connector.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum ConnectorDeliveryOutcome {
    /// External system confirmed delivery with an ID/URL/2xx response.
    Delivered {
        external_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        external_url: Option<String>,
        summary: String,
        raw_response: Value,
    },
    /// Deterministic pre-delivery failure (4xx validation, auth, head-sha mismatch).
    DefiniteFailure {
        message: String,
        retryable_after_edit: bool,
    },
    /// Ambiguous outcome (timeout after write, 5xx, broken pipe) -> `SendUncertain`.
    AmbiguousFailure { message: String },
}

/// Outcome of a read-only connector verification check for a `SendUncertain` draft.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum ConnectorVerifyOutcome {
    /// Read-only check confirmed the message/action actually landed externally.
    ConfirmedSent {
        external_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        external_url: Option<String>,
        summary: String,
        raw_response: Value,
    },
    /// Read-only check confirmed the message/action is absent externally.
    ConfirmedNotSent { detail: String },
    /// Read-only check could not conclusively prove presence or absence.
    StillUncertain { detail: String },
}

/// Execution + read-only verification interface implemented by each external connector.
#[async_trait]
pub trait ExternalConnector: Send + Sync {
    fn connector_kind(&self) -> DraftConnector;

    /// Executes an already-approved draft (called only by [`crate::DraftExecutor`]
    /// after acquiring the exclusive lease and writing the write-ahead idempotency key).
    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome;

    /// Read-only check used to reconcile a `SendUncertain` draft without resending.
    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome;
}

/// Output captured from running an external CLI command (`gh`, `gws`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CommandOutput {
    pub status_code: i32,
    pub stdout: String,
    pub stderr: String,
    pub timed_out: bool,
}

/// Abstraction over subprocess invocation so CLI connectors (`gh`, `gws`) are
/// fully testable with fakes and never execute real external writes during tests.
#[async_trait]
pub trait CommandRunner: Send + Sync {
    async fn run(
        &self,
        program: &str,
        args: &[String],
        timeout: Duration,
    ) -> Result<CommandOutput, String>;
}

/// Production [`CommandRunner`] backed by `tokio::process::Command`.
#[derive(Debug, Default, Clone, Copy)]
pub struct TokioCommandRunner;

#[async_trait]
impl CommandRunner for TokioCommandRunner {
    async fn run(
        &self,
        program: &str,
        args: &[String],
        timeout: Duration,
    ) -> Result<CommandOutput, String> {
        let fut = tokio::process::Command::new(program)
            .args(args)
            .kill_on_drop(true)
            .output();
        match tokio::time::timeout(timeout, fut).await {
            Ok(Ok(out)) => Ok(CommandOutput {
                status_code: out.status.code().unwrap_or(-1),
                stdout: String::from_utf8_lossy(&out.stdout).into_owned(),
                stderr: String::from_utf8_lossy(&out.stderr).into_owned(),
                timed_out: false,
            }),
            Ok(Err(e)) => Err(format!("spawn {program}: {e}")),
            Err(_) => Ok(CommandOutput {
                status_code: -1,
                stdout: String::new(),
                stderr: format!("command {program} timed out after {}s", timeout.as_secs()),
                timed_out: true,
            }),
        }
    }
}

/// Registry of enabled external connectors enforcing the strict allowlist.
#[derive(Default, Clone)]
pub struct ConnectorRegistry {
    connectors: HashMap<DraftConnector, Arc<dyn ExternalConnector>>,
}

impl ConnectorRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn register(&mut self, connector: Arc<dyn ExternalConnector>) {
        self.connectors
            .insert(connector.connector_kind(), connector);
    }

    pub fn get(&self, kind: DraftConnector) -> Option<Arc<dyn ExternalConnector>> {
        self.connectors.get(&kind).cloned()
    }

    /// Resolves a connector by raw string name, explicitly refusing `"admitter"`.
    pub fn resolve_by_name(
        &self,
        name: &str,
    ) -> Result<Arc<dyn ExternalConnector>, ConnectorError> {
        if is_forbidden_upstream(name) {
            return Err(ConnectorError::ForbiddenUpstream(name.trim().to_string()));
        }
        let kind = DraftConnector::parse(name)
            .map_err(|_| ConnectorError::UpstreamNotAllowed(name.trim().to_string()))?;
        self.get(kind)
            .ok_or_else(|| ConnectorError::UpstreamNotAllowed(kind.as_str().to_string()))
    }
}
