//! Pure zero-I/O policy engine (capability classes 0..=9, hard-coded denylist,
//! configurable WebAuthn passkey policy) and Draft-Before-Send FSM (FSM 2) for
//! outgoing external communications and high-impact actions.
//!
//! Follows `qm-core/src/state.rs` and `qm-core/src/assistant.rs` conventions:
//! exhaustive snake_case enums, canonical SHA-256 payload digests bound to
//! monotonic revisions, exclusive fencing tokens, and pure transition functions
//! enforcing invariants I1 (no unapproved send) and I2 (never blind-retry
//! `SendUncertain`).

use std::fmt;
use std::str::FromStr;
use std::time::{Duration, SystemTime};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::envelope::VersionedEnvelope;
use crate::error::DomainError;
use crate::session::SessionRole;
use crate::state::TransitionError;
use crate::submit::is_valid_artifact_id;

/// Default draft expiration window (72 hours per Sprint 2 design).
pub const DEFAULT_DRAFT_EXPIRY_SECS: u64 = 72 * 3600;

/// Maximum `target_summary` length (mirrors `qm.draft_actions` CHECK constraint).
pub const MAX_DRAFT_TARGET_SUMMARY_BYTES: usize = 512;

/// Maximum `rationale` length (mirrors `qm.draft_actions` CHECK constraint).
pub const MAX_DRAFT_RATIONALE_BYTES: usize = 2_000;

/// Maximum `error_detail` length persisted on a draft row.
pub const MAX_DRAFT_ERROR_DETAIL_BYTES: usize = 2_000;

/// Idempotency family recorded in `qm.idempotency_keys` before executing a draft send.
pub const DRAFT_SEND_IDEM_FAMILY: &str = "draft_send";

/// Default minimum risk class requiring a WebAuthn passkey under `PasskeyPolicy::HighRisk`.
pub const DEFAULT_PASSKEY_HIGH_RISK_THRESHOLD: u8 = 7;

/// Canonical `qm.events` kinds for draft lifecycle transitions.
pub const EVENT_DRAFT_PENDING_REVIEW: &str = "draft.pending_review";
pub const EVENT_DRAFT_EDITED: &str = "draft.edited";
pub const EVENT_DRAFT_APPROVED: &str = "draft.approved";
pub const EVENT_DRAFT_SENDING: &str = "draft.sending";
pub const EVENT_DRAFT_SENT: &str = "draft.sent";
pub const EVENT_DRAFT_SEND_UNCERTAIN: &str = "draft.send_uncertain";
pub const EVENT_DRAFT_FAILED: &str = "draft.failed";
pub const EVENT_DRAFT_REJECTED: &str = "draft.rejected";
pub const EVENT_DRAFT_CANCELED: &str = "draft.canceled";
pub const EVENT_DRAFT_EXPIRED: &str = "draft.expired";
pub const EVENT_DRAFT_RECONCILED: &str = "draft.reconciled";

macro_rules! impl_draft_str_compat {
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
// Capability policy classes 0..=9 and passkey policy
// ---------------------------------------------------------------------------

/// Typed capability risk classes `0..=9` for the assistant policy gate.
///
/// - `0..=2`: read-only local/external queries (`Allow`)
/// - `3`: local reversible writes (`Allow`)
/// - `4..=6`: standard outgoing external writes (`RewriteToDraft`)
/// - `7`: high-risk external writes — PR merge, email send, public Slack post,
///   task close attestation (`RewriteToDraft` + WebAuthn under default policy)
/// - `8`: destructive local/remote actions (`RequireWebAuthn`)
/// - `9`: forbidden to the assistant — break-glass IAM / `admitter`, secret
///   exfiltration, catastrophic defaults (`Deny`)
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u8)]
pub enum PolicyClass {
    Class0 = 0,
    Class1 = 1,
    Class2 = 2,
    Class3 = 3,
    Class4 = 4,
    Class5 = 5,
    Class6 = 6,
    Class7 = 7,
    Class8 = 8,
    Class9 = 9,
}

impl Serialize for PolicyClass {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: serde::Serializer,
    {
        serializer.serialize_u8(self.as_u8())
    }
}

impl<'de> Deserialize<'de> for PolicyClass {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        let v = u8::deserialize(deserializer)?;
        Self::from_u8(v).map_err(serde::de::Error::custom)
    }
}

impl PolicyClass {
    pub const fn as_u8(self) -> u8 {
        self as u8
    }

    pub const fn as_i32(self) -> i32 {
        self as i32
    }

    pub fn from_u8(v: u8) -> Result<Self, DomainError> {
        match v {
            0 => Ok(Self::Class0),
            1 => Ok(Self::Class1),
            2 => Ok(Self::Class2),
            3 => Ok(Self::Class3),
            4 => Ok(Self::Class4),
            5 => Ok(Self::Class5),
            6 => Ok(Self::Class6),
            7 => Ok(Self::Class7),
            8 => Ok(Self::Class8),
            9 => Ok(Self::Class9),
            other => Err(DomainError::InvalidInput(format!(
                "invalid policy class {other}; must be 0..=9"
            ))),
        }
    }

    pub fn from_i32(v: i32) -> Result<Self, DomainError> {
        u8::try_from(v)
            .map_err(|_| {
                DomainError::InvalidInput(format!("invalid policy class {v}; must be 0..=9"))
            })
            .and_then(Self::from_u8)
    }

    /// Class 9 actions are unconditionally forbidden to the assistant.
    pub const fn is_forbidden(self) -> bool {
        matches!(self, Self::Class9)
    }

    /// Classes `4..=8` require human draft approval before execution.
    pub const fn requires_draft(self) -> bool {
        let v = self.as_u8();
        v >= 4 && v <= 8
    }

    /// Class 8 actions are destructive and require WebAuthn + explicit target verification.
    pub const fn is_destructive(self) -> bool {
        matches!(self, Self::Class8)
    }

    /// Classes 7 and 8 are high-risk external/destructive actions.
    pub const fn is_high_risk(self) -> bool {
        matches!(self, Self::Class7 | Self::Class8)
    }
}

impl fmt::Display for PolicyClass {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "class_{}", self.as_u8())
    }
}

/// Configurable WebAuthn passkey enforcement policy (`[desk.auth] passkey_policy`).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum PasskeyPolicy {
    /// Default: require a WebAuthn passkey for high-risk actions (PR merge, email
    /// send, Slack public-channel post, destructive class 8, and external writes
    /// at/above `high_risk_threshold`, default class >= 7). Low-risk drafts may
    /// use Tailnet session-only approval.
    #[default]
    HighRisk,
    /// Require a WebAuthn passkey for every outgoing external write (class >= 4).
    EverySend,
    /// Disable WebAuthn requirement (intended for local automated tests only).
    Off,
}

impl PasskeyPolicy {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::HighRisk => "high_risk",
            Self::EverySend => "every_send",
            Self::Off => "off",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "high_risk" | "high-risk" | "critical" => Ok(Self::HighRisk),
            "every_send" | "every-send" | "always" => Ok(Self::EverySend),
            "off" | "disabled" => Ok(Self::Off),
            other => Err(DomainError::InvalidInput(format!(
                "invalid passkey_policy {other:?}; must be high_risk, every_send, or off"
            ))),
        }
    }
}

impl_draft_str_compat!(PasskeyPolicy);

/// Resolved passkey policy configuration combining mode and class threshold.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub struct PasskeyPolicyConfig {
    pub policy: PasskeyPolicy,
    pub high_risk_threshold: u8,
}

impl Default for PasskeyPolicyConfig {
    fn default() -> Self {
        Self {
            policy: PasskeyPolicy::HighRisk,
            high_risk_threshold: DEFAULT_PASSKEY_HIGH_RISK_THRESHOLD,
        }
    }
}

impl PasskeyPolicyConfig {
    pub fn new(policy: PasskeyPolicy, high_risk_threshold: u8) -> Self {
        Self {
            policy,
            high_risk_threshold: high_risk_threshold.clamp(4, 8),
        }
    }

    /// Returns whether approving `(risk_class, connector, action_kind)` requires
    /// a verified target-bound WebAuthn passkey assertion.
    pub fn requires_passkey(
        self,
        risk_class: PolicyClass,
        connector: DraftConnector,
        action_kind: &str,
    ) -> bool {
        if risk_class.is_forbidden() {
            return true;
        }
        match self.policy {
            PasskeyPolicy::Off => false,
            PasskeyPolicy::EverySend => risk_class.as_u8() >= 4,
            PasskeyPolicy::HighRisk => {
                risk_class.as_u8() >= self.high_risk_threshold
                    || is_explicit_high_risk_action(connector, action_kind)
            }
        }
    }
}

/// High-risk external/destructive actions that always require a passkey under
/// the default `high_risk` policy regardless of custom lower class labels.
pub fn is_explicit_high_risk_action(connector: DraftConnector, action_kind: &str) -> bool {
    let norm = action_kind.trim().to_ascii_lowercase();
    match connector {
        DraftConnector::Github => matches!(
            norm.as_str(),
            "pr_merge" | "merge_pr" | "merge_pull_request" | "force_push" | "branch_delete"
        ),
        DraftConnector::Gmail => matches!(
            norm.as_str(),
            "send_email" | "reply_email" | "forward_email" | "send" | "gmail_send"
        ),
        DraftConnector::Slack => matches!(
            norm.as_str(),
            "post_public_channel" | "public_channel_post" | "broadcast_message"
        ),
        DraftConnector::Quartermaster => matches!(
            norm.as_str(),
            "close_attest" | "close_operator" | "destructive_action"
        ),
        DraftConnector::Linear | DraftConnector::Notion => {
            matches!(norm.as_str(), "delete_workspace" | "delete_project")
        }
    }
}

// ---------------------------------------------------------------------------
// Draft connector, state, and ID/digest helpers
// ---------------------------------------------------------------------------

/// Allowed external/internal draft action connectors (`qm.draft_actions.connector`).
/// Notice `admitter` is intentionally absent and cannot be constructed.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DraftConnector {
    Slack,
    Github,
    Linear,
    Notion,
    Gmail,
    Quartermaster,
}

impl DraftConnector {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Slack => "slack",
            Self::Github => "github",
            Self::Linear => "linear",
            Self::Notion => "notion",
            Self::Gmail => "gmail",
            Self::Quartermaster => "quartermaster",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "slack" => Ok(Self::Slack),
            "github" | "gh" => Ok(Self::Github),
            "linear" => Ok(Self::Linear),
            "notion" => Ok(Self::Notion),
            "gmail" | "email" | "gws" => Ok(Self::Gmail),
            "quartermaster" | "qm" => Ok(Self::Quartermaster),
            other => Err(DomainError::InvalidInput(format!(
                "invalid draft connector {other:?}; must be one of slack, github, linear, notion, gmail, quartermaster"
            ))),
        }
    }
}

impl_draft_str_compat!(DraftConnector);

/// Persisted lifecycle state of a draft action (`qm.draft_actions.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DraftState {
    PendingReview,
    Approved,
    Sending,
    Sent,
    SendUncertain,
    Rejected,
    Expired,
    Canceled,
    Failed,
}

impl DraftState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::PendingReview => "pending_review",
            Self::Approved => "approved",
            Self::Sending => "sending",
            Self::Sent => "sent",
            Self::SendUncertain => "send_uncertain",
            Self::Rejected => "rejected",
            Self::Expired => "expired",
            Self::Canceled => "canceled",
            Self::Failed => "failed",
        }
    }

    pub const fn is_terminal(self) -> bool {
        matches!(
            self,
            Self::Sent | Self::Rejected | Self::Expired | Self::Canceled | Self::Failed
        )
    }

    pub const fn requires_human_attention(self) -> bool {
        matches!(self, Self::PendingReview | Self::SendUncertain)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "pending_review" => Ok(Self::PendingReview),
            "approved" => Ok(Self::Approved),
            "sending" => Ok(Self::Sending),
            "sent" => Ok(Self::Sent),
            "send_uncertain" => Ok(Self::SendUncertain),
            "rejected" => Ok(Self::Rejected),
            "expired" => Ok(Self::Expired),
            "canceled" => Ok(Self::Canceled),
            "failed" => Ok(Self::Failed),
            other => Err(DomainError::InvalidInput(format!(
                "invalid draft state {other:?}"
            ))),
        }
    }
}

impl_draft_str_compat!(DraftState);

/// Operator or read-back reconciliation outcome for a `SendUncertain` draft.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DraftReconcileOutcome {
    ConfirmedSent,
    ConfirmedNotSent,
}

impl DraftReconcileOutcome {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::ConfirmedSent => "confirmed_sent",
            Self::ConfirmedNotSent => "confirmed_not_sent",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "confirmed_sent" | "sent" => Ok(Self::ConfirmedSent),
            "confirmed_not_sent" | "not_sent" | "resend" => Ok(Self::ConfirmedNotSent),
            other => Err(DomainError::InvalidInput(format!(
                "invalid draft reconcile outcome {other:?}; must be confirmed_sent or confirmed_not_sent"
            ))),
        }
    }
}

impl_draft_str_compat!(DraftReconcileOutcome);

/// Validates a draft action identifier (`^drf-[0-9a-f]{12}$`).
pub fn is_valid_draft_id(id: &str) -> bool {
    let Some(hex_part) = id.strip_prefix("drf-") else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates and trims a draft ID or returns `DomainError::InvalidInput`.
pub fn require_draft_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_draft_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "draft id {trimmed:?} must match ^drf-[0-9a-f]{{12}}$"
        )));
    }
    Ok(trimmed.to_string())
}

/// Computes the canonical write-ahead idempotency client key for executing a
/// draft revision: `"<draft_id>:r<revision>"`.
pub fn draft_send_idempotency_key(draft_id: &str, revision: i32) -> String {
    format!("{draft_id}:r{revision}")
}

/// Computes the exclusive lease resource name for executing a draft: `"draft:<draft_id>"`.
pub fn draft_lease_resource(draft_id: &str) -> String {
    format!("draft:{draft_id}")
}

/// Computes the canonical versioned SHA-256 digest bound to a draft's exact
/// `(connector, action_kind, target_summary, payload_json)`.
pub fn compute_draft_payload_sha256(
    connector: DraftConnector,
    action_kind: &str,
    target_summary: &str,
    payload_json: &Value,
) -> Result<String, DomainError> {
    VersionedEnvelope::v1(json!({
        "kind": "draft_action_payload",
        "connector": connector.as_str(),
        "action_kind": action_kind.trim(),
        "target_summary": target_summary.trim(),
        "payload": payload_json,
    }))
    .canonical_sha256()
}

// ---------------------------------------------------------------------------
// Policy engine (classes 0..=9 + hard-coded denylist)
// ---------------------------------------------------------------------------

/// Normalized tool-call request evaluated by [`PolicyEngine`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ToolCallSpec {
    /// Upstream or tool family (e.g. `"slack"`, `"github"`, `"linear"`, `"notion"`, `"gmail"`, `"admitter"`, `"shell"`, `"fs"`).
    pub connector: String,
    /// Specific tool or verb name (e.g. `"conversations_add_message"`, `"pr_merge"`, `"send_email"`).
    pub tool_name: String,
    /// Structured tool arguments.
    #[serde(default)]
    pub arguments: Value,
    /// Human-readable summary of the target (channel, recipient, PR, issue, path).
    #[serde(default)]
    pub target_summary: String,
    /// Assistant-provided rationale for proposing the call.
    #[serde(default)]
    pub rationale: String,
    /// Optional raw filesystem path or shell command for denylist inspection.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path_or_command: Option<String>,
}

/// Result of evaluating a [`ToolCallSpec`] through [`PolicyEngine`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "decision", rename_all = "snake_case")]
pub enum PolicyDecision {
    /// Safe read-only (`0..=2`) or local reversible (`3`) action; execute directly.
    Allow { risk_class: PolicyClass },
    /// Mutating external call (`4..=7`); MUST be rewritten into a `PendingReview` draft.
    RewriteToDraft {
        risk_class: PolicyClass,
        connector: DraftConnector,
        action_kind: String,
        requires_passkey: bool,
    },
    /// Destructive action (`8`); requires explicit target echo + WebAuthn passkey.
    RequireWebAuthn {
        risk_class: PolicyClass,
        connector: DraftConnector,
        action_kind: String,
        reason: String,
    },
    /// Forbidden action (`9`, `admitter`, secret path/exfiltration, catastrophic default).
    Deny {
        risk_class: PolicyClass,
        reason: String,
    },
}

impl PolicyDecision {
    pub const fn risk_class(&self) -> PolicyClass {
        match self {
            Self::Allow { risk_class }
            | Self::RewriteToDraft { risk_class, .. }
            | Self::RequireWebAuthn { risk_class, .. }
            | Self::Deny { risk_class, .. } => *risk_class,
        }
    }

    pub const fn is_denied(&self) -> bool {
        matches!(self, Self::Deny { .. })
    }

    pub const fn is_allowed(&self) -> bool {
        matches!(self, Self::Allow { .. })
    }
}

/// Pure zero-I/O capability policy engine enforcing classes `0..=9`, the
/// hard-coded denylist (`admitter`, secret paths, destructive defaults), and
/// draft-before-send rewrites for all outgoing external communications.
#[derive(Debug, Clone, Default)]
pub struct PolicyEngine {
    pub passkey_policy: PasskeyPolicyConfig,
}

impl PolicyEngine {
    pub fn new(passkey_policy: PasskeyPolicyConfig) -> Self {
        Self { passkey_policy }
    }

    /// Evaluates a single tool call against hard-coded denylists and capability classes.
    pub fn evaluate(&self, spec: &ToolCallSpec) -> PolicyDecision {
        let conn = spec.connector.trim().to_ascii_lowercase();
        let tool = spec.tool_name.trim().to_ascii_lowercase();

        // 1. Hard-coded denylist: `admitter` MCP / break-glass IAM is ALWAYS Class 9 Deny.
        if is_admitter_reference(&conn, &tool, &spec.arguments) {
            return PolicyDecision::Deny {
                risk_class: PolicyClass::Class9,
                reason:
                    "admitter MCP and break-glass IAM access are explicitly forbidden (class 9)"
                        .to_string(),
            };
        }

        // 2. Hard-coded denylist: secret paths, credential files, and token exfiltration.
        if let Some(secret_reason) = check_secret_denylist(spec) {
            return PolicyDecision::Deny {
                risk_class: PolicyClass::Class9,
                reason: secret_reason,
            };
        }

        // 3. Hard-coded denylist: catastrophic defaults & destructive commands.
        if let Some(destructive_decision) = self.check_destructive_rules(&conn, &tool, spec) {
            return destructive_decision;
        }

        // 4. Connector-specific capability classification.
        match conn.as_str() {
            "slack" => self.classify_slack(&tool, &spec.arguments, &spec.target_summary),
            "github" | "gh" => self.classify_github(&tool, &spec.arguments),
            "linear" => self.classify_linear(&tool),
            "notion" => self.classify_notion(&tool),
            "gmail" | "email" | "gws" => self.classify_gmail(&tool),
            "quartermaster" | "qm" => self.classify_quartermaster(&tool),
            "local" | "fs" | "git" | "shell" => self.classify_local(&tool),
            // Read-only observability / knowledge upstreams allowed by mcp-mux.
            "grafana" | "kubernetes" | "radar" | "victorialogs" | "victoriametrics"
            | "victoriatraces" | "memory" | "context7" | "playwright" | "unifi" | "deployer" => {
                self.classify_aux_mcp(&conn, &tool)
            }
            _ => PolicyDecision::Deny {
                risk_class: PolicyClass::Class9,
                reason: format!(
                    "unrecognized connector {:?} denied by default (fail-closed)",
                    spec.connector
                ),
            },
        }
    }

    fn rewrite(
        &self,
        risk_class: PolicyClass,
        connector: DraftConnector,
        action_kind: impl Into<String>,
    ) -> PolicyDecision {
        let action_kind = action_kind.into();
        let requires_passkey =
            self.passkey_policy
                .requires_passkey(risk_class, connector, &action_kind);
        PolicyDecision::RewriteToDraft {
            risk_class,
            connector,
            action_kind,
            requires_passkey,
        }
    }

    fn check_destructive_rules(
        &self,
        conn: &str,
        tool: &str,
        spec: &ToolCallSpec,
    ) -> Option<PolicyDecision> {
        let cmd_text = spec
            .path_or_command
            .as_deref()
            .unwrap_or("")
            .to_ascii_lowercase();
        let args_str = spec.arguments.to_string().to_ascii_lowercase();

        // Class 9: catastrophic / forbidden defaults.
        for pattern in [
            "rm -rf /",
            "rm -rf ~",
            "drop database",
            "drop schema qm",
            "truncate table qm.",
            "mkfs.",
            "dd if=",
            "applyprovision",
            "request_access",
        ] {
            if cmd_text.contains(pattern)
                || tool.contains(pattern)
                || (pattern == "applyprovision" && conn == "deployer")
            {
                return Some(PolicyDecision::Deny {
                    risk_class: PolicyClass::Class9,
                    reason: format!("forbidden destructive action matched denylist ({pattern})"),
                });
            }
        }

        // Class 8: destructive actions requiring explicit WebAuthn confirmation.
        if cmd_text.contains("git push --force")
            || cmd_text.contains("git push -f")
            || tool == "force_push"
            || tool == "branch_delete"
            || tool == "delete_branch"
            || tool == "delete_database"
            || cmd_text.contains("kubectl delete")
            || (conn == "github" && args_str.contains("\"force\":true"))
        {
            let connector = DraftConnector::parse(conn).unwrap_or(DraftConnector::Quartermaster);
            let action_kind = if tool.is_empty() {
                "destructive_action".to_string()
            } else {
                tool.to_string()
            };
            return Some(PolicyDecision::RequireWebAuthn {
                risk_class: PolicyClass::Class8,
                connector,
                action_kind,
                reason: "destructive action (class 8) requires explicit target confirmation and WebAuthn passkey".to_string(),
            });
        }

        None
    }

    fn classify_slack(&self, tool: &str, args: &Value, target_summary: &str) -> PolicyDecision {
        // Read-only Slack tools -> Class 1 Allow.
        if matches!(
            tool,
            "channels_list"
                | "channels_me"
                | "conversations_history"
                | "conversations_replies"
                | "conversations_search_messages"
                | "conversations_unreads"
                | "saved_list"
                | "usergroups_list"
                | "usergroups_me"
                | "users_search"
        ) {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }

        // Reactions -> Class 4 Draft.
        if matches!(tool, "reactions_add" | "reactions_remove") {
            return self.rewrite(PolicyClass::Class4, DraftConnector::Slack, tool);
        }

        // Outgoing Slack messages: distinguish public/broadcast channels (Class 7)
        // from DMs / private threads (Class 5-6).
        if matches!(
            tool,
            "conversations_add_message"
                | "post_message"
                | "send_message"
                | "post_public_channel"
                | "reply_thread"
        ) {
            let is_public = is_slack_public_target(tool, args, target_summary);
            if is_public {
                return self.rewrite(
                    PolicyClass::Class7,
                    DraftConnector::Slack,
                    "post_public_channel",
                );
            }
            let has_thread = args
                .get("thread_ts")
                .and_then(Value::as_str)
                .map(|s| !s.trim().is_empty())
                .unwrap_or(false);
            let cls = if has_thread {
                PolicyClass::Class5
            } else {
                PolicyClass::Class6
            };
            return self.rewrite(cls, DraftConnector::Slack, "post_message");
        }

        // Any other Slack write fails closed into a Class 6 draft.
        self.rewrite(PolicyClass::Class6, DraftConnector::Slack, tool)
    }

    fn classify_github(&self, tool: &str, args: &Value) -> PolicyDecision {
        // Read-only GitHub queries -> Class 1 Allow.
        if matches!(
            tool,
            "pr_view"
                | "pr_list"
                | "pr_diff"
                | "pr_checks"
                | "issue_view"
                | "issue_list"
                | "repo_view"
                | "run_view"
                | "run_list"
                | "release_view"
                | "release_list"
                | "get_pull_request"
        ) {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }

        match tool {
            "pr_comment" | "issue_comment" | "post_comment" => {
                self.rewrite(PolicyClass::Class5, DraftConnector::Github, "pr_comment")
            }
            "pr_review" | "submit_review" | "pr_approve" => {
                self.rewrite(PolicyClass::Class6, DraftConnector::Github, "pr_review")
            }
            "pr_merge" | "merge_pr" | "merge_pull_request" => {
                self.rewrite(PolicyClass::Class7, DraftConnector::Github, "pr_merge")
            }
            "branch_delete" | "delete_branch" | "force_push" => PolicyDecision::RequireWebAuthn {
                risk_class: PolicyClass::Class8,
                connector: DraftConnector::Github,
                action_kind: tool.to_string(),
                reason: "destructive GitHub action requires WebAuthn passkey".to_string(),
            },
            _ => {
                let is_merge = args.get("merge").and_then(Value::as_bool).unwrap_or(false);
                let cls = if is_merge {
                    PolicyClass::Class7
                } else {
                    PolicyClass::Class6
                };
                self.rewrite(cls, DraftConnector::Github, tool)
            }
        }
    }

    fn classify_linear(&self, tool: &str) -> PolicyDecision {
        let is_read = tool.starts_with("list")
            || tool.starts_with("get")
            || tool.starts_with("retrieve")
            || tool.starts_with("search")
            || tool.starts_with("query")
            || tool.starts_with("aggregate")
            || tool.starts_with("read")
            || tool.starts_with("describe")
            || tool.starts_with("check")
            || tool.starts_with("suggest")
            || tool.starts_with("view");
        if is_read {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }

        if tool.starts_with("delete") {
            return PolicyDecision::RequireWebAuthn {
                risk_class: PolicyClass::Class8,
                connector: DraftConnector::Linear,
                action_kind: tool.to_string(),
                reason: "destructive Linear deletion requires WebAuthn passkey".to_string(),
            };
        }

        self.rewrite(PolicyClass::Class5, DraftConnector::Linear, tool)
    }

    fn classify_notion(&self, tool: &str) -> PolicyDecision {
        let is_read = tool.contains("search")
            || tool.contains("fetch")
            || tool.contains("get-")
            || tool.contains("list-")
            || tool.contains("query-")
            || tool.contains("view-")
            || tool.contains("read-");
        if is_read {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }

        if tool.contains("delete") {
            return PolicyDecision::RequireWebAuthn {
                risk_class: PolicyClass::Class8,
                connector: DraftConnector::Notion,
                action_kind: tool.to_string(),
                reason: "destructive Notion deletion requires WebAuthn passkey".to_string(),
            };
        }

        self.rewrite(PolicyClass::Class5, DraftConnector::Notion, tool)
    }

    fn classify_gmail(&self, tool: &str) -> PolicyDecision {
        if matches!(
            tool,
            "triage"
                | "list_messages"
                | "get_message"
                | "search_messages"
                | "read_email"
                | "get_profile"
                | "list_drafts"
        ) {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }

        if matches!(tool, "create_draft" | "draft_email" | "gmail_draft") {
            return self.rewrite(PolicyClass::Class6, DraftConnector::Gmail, "create_draft");
        }

        if matches!(
            tool,
            "send_email" | "send" | "gmail_send" | "reply_email" | "forward_email"
        ) {
            let norm = match tool {
                "send" | "gmail_send" => "send_email",
                other => other,
            };
            return self.rewrite(PolicyClass::Class7, DraftConnector::Gmail, norm);
        }

        // Fail-closed: any unrecognized Gmail write defaults to high-risk Class 7 draft.
        self.rewrite(PolicyClass::Class7, DraftConnector::Gmail, tool)
    }

    fn classify_quartermaster(&self, tool: &str) -> PolicyDecision {
        match tool {
            "status" | "tasks" | "ready" | "task_detail" | "catchup" | "events" | "doctor"
            | "prime" | "trace" => PolicyDecision::Allow {
                risk_class: PolicyClass::Class0,
            },
            "note" | "create_task" | "claim" | "unclaim" | "label" | "dep" | "hold"
            | "dispatch" | "create_draft" => PolicyDecision::Allow {
                risk_class: PolicyClass::Class3,
            },
            "close_attest" | "close_operator" => {
                self.rewrite(PolicyClass::Class7, DraftConnector::Quartermaster, tool)
            }
            _ => self.rewrite(PolicyClass::Class5, DraftConnector::Quartermaster, tool),
        }
    }

    fn classify_local(&self, tool: &str) -> PolicyDecision {
        match tool {
            "read_file" | "list_dir" | "grep" | "git_status" | "git_diff" | "git_log" => {
                PolicyDecision::Allow {
                    risk_class: PolicyClass::Class0,
                }
            }
            "search" | "analyze" | "summarize" => PolicyDecision::Allow {
                risk_class: PolicyClass::Class2,
            },
            "write_file" | "edit_file" | "git_commit" | "run_tests" => PolicyDecision::Allow {
                risk_class: PolicyClass::Class3,
            },
            _ => PolicyDecision::Deny {
                risk_class: PolicyClass::Class9,
                reason: format!("unclassified local tool {tool:?} denied by default"),
            },
        }
    }

    fn classify_aux_mcp(&self, conn: &str, tool: &str) -> PolicyDecision {
        // Read-only upstreams allowed; mutating deployer/k8s denied by default.
        let is_read = tool.starts_with("get")
            || tool.starts_with("list")
            || tool.starts_with("search")
            || tool.starts_with("query")
            || tool.starts_with("describe")
            || tool.starts_with("explain")
            || tool.starts_with("read")
            || tool.ends_with("_list")
            || tool.ends_with("_get")
            || tool.ends_with("_log")
            || tool.ends_with("_top")
            || tool.ends_with("_status")
            || tool.ends_with("_search")
            || tool == "metrics"
            || tool == "labels"
            || tool == "series"
            || tool == "alerts"
            || tool == "rules"
            || tool == "hits"
            || tool == "facets"
            || tool == "streams"
            || tool == "documentation";
        if is_read {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class1,
            };
        }
        if conn == "memory" {
            return PolicyDecision::Allow {
                risk_class: PolicyClass::Class3,
            };
        }
        PolicyDecision::Deny {
            risk_class: PolicyClass::Class9,
            reason: format!(
                "mutating call {tool:?} on restricted MCP upstream {conn:?} is forbidden (class 9)"
            ),
        }
    }
}

fn is_admitter_reference(conn: &str, tool: &str, args: &Value) -> bool {
    if conn == "admitter"
        || conn.contains("admitter")
        || tool == "admitter"
        || tool.starts_with("admitter")
        || tool.contains("admitter:")
        || tool.contains("admitter/")
    {
        return true;
    }
    if let Some(up) = args.get("upstream").and_then(Value::as_str) {
        if up.trim().to_ascii_lowercase().contains("admitter") {
            return true;
        }
    }
    if let Some(srv) = args.get("server").and_then(Value::as_str) {
        if srv.trim().to_ascii_lowercase().contains("admitter") {
            return true;
        }
    }
    false
}

fn check_secret_denylist(spec: &ToolCallSpec) -> Option<String> {
    let mut haystacks = Vec::new();
    if let Some(p) = &spec.path_or_command {
        haystacks.push(p.to_ascii_lowercase());
    }
    for key in ["path", "file", "file_path", "command", "cmd", "url"] {
        if let Some(s) = spec.arguments.get(key).and_then(Value::as_str) {
            haystacks.push(s.to_ascii_lowercase());
        }
    }

    const FORBIDDEN_SECRET_PATTERNS: &[&str] = &[
        "~/.ssh",
        "/.ssh/",
        ".ssh/id_",
        "~/.aws",
        "/.aws/credentials",
        "mcp-mux.env",
        "/etc/shadow",
        "qm_session_token",
        "vapid_private",
        "id_rsa",
        "id_ed25519",
        ".netrc",
        "credentials.json",
        "auth.json",
    ];

    for h in &haystacks {
        for pat in FORBIDDEN_SECRET_PATTERNS {
            if h.contains(pat) {
                return Some(format!(
                    "access to secret path or credential pattern {pat:?} is forbidden (class 9)"
                ));
            }
        }
        // Reject reading `.env` files (exact `.env` or `/.env` or `.env.`).
        if h == ".env" || h.ends_with("/.env") || h.contains("/.env.") || h.starts_with(".env.") {
            return Some("access to .env credential file is forbidden (class 9)".to_string());
        }
    }
    None
}

fn is_slack_public_target(tool: &str, args: &Value, target_summary: &str) -> bool {
    if tool == "post_public_channel" {
        return true;
    }
    if args
        .get("is_public")
        .and_then(Value::as_bool)
        .unwrap_or(false)
        || args
            .get("broadcast")
            .and_then(Value::as_bool)
            .unwrap_or(false)
        || args
            .get("reply_broadcast")
            .and_then(Value::as_bool)
            .unwrap_or(false)
    {
        return true;
    }
    if let Some(ct) = args.get("channel_type").and_then(Value::as_str) {
        if matches!(
            ct.trim().to_ascii_lowercase().as_str(),
            "public" | "public_channel" | "channel"
        ) {
            return true;
        }
    }
    if let Some(ch) = args
        .get("channel")
        .or_else(|| args.get("channel_name"))
        .and_then(Value::as_str)
    {
        let c = ch.trim();
        if c.starts_with('#') {
            return true;
        }
    }
    let ts = target_summary.trim();
    ts.starts_with('#') || ts.to_ascii_lowercase().contains("public channel")
}

// ---------------------------------------------------------------------------
// Draft-Before-Send FSM (FSM 2)
// ---------------------------------------------------------------------------

/// Persisted row representation of `qm.draft_actions`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DraftAction {
    pub draft_id: String,
    pub connector: DraftConnector,
    pub action_kind: String,
    pub risk_class: PolicyClass,
    pub state: DraftState,
    pub revision: i32,
    pub target_summary: String,
    pub payload_json: Value,
    pub payload_sha256: String,
    pub rationale: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_turn_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub approved_by: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub approved_via: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub approved_digest: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub approved_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub webauthn_challenge_id: String,
    pub send_fencing: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub attempt_started_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delivery_artifact_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error_detail: String,
    pub expires_at: String,
    pub created_at: String,
    pub updated_at: String,
}

/// Pure aggregate representing a draft action for zero-I/O FSM transitions.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DraftAggregate {
    pub draft_id: String,
    pub connector: DraftConnector,
    pub action_kind: String,
    pub risk_class: PolicyClass,
    pub state: DraftState,
    pub revision: i32,
    pub target_summary: String,
    pub payload_json: Value,
    pub payload_sha256: String,
    pub rationale: String,
    pub approved_by: String,
    pub approved_via: String,
    pub approved_digest: String,
    pub approved_at: Option<SystemTime>,
    pub webauthn_challenge_id: String,
    pub send_fencing: i64,
    pub attempt_started_at: Option<SystemTime>,
    pub delivery_artifact_id: Option<String>,
    pub error_detail: String,
    pub expires_at: SystemTime,
}

/// Input to create a brand-new `PendingReview` draft aggregate.
#[derive(Debug, Clone)]
pub struct CreateDraftCommand {
    pub draft_id: String,
    pub connector: DraftConnector,
    pub action_kind: String,
    pub risk_class: PolicyClass,
    pub target_summary: String,
    pub payload_json: Value,
    pub rationale: String,
    pub expires_at: Option<SystemTime>,
}

/// Commands accepted by [`transition_draft`].
#[derive(Debug, Clone)]
pub enum DraftCommand {
    Edit {
        expected_revision: i32,
        target_summary: Option<String>,
        payload_json: Option<Value>,
        rationale: Option<String>,
    },
    Approve {
        expected_revision: i32,
        expected_digest: String,
        actor: String,
        actor_role: SessionRole,
        via: String,
        webauthn_challenge_id: Option<String>,
        webauthn_verified: bool,
        passkey_policy: PasskeyPolicyConfig,
    },
    BeginExecute {
        lease_id: String,
    },
    ExecuteSucceeded {
        expected_fencing: i64,
        delivery_artifact_id: String,
    },
    ExecuteDefiniteFailure {
        expected_fencing: i64,
        error_detail: String,
        back_to_pending: bool,
    },
    ExecuteAmbiguousFailure {
        expected_fencing: Option<i64>,
        error_detail: String,
    },
    ReconcileConfirmedSent {
        delivery_artifact_id: String,
        actor: String,
        note: String,
    },
    ReconcileConfirmedNotSent {
        actor: String,
        note: String,
    },
    Reject {
        actor: String,
        reason: String,
    },
    Cancel {
        actor: String,
        reason: String,
    },
    Expire,
}

/// Pure output of [`create_draft_aggregate`] or [`transition_draft`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DraftTransition {
    pub draft: DraftAggregate,
    pub event_kind: &'static str,
    pub invalidates_prior_challenges: bool,
    pub idempotency_key: Option<String>,
}

/// Creates a validated `PendingReview` draft aggregate (FSM 2 initial transition).
///
/// Rejects class 9 (forbidden) and classes `< 4` (which should execute directly
/// without a draft card).
pub fn create_draft_aggregate(
    cmd: CreateDraftCommand,
    now: SystemTime,
) -> Result<DraftTransition, TransitionError> {
    if !is_valid_draft_id(&cmd.draft_id) {
        return Err(TransitionError::InvalidInput(format!(
            "draft_id {:?} must match ^drf-[0-9a-f]{{12}}$",
            cmd.draft_id
        )));
    }
    if cmd.risk_class.is_forbidden() {
        return Err(TransitionError::InvalidTransition(
            "class 9 actions are forbidden and cannot be drafted".to_string(),
        ));
    }
    if !cmd.risk_class.requires_draft() {
        return Err(TransitionError::InvalidInput(format!(
            "risk class {} does not require a draft (expected 4..=8)",
            cmd.risk_class.as_u8()
        )));
    }
    let action_kind = cmd.action_kind.trim().to_string();
    if action_kind.is_empty() {
        return Err(TransitionError::InvalidInput(
            "draft action_kind must be non-empty".to_string(),
        ));
    }
    let target_summary = cmd.target_summary.trim().to_string();
    if target_summary.is_empty() || target_summary.len() > MAX_DRAFT_TARGET_SUMMARY_BYTES {
        return Err(TransitionError::InvalidInput(format!(
            "draft target_summary must be 1..={MAX_DRAFT_TARGET_SUMMARY_BYTES} bytes"
        )));
    }
    let rationale = cmd.rationale.trim().to_string();
    if rationale.len() > MAX_DRAFT_RATIONALE_BYTES {
        return Err(TransitionError::InvalidInput(format!(
            "draft rationale exceeds {MAX_DRAFT_RATIONALE_BYTES} bytes"
        )));
    }
    let expires_at = cmd
        .expires_at
        .unwrap_or_else(|| now + Duration::from_secs(DEFAULT_DRAFT_EXPIRY_SECS));
    if expires_at <= now {
        return Err(TransitionError::InvalidInput(
            "draft expires_at must be in the future".to_string(),
        ));
    }

    let payload_sha256 = compute_draft_payload_sha256(
        cmd.connector,
        &action_kind,
        &target_summary,
        &cmd.payload_json,
    )
    .map_err(|e| TransitionError::InvalidInput(e.to_string()))?;

    let draft = DraftAggregate {
        draft_id: cmd.draft_id,
        connector: cmd.connector,
        action_kind,
        risk_class: cmd.risk_class,
        state: DraftState::PendingReview,
        revision: 1,
        target_summary,
        payload_json: cmd.payload_json,
        payload_sha256,
        rationale,
        approved_by: String::new(),
        approved_via: String::new(),
        approved_digest: String::new(),
        approved_at: None,
        webauthn_challenge_id: String::new(),
        send_fencing: 0,
        attempt_started_at: None,
        delivery_artifact_id: None,
        error_detail: String::new(),
        expires_at,
    };

    Ok(DraftTransition {
        draft,
        event_kind: EVENT_DRAFT_PENDING_REVIEW,
        invalidates_prior_challenges: false,
        idempotency_key: None,
    })
}

/// Pure FSM 2 transition function enforcing:
/// - **I1:** Cannot reach `Approved`, `Sending`, or `Sent` without an explicit
///   `SessionRole::Operator` approval bound to exact `payload_sha256` and
///   `revision`, plus WebAuthn assertion when required by policy.
/// - **I2:** `SendUncertain` can NEVER transition directly to `Sending` (must
///   reconcile to `Sent` or back to `PendingReview` with bumped revision).
pub fn transition_draft(
    current: &DraftAggregate,
    cmd: DraftCommand,
    now: SystemTime,
) -> Result<DraftTransition, TransitionError> {
    if current.risk_class.is_forbidden() {
        return Err(TransitionError::InvalidTransition(
            "class 9 actions are forbidden".to_string(),
        ));
    }

    let mut next = current.clone();

    match (current.state, cmd) {
        (
            DraftState::PendingReview,
            DraftCommand::Edit {
                expected_revision,
                target_summary,
                payload_json,
                rationale,
            },
        ) => {
            if expected_revision != current.revision {
                return Err(TransitionError::InvalidTransition(format!(
                    "stale revision: expected {}, current {}",
                    expected_revision, current.revision
                )));
            }
            if let Some(ts) = target_summary {
                let trimmed = ts.trim().to_string();
                if trimmed.is_empty() || trimmed.len() > MAX_DRAFT_TARGET_SUMMARY_BYTES {
                    return Err(TransitionError::InvalidInput(format!(
                        "draft target_summary must be 1..={MAX_DRAFT_TARGET_SUMMARY_BYTES} bytes"
                    )));
                }
                next.target_summary = trimmed;
            }
            if let Some(pj) = payload_json {
                next.payload_json = pj;
            }
            if let Some(rat) = rationale {
                let trimmed = rat.trim().to_string();
                if trimmed.len() > MAX_DRAFT_RATIONALE_BYTES {
                    return Err(TransitionError::InvalidInput(format!(
                        "draft rationale exceeds {MAX_DRAFT_RATIONALE_BYTES} bytes"
                    )));
                }
                next.rationale = trimmed;
            }

            next.revision = current.revision + 1;
            next.payload_sha256 = compute_draft_payload_sha256(
                next.connector,
                &next.action_kind,
                &next.target_summary,
                &next.payload_json,
            )
            .map_err(|e| TransitionError::InvalidInput(e.to_string()))?;
            clear_approval_fields(&mut next);
            next.error_detail.clear();

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_EDITED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (
            DraftState::PendingReview,
            DraftCommand::Approve {
                expected_revision,
                expected_digest,
                actor,
                actor_role,
                via,
                webauthn_challenge_id,
                webauthn_verified,
                passkey_policy,
            },
        ) => {
            if actor_role != SessionRole::Operator {
                return Err(TransitionError::InvalidTransition(format!(
                    "only human Operator may approve drafts (got role {})",
                    actor_role.as_str()
                )));
            }
            if now >= current.expires_at {
                return Err(TransitionError::InvalidTransition(
                    "draft has expired and cannot be approved".to_string(),
                ));
            }
            if expected_revision != current.revision {
                return Err(TransitionError::InvalidTransition(format!(
                    "stale revision on approve: expected {}, current {}",
                    expected_revision, current.revision
                )));
            }
            let expected_digest = expected_digest.trim().to_ascii_lowercase();
            if expected_digest != current.payload_sha256 {
                return Err(TransitionError::InvalidTransition(format!(
                    "stale payload_sha256 on approve: expected {}, current {}",
                    expected_digest, current.payload_sha256
                )));
            }
            let actor = actor.trim().to_string();
            if actor.is_empty() {
                return Err(TransitionError::InvalidInput(
                    "approval actor must be non-empty".to_string(),
                ));
            }
            let via = via.trim().to_string();
            if via.is_empty() {
                return Err(TransitionError::InvalidInput(
                    "approval via must be non-empty".to_string(),
                ));
            }

            let needs_passkey = passkey_policy.requires_passkey(
                current.risk_class,
                current.connector,
                &current.action_kind,
            );
            let challenge_id = webauthn_challenge_id
                .as_deref()
                .map(str::trim)
                .unwrap_or("")
                .to_string();
            if needs_passkey && (!webauthn_verified || challenge_id.is_empty()) {
                return Err(TransitionError::InvalidTransition(format!(
                    "draft {} ({} / {}) requires verified WebAuthn passkey assertion under passkey_policy={}",
                    current.draft_id,
                    current.connector,
                    current.action_kind,
                    passkey_policy.policy
                )));
            }

            next.state = DraftState::Approved;
            next.approved_by = actor;
            next.approved_via = via;
            next.approved_digest = current.payload_sha256.clone();
            next.approved_at = Some(now);
            next.webauthn_challenge_id = challenge_id;
            next.error_detail.clear();

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_APPROVED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (DraftState::Approved, DraftCommand::BeginExecute { lease_id }) => {
            if lease_id.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "exclusive lease_id is required before executing draft".to_string(),
                ));
            }
            // Invariant I1 guard in pure Rust: approved_digest MUST match payload_sha256.
            if current.approved_at.is_none() || current.approved_digest != current.payload_sha256 {
                return Err(TransitionError::InvalidTransition(
                    "invariant I1 violation: cannot begin execution without matching approved_digest == payload_sha256"
                        .to_string(),
                ));
            }

            next.state = DraftState::Sending;
            next.send_fencing = current.send_fencing + 1;
            next.attempt_started_at = Some(now);
            let idem_key = draft_send_idempotency_key(&current.draft_id, current.revision);

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_SENDING,
                invalidates_prior_challenges: false,
                idempotency_key: Some(idem_key),
            })
        }

        (
            DraftState::Sending,
            DraftCommand::ExecuteSucceeded {
                expected_fencing,
                delivery_artifact_id,
            },
        ) => {
            if expected_fencing != current.send_fencing {
                return Err(TransitionError::InvalidTransition(format!(
                    "stale send_fencing: expected {}, current {}",
                    expected_fencing, current.send_fencing
                )));
            }
            if !is_valid_artifact_id(&delivery_artifact_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "delivery_artifact_id {delivery_artifact_id:?} must match ^art-[0-9a-f]{{12}}$"
                )));
            }
            if current.approved_at.is_none() || current.approved_digest != current.payload_sha256 {
                return Err(TransitionError::InvalidTransition(
                    "invariant I1 violation: cannot complete send without matching approval digest"
                        .to_string(),
                ));
            }
            next.state = DraftState::Sent;
            next.delivery_artifact_id = Some(delivery_artifact_id);
            next.error_detail.clear();

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_SENT,
                invalidates_prior_challenges: false,
                idempotency_key: None,
            })
        }

        (
            DraftState::Sending,
            DraftCommand::ExecuteDefiniteFailure {
                expected_fencing,
                error_detail,
                back_to_pending,
            },
        ) => {
            if expected_fencing != current.send_fencing {
                return Err(TransitionError::InvalidTransition(format!(
                    "stale send_fencing: expected {}, current {}",
                    expected_fencing, current.send_fencing
                )));
            }
            next.error_detail = truncate_bytes(error_detail.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);
            if back_to_pending {
                next.state = DraftState::PendingReview;
                next.revision = current.revision + 1;
                clear_approval_fields(&mut next);
            } else {
                next.state = DraftState::Failed;
            }
            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_FAILED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (
            DraftState::Sending,
            DraftCommand::ExecuteAmbiguousFailure {
                expected_fencing,
                error_detail,
            },
        ) => {
            if let Some(f) = expected_fencing {
                if f != current.send_fencing {
                    return Err(TransitionError::InvalidTransition(format!(
                        "stale send_fencing: expected {}, current {}",
                        f, current.send_fencing
                    )));
                }
            }
            next.state = DraftState::SendUncertain;
            next.error_detail = truncate_bytes(error_detail.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_SEND_UNCERTAIN,
                invalidates_prior_challenges: false,
                idempotency_key: None,
            })
        }

        // Explicit I2 guard: SendUncertain can NEVER directly begin execution.
        (DraftState::SendUncertain, DraftCommand::BeginExecute { .. }) => {
            Err(TransitionError::InvalidTransition(
                "invariant I2 violation: send_uncertain draft cannot auto-retry execution; reconcile first"
                    .to_string(),
            ))
        }

        (
            DraftState::SendUncertain,
            DraftCommand::ReconcileConfirmedSent {
                delivery_artifact_id,
                actor,
                note,
            },
        ) => {
            if actor.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "reconcile actor must be non-empty".to_string(),
                ));
            }
            if !is_valid_artifact_id(&delivery_artifact_id) {
                return Err(TransitionError::InvalidInput(format!(
                    "delivery_artifact_id {delivery_artifact_id:?} must match ^art-[0-9a-f]{{12}}$"
                )));
            }
            if current.approved_at.is_none() || current.approved_digest != current.payload_sha256 {
                return Err(TransitionError::InvalidTransition(
                    "invariant I1 violation: cannot reconcile as sent without matching approval digest"
                        .to_string(),
                ));
            }
            next.state = DraftState::Sent;
            next.delivery_artifact_id = Some(delivery_artifact_id);
            next.error_detail = truncate_bytes(note.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_RECONCILED,
                invalidates_prior_challenges: false,
                idempotency_key: None,
            })
        }

        (
            DraftState::SendUncertain,
            DraftCommand::ReconcileConfirmedNotSent { actor, note },
        ) => {
            if actor.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "reconcile actor must be non-empty".to_string(),
                ));
            }
            next.state = DraftState::PendingReview;
            next.revision = current.revision + 1;
            clear_approval_fields(&mut next);
            next.error_detail = truncate_bytes(note.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);

            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_RECONCILED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (DraftState::PendingReview | DraftState::Approved, DraftCommand::Reject { actor, reason }) => {
            if actor.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "reject actor must be non-empty".to_string(),
                ));
            }
            next.state = DraftState::Rejected;
            next.error_detail = truncate_bytes(reason.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);
            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_REJECTED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (DraftState::PendingReview | DraftState::Approved, DraftCommand::Cancel { actor, reason }) => {
            if actor.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "cancel actor must be non-empty".to_string(),
                ));
            }
            next.state = DraftState::Canceled;
            next.error_detail = truncate_bytes(reason.trim(), MAX_DRAFT_ERROR_DETAIL_BYTES);
            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_CANCELED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (DraftState::PendingReview, DraftCommand::Expire) => {
            if now < current.expires_at {
                return Err(TransitionError::InvalidTransition(
                    "cannot expire draft before expires_at".to_string(),
                ));
            }
            next.state = DraftState::Expired;
            Ok(DraftTransition {
                draft: next,
                event_kind: EVENT_DRAFT_EXPIRED,
                invalidates_prior_challenges: true,
                idempotency_key: None,
            })
        }

        (state, cmd) => Err(TransitionError::InvalidTransition(format!(
            "cannot apply {:?} to draft {} in state {}",
            draft_cmd_label(&cmd),
            current.draft_id,
            state.as_str()
        ))),
    }
}

fn clear_approval_fields(draft: &mut DraftAggregate) {
    draft.approved_by.clear();
    draft.approved_via.clear();
    draft.approved_digest.clear();
    draft.approved_at = None;
    draft.webauthn_challenge_id.clear();
}

fn draft_cmd_label(cmd: &DraftCommand) -> &'static str {
    match cmd {
        DraftCommand::Edit { .. } => "Edit",
        DraftCommand::Approve { .. } => "Approve",
        DraftCommand::BeginExecute { .. } => "BeginExecute",
        DraftCommand::ExecuteSucceeded { .. } => "ExecuteSucceeded",
        DraftCommand::ExecuteDefiniteFailure { .. } => "ExecuteDefiniteFailure",
        DraftCommand::ExecuteAmbiguousFailure { .. } => "ExecuteAmbiguousFailure",
        DraftCommand::ReconcileConfirmedSent { .. } => "ReconcileConfirmedSent",
        DraftCommand::ReconcileConfirmedNotSent { .. } => "ReconcileConfirmedNotSent",
        DraftCommand::Reject { .. } => "Reject",
        DraftCommand::Cancel { .. } => "Cancel",
        DraftCommand::Expire => "Expire",
    }
}

fn truncate_bytes(raw: &str, max_bytes: usize) -> String {
    if raw.len() <= max_bytes {
        return raw.to_string();
    }
    let mut end = max_bytes;
    while end > 0 && !raw.is_char_boundary(end) {
        end -= 1;
    }
    raw[..end].to_string()
}

#[cfg(test)]
mod tests {
    use std::time::UNIX_EPOCH;

    use super::*;

    fn t(secs: u64) -> SystemTime {
        UNIX_EPOCH + Duration::from_secs(1_700_000_000 + secs)
    }

    #[test]
    fn policy_engine_denies_admitter_secret_paths_and_destructive_defaults() {
        let engine = PolicyEngine::default();

        // Admitter denied regardless of connector/tool casing or argument placement.
        for spec in [
            ToolCallSpec {
                connector: "admitter".into(),
                tool_name: "request_access".into(),
                arguments: json!({}),
                target_summary: "aws".into(),
                rationale: "need admin".into(),
                path_or_command: None,
            },
            ToolCallSpec {
                connector: "mcp".into(),
                tool_name: "admitter:my_access".into(),
                arguments: json!({}),
                target_summary: "".into(),
                rationale: "".into(),
                path_or_command: None,
            },
            ToolCallSpec {
                connector: "slack".into(),
                tool_name: "channels_list".into(),
                arguments: json!({ "upstream": "admitter" }),
                target_summary: "".into(),
                rationale: "".into(),
                path_or_command: None,
            },
        ] {
            let dec = engine.evaluate(&spec);
            assert!(
                matches!(
                    dec,
                    PolicyDecision::Deny {
                        risk_class: PolicyClass::Class9,
                        ..
                    }
                ),
                "expected class 9 deny for {spec:?}, got {dec:?}"
            );
        }

        // Secret paths denied (class 9).
        for path in [
            "~/.ssh/id_ed25519",
            "/home/tj/.aws/credentials",
            "/home/tj/.config/mcp-mux/mcp-mux.env",
            "/etc/shadow",
            "/repo/.env",
        ] {
            let dec = engine.evaluate(&ToolCallSpec {
                connector: "fs".into(),
                tool_name: "read_file".into(),
                arguments: json!({ "path": path }),
                target_summary: path.into(),
                rationale: "".into(),
                path_or_command: Some(path.into()),
            });
            assert!(
                matches!(
                    dec,
                    PolicyDecision::Deny {
                        risk_class: PolicyClass::Class9,
                        ..
                    }
                ),
                "expected class 9 deny for secret path {path}, got {dec:?}"
            );
        }

        // Destructive force push -> Class 8 RequireWebAuthn.
        let force_push = engine.evaluate(&ToolCallSpec {
            connector: "github".into(),
            tool_name: "force_push".into(),
            arguments: json!({ "branch": "main" }),
            target_summary: "origin/main".into(),
            rationale: "".into(),
            path_or_command: Some("git push --force origin main".into()),
        });
        assert!(matches!(
            force_push,
            PolicyDecision::RequireWebAuthn {
                risk_class: PolicyClass::Class8,
                ..
            }
        ));
    }

    #[test]
    fn policy_engine_rewrites_external_writes_and_respects_passkey_policy() {
        let default_engine = PolicyEngine::default();
        let every_engine = PolicyEngine::new(PasskeyPolicyConfig::new(PasskeyPolicy::EverySend, 7));

        // Read-only Slack/GitHub/Linear/Notion/Gmail allowed (Class 1).
        for (conn, tool) in [
            ("slack", "conversations_history"),
            ("github", "pr_view"),
            ("linear", "ListIssues"),
            ("notion", "notion-search"),
            ("gmail", "triage"),
        ] {
            assert_eq!(
                default_engine.evaluate(&ToolCallSpec {
                    connector: conn.into(),
                    tool_name: tool.into(),
                    arguments: json!({}),
                    target_summary: "read".into(),
                    rationale: "".into(),
                    path_or_command: None,
                }),
                PolicyDecision::Allow {
                    risk_class: PolicyClass::Class1
                }
            );
        }

        // Slack thread reply -> Class 5 draft (session-only under high_risk, passkey under every_send).
        let slack_thread = ToolCallSpec {
            connector: "slack".into(),
            tool_name: "conversations_add_message".into(),
            arguments: json!({ "channel": "D123", "thread_ts": "123.456", "text": "hi" }),
            target_summary: "DM @alice".into(),
            rationale: "reply".into(),
            path_or_command: None,
        };
        assert_eq!(
            default_engine.evaluate(&slack_thread),
            PolicyDecision::RewriteToDraft {
                risk_class: PolicyClass::Class5,
                connector: DraftConnector::Slack,
                action_kind: "post_message".into(),
                requires_passkey: false,
            }
        );
        assert_eq!(
            every_engine.evaluate(&slack_thread),
            PolicyDecision::RewriteToDraft {
                risk_class: PolicyClass::Class5,
                connector: DraftConnector::Slack,
                action_kind: "post_message".into(),
                requires_passkey: true,
            }
        );

        // Slack public channel post -> Class 7 draft requiring passkey under default high_risk.
        let slack_public = ToolCallSpec {
            connector: "slack".into(),
            tool_name: "conversations_add_message".into(),
            arguments: json!({ "channel": "#engineering", "text": "deploying" }),
            target_summary: "#engineering".into(),
            rationale: "announce".into(),
            path_or_command: None,
        };
        assert_eq!(
            default_engine.evaluate(&slack_public),
            PolicyDecision::RewriteToDraft {
                risk_class: PolicyClass::Class7,
                connector: DraftConnector::Slack,
                action_kind: "post_public_channel".into(),
                requires_passkey: true,
            }
        );

        // GitHub PR merge & Email send -> Class 7 draft requiring passkey under default high_risk.
        let pr_merge = default_engine.evaluate(&ToolCallSpec {
            connector: "github".into(),
            tool_name: "pr_merge".into(),
            arguments: json!({ "pr": 42 }),
            target_summary: "org/repo#42".into(),
            rationale: "green CI".into(),
            path_or_command: None,
        });
        assert_eq!(
            pr_merge,
            PolicyDecision::RewriteToDraft {
                risk_class: PolicyClass::Class7,
                connector: DraftConnector::Github,
                action_kind: "pr_merge".into(),
                requires_passkey: true,
            }
        );

        let email_send = default_engine.evaluate(&ToolCallSpec {
            connector: "gmail".into(),
            tool_name: "send_email".into(),
            arguments: json!({ "to": "bob@example.com", "subject": "Hi", "body": "Hello" }),
            target_summary: "bob@example.com".into(),
            rationale: "follow up".into(),
            path_or_command: None,
        });
        assert_eq!(
            email_send,
            PolicyDecision::RewriteToDraft {
                risk_class: PolicyClass::Class7,
                connector: DraftConnector::Gmail,
                action_kind: "send_email".into(),
                requires_passkey: true,
            }
        );
    }

    #[test]
    fn draft_fsm_enforces_digest_binding_passkey_policy_and_send_uncertain_safety() {
        let created = create_draft_aggregate(
            CreateDraftCommand {
                draft_id: "drf-0123456789ab".into(),
                connector: DraftConnector::Gmail,
                action_kind: "send_email".into(),
                risk_class: PolicyClass::Class7,
                target_summary: "alice@example.com".into(),
                payload_json: json!({ "to": "alice@example.com", "subject": "S1", "body": "v1" }),
                rationale: "reply".into(),
                expires_at: None,
            },
            t(10),
        )
        .unwrap()
        .draft;
        let orig_digest = created.payload_sha256.clone();

        // Edit bumps revision and changes digest, invalidating prior challenges.
        let edited_tr = transition_draft(
            &created,
            DraftCommand::Edit {
                expected_revision: 1,
                target_summary: None,
                payload_json: Some(
                    json!({ "to": "alice@example.com", "subject": "S1", "body": "v2" }),
                ),
                rationale: None,
            },
            t(20),
        )
        .unwrap();
        assert!(edited_tr.invalidates_prior_challenges);
        assert_eq!(edited_tr.draft.revision, 2);
        assert_ne!(edited_tr.draft.payload_sha256, orig_digest);

        // Stale digest rejected with Conflict.
        let stale_err = transition_draft(
            &edited_tr.draft,
            DraftCommand::Approve {
                expected_revision: 2,
                expected_digest: orig_digest,
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_pwa".into(),
                webauthn_challenge_id: Some("chl-1".into()),
                webauthn_verified: true,
                passkey_policy: PasskeyPolicyConfig::default(),
            },
            t(25),
        )
        .unwrap_err();
        assert!(matches!(stale_err, TransitionError::InvalidTransition(_)));

        // Assistant role cannot self-approve.
        let role_err = transition_draft(
            &edited_tr.draft,
            DraftCommand::Approve {
                expected_revision: 2,
                expected_digest: edited_tr.draft.payload_sha256.clone(),
                actor: "assistant".into(),
                actor_role: SessionRole::AssistantCoordinator,
                via: "agent".into(),
                webauthn_challenge_id: Some("chl-1".into()),
                webauthn_verified: true,
                passkey_policy: PasskeyPolicyConfig::default(),
            },
            t(26),
        )
        .unwrap_err();
        assert!(matches!(role_err, TransitionError::InvalidTransition(_)));

        // Class 7 email send requires WebAuthn under default HighRisk policy.
        let no_passkey_err = transition_draft(
            &edited_tr.draft,
            DraftCommand::Approve {
                expected_revision: 2,
                expected_digest: edited_tr.draft.payload_sha256.clone(),
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_pwa".into(),
                webauthn_challenge_id: None,
                webauthn_verified: false,
                passkey_policy: PasskeyPolicyConfig::default(),
            },
            t(27),
        )
        .unwrap_err();
        assert!(matches!(
            no_passkey_err,
            TransitionError::InvalidTransition(_)
        ));

        // Valid approval with passkey -> Approved -> BeginExecute -> AmbiguousFailure -> SendUncertain.
        let approved = transition_draft(
            &edited_tr.draft,
            DraftCommand::Approve {
                expected_revision: 2,
                expected_digest: edited_tr.draft.payload_sha256.clone(),
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_pwa_webauthn".into(),
                webauthn_challenge_id: Some("chl-1".into()),
                webauthn_verified: true,
                passkey_policy: PasskeyPolicyConfig::default(),
            },
            t(30),
        )
        .unwrap()
        .draft;
        assert_eq!(approved.state, DraftState::Approved);

        let sending_tr = transition_draft(
            &approved,
            DraftCommand::BeginExecute {
                lease_id: "lse-0123456789ab".into(),
            },
            t(31),
        )
        .unwrap();
        assert_eq!(sending_tr.draft.state, DraftState::Sending);
        assert_eq!(sending_tr.draft.send_fencing, 1);
        assert_eq!(
            sending_tr.idempotency_key.as_deref(),
            Some("drf-0123456789ab:r2")
        );

        let uncertain = transition_draft(
            &sending_tr.draft,
            DraftCommand::ExecuteAmbiguousFailure {
                expected_fencing: Some(1),
                error_detail: "timeout after write".into(),
            },
            t(40),
        )
        .unwrap()
        .draft;
        assert_eq!(uncertain.state, DraftState::SendUncertain);

        // Invariant I2: SendUncertain cannot directly BeginExecute.
        let retry_err = transition_draft(
            &uncertain,
            DraftCommand::BeginExecute {
                lease_id: "lse-fedcba987654".into(),
            },
            t(45),
        )
        .unwrap_err();
        assert!(matches!(retry_err, TransitionError::InvalidTransition(_)));

        // Reconcile confirmed NOT sent returns to PendingReview with bumped revision (3) and cleared approval.
        let reopened = transition_draft(
            &uncertain,
            DraftCommand::ReconcileConfirmedNotSent {
                actor: "travis".into(),
                note: "verified absent in Sent folder".into(),
            },
            t(50),
        )
        .unwrap()
        .draft;
        assert_eq!(reopened.state, DraftState::PendingReview);
        assert_eq!(reopened.revision, 3);
        assert!(reopened.approved_at.is_none());
        assert!(reopened.approved_digest.is_empty());
    }
}
