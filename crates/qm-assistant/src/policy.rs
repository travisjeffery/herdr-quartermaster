//! Assistant tool-call policy interceptor (`PolicyEngine` + `WriteStore`).
//!
//! Every tool call requested by the coordinator passes through
//! [`ToolPolicyInterceptor::intercept`]:
//! - Read-only (`0..=2`) and local reversible (`3`) calls return `Allowed`.
//! - Mutating external calls (`4..=7`: Slack, GitHub, Linear, Notion, Gmail)
//!   and destructive Class 8 calls are **rewritten into a `PendingReview` draft**
//!   (`qm.draft_actions`) with secrets redacted — nothing external is sent until
//!   a human approves the exact `payload_sha256` digest.
//! - Forbidden Class 9 calls (`admitter`, secret paths, catastrophic defaults)
//!   are immediately rejected (`Denied`) without creating a draft or touching
//!   any connector.

use qm_core::{
    DraftAction, PasskeyPolicyConfig, PolicyClass, PolicyDecision, PolicyEngine, ToolCallSpec,
};
use qm_store::{CreateDraftInput, WriteStore};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::runner::redact_secrets;
use crate::turn_loop::AssistantError;

/// Fenced code-block info string for host-mediated coordinator draft proposals.
pub const DRAFT_PROPOSAL_FENCE_TAG: &str = "quartermaster-draft";

/// Fenced code-block info string for coordinator-proposed durable memory updates.
/// Always persisted as `pending` in `qm.memory_proposals` (never active directly).
pub const MEMORY_PROPOSAL_FENCE_TAG: &str = "quartermaster-memory";

const MAX_MALFORMED_SNIPPET_BYTES: usize = 256;

/// Structured proposal emitted by the coordinator inside a
/// ```` ```quartermaster-draft ```` fenced JSON block and intercepted by the
/// host [`ToolPolicyInterceptor`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DraftProposal {
    pub connector: String,
    pub tool_name: String,
    #[serde(default)]
    pub arguments: Value,
    #[serde(default)]
    pub target_summary: String,
    #[serde(default)]
    pub rationale: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path_or_command: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
}

impl DraftProposal {
    pub fn to_tool_call_spec(&self) -> ToolCallSpec {
        ToolCallSpec {
            connector: self.connector.trim().to_string(),
            tool_name: self.tool_name.trim().to_string(),
            arguments: self.arguments.clone(),
            target_summary: self.target_summary.trim().to_string(),
            rationale: self.rationale.trim().to_string(),
            path_or_command: self.path_or_command.clone(),
        }
    }
}

/// Description of a malformed ```` ```quartermaster-draft ```` block safely
/// ignored by the host runtime and reported via stream notice.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct MalformedDraftProposal {
    pub block_index: usize,
    pub error: String,
    pub snippet: String,
}

/// Output of [`parse_draft_proposals`] over a settled assistant turn message.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ParsedDraftProposals {
    pub proposals: Vec<DraftProposal>,
    pub malformed: Vec<MalformedDraftProposal>,
}

/// Structured memory proposal emitted by the coordinator inside a
/// ```` ```quartermaster-memory ```` fenced JSON block. Always stored as
/// `pending` in `qm.memory_proposals` awaiting explicit operator approval.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct AssistantMemoryProposal {
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub canonical_key: Option<String>,
    pub summary: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub edges: Vec<qm_core::MemoryEdgeSpec>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub supersedes_id: Option<String>,
    #[serde(default)]
    pub source_untrusted: bool,
}

/// Output of [`parse_memory_proposals`] over a settled assistant turn message.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct ParsedMemoryProposals {
    pub proposals: Vec<AssistantMemoryProposal>,
    pub malformed: Vec<MalformedDraftProposal>,
}

/// Parses all ```` ```quartermaster-memory ```` fenced JSON blocks from a
/// coordinator's assistant response.
pub fn parse_memory_proposals(assistant_text: &str) -> ParsedMemoryProposals {
    let mut out = ParsedMemoryProposals::default();
    let mut in_mem_fence = false;
    let mut in_other_fence = false;
    let mut fence_marker: Option<(char, usize)> = None;
    let mut buf = String::new();
    let mut block_index = 0usize;

    for raw_line in assistant_text.lines() {
        let line = raw_line.trim_end_matches('\r');
        let trimmed_start = line.trim_start_matches(' ');
        let leading_spaces = line.len().saturating_sub(trimmed_start.len());

        if !in_mem_fence && !in_other_fence {
            if leading_spaces <= 3 {
                if let Some((ch, len, info)) = parse_opening_fence(trimmed_start) {
                    let lang = info.split_whitespace().next().unwrap_or("");
                    if lang.eq_ignore_ascii_case(MEMORY_PROPOSAL_FENCE_TAG) {
                        in_mem_fence = true;
                        fence_marker = Some((ch, len));
                        buf.clear();
                        block_index += 1;
                    } else {
                        in_other_fence = true;
                        fence_marker = Some((ch, len));
                    }
                }
            }
            continue;
        }

        if let Some((ch, min_len)) = fence_marker {
            if leading_spaces <= 3 && is_closing_fence(trimmed_start, ch, min_len) {
                if in_mem_fence {
                    parse_single_memory_block(block_index, &buf, &mut out);
                    buf.clear();
                }
                in_mem_fence = false;
                in_other_fence = false;
                fence_marker = None;
                continue;
            }
        }

        if in_mem_fence {
            if !buf.is_empty() {
                buf.push('\n');
            }
            buf.push_str(line);
        }
    }

    if in_mem_fence {
        out.malformed.push(MalformedDraftProposal {
            block_index,
            error: "unclosed quartermaster-memory fenced block".to_string(),
            snippet: bounded_redacted_snippet(&buf),
        });
    }

    out
}

fn parse_single_memory_block(block_index: usize, raw: &str, out: &mut ParsedMemoryProposals) {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        out.malformed.push(MalformedDraftProposal {
            block_index,
            error: "empty quartermaster-memory block".to_string(),
            snippet: String::new(),
        });
        return;
    }
    let val: Value = match serde_json::from_str(trimmed) {
        Ok(v) => v,
        Err(err) => {
            out.malformed.push(MalformedDraftProposal {
                block_index,
                error: format!("invalid JSON in quartermaster-memory block: {err}"),
                snippet: bounded_redacted_snippet(trimmed),
            });
            return;
        }
    };
    match val {
        Value::Object(_) => validate_and_push_memory_proposal(block_index, val, trimmed, out),
        Value::Array(items) => {
            for item in items {
                let raw_item = item.to_string();
                validate_and_push_memory_proposal(block_index, item, &raw_item, out);
            }
        }
        _ => out.malformed.push(MalformedDraftProposal {
            block_index,
            error: "quartermaster-memory payload must be a JSON object or array".to_string(),
            snippet: bounded_redacted_snippet(trimmed),
        }),
    }
}

fn validate_and_push_memory_proposal(
    block_index: usize,
    val: Value,
    raw_for_snippet: &str,
    out: &mut ParsedMemoryProposals,
) {
    match serde_json::from_value::<AssistantMemoryProposal>(val) {
        Ok(prop) => {
            if prop.kind.trim().is_empty() || prop.summary.trim().is_empty() {
                out.malformed.push(MalformedDraftProposal {
                    block_index,
                    error: "quartermaster-memory proposal requires non-empty `kind` and `summary`"
                        .to_string(),
                    snippet: bounded_redacted_snippet(raw_for_snippet),
                });
            } else {
                out.proposals.push(prop);
            }
        }
        Err(err) => out.malformed.push(MalformedDraftProposal {
            block_index,
            error: format!("invalid quartermaster-memory schema: {err}"),
            snippet: bounded_redacted_snippet(raw_for_snippet),
        }),
    }
}

/// Parses all ```` ```quartermaster-draft ```` fenced JSON blocks from a
/// coordinator's assistant response.
///
/// Each block may contain either a single JSON proposal object or a JSON array
/// of proposal objects. Malformed JSON, missing `connector`/`tool_name`, or
/// unclosed fences are recorded in `malformed` (with secrets redacted) and
/// safely skipped without failing the turn.
pub fn parse_draft_proposals(assistant_text: &str) -> ParsedDraftProposals {
    let mut out = ParsedDraftProposals::default();
    let mut in_draft_fence = false;
    let mut in_other_fence = false;
    let mut fence_marker: Option<(char, usize)> = None;
    let mut buf = String::new();
    let mut block_index = 0usize;

    for raw_line in assistant_text.lines() {
        let line = raw_line.trim_end_matches('\r');
        let trimmed_start = line.trim_start_matches(' ');
        let leading_spaces = line.len().saturating_sub(trimmed_start.len());

        if !in_draft_fence && !in_other_fence {
            if leading_spaces <= 3 {
                if let Some((ch, len, info)) = parse_opening_fence(trimmed_start) {
                    let lang = info.split_whitespace().next().unwrap_or("");
                    if lang.eq_ignore_ascii_case(DRAFT_PROPOSAL_FENCE_TAG) {
                        in_draft_fence = true;
                        fence_marker = Some((ch, len));
                        buf.clear();
                        block_index += 1;
                    } else {
                        in_other_fence = true;
                        fence_marker = Some((ch, len));
                    }
                }
            }
            continue;
        }

        if let Some((ch, min_len)) = fence_marker {
            if leading_spaces <= 3 && is_closing_fence(trimmed_start, ch, min_len) {
                if in_draft_fence {
                    parse_single_draft_block(block_index, &buf, &mut out);
                    buf.clear();
                }
                in_draft_fence = false;
                in_other_fence = false;
                fence_marker = None;
                continue;
            }
        }

        if in_draft_fence {
            if !buf.is_empty() {
                buf.push('\n');
            }
            buf.push_str(line);
        }
    }

    if in_draft_fence {
        out.malformed.push(MalformedDraftProposal {
            block_index,
            error: "unclosed quartermaster-draft fenced block".to_string(),
            snippet: bounded_redacted_snippet(&buf),
        });
    }

    out
}

fn parse_opening_fence(line: &str) -> Option<(char, usize, &str)> {
    let first = line.chars().next()?;
    if first != '`' && first != '~' {
        return None;
    }
    let count = line.chars().take_while(|c| *c == first).count();
    if count < 3 {
        return None;
    }
    let info = line[count..].trim();
    // Backtick info strings cannot contain backticks per CommonMark.
    if first == '`' && info.contains('`') {
        return None;
    }
    Some((first, count, info))
}

fn is_closing_fence(line: &str, ch: char, min_len: usize) -> bool {
    let count = line.chars().take_while(|c| *c == ch).count();
    count >= min_len && line[count..].trim().is_empty()
}

fn bounded_redacted_snippet(raw: &str) -> String {
    let safe = redact_secrets(raw.trim());
    if safe.len() <= MAX_MALFORMED_SNIPPET_BYTES {
        return safe;
    }
    let mut end = MAX_MALFORMED_SNIPPET_BYTES;
    while end > 0 && !safe.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}...", &safe[..end])
}

fn parse_single_draft_block(block_index: usize, raw: &str, out: &mut ParsedDraftProposals) {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        out.malformed.push(MalformedDraftProposal {
            block_index,
            error: "empty quartermaster-draft block".to_string(),
            snippet: String::new(),
        });
        return;
    }
    let val: Value = match serde_json::from_str(trimmed) {
        Ok(v) => v,
        Err(err) => {
            out.malformed.push(MalformedDraftProposal {
                block_index,
                error: format!("invalid JSON in quartermaster-draft block: {err}"),
                snippet: bounded_redacted_snippet(trimmed),
            });
            return;
        }
    };

    match val {
        Value::Object(_) => validate_and_push_proposal(block_index, val, trimmed, out),
        Value::Array(items) => {
            if items.is_empty() {
                out.malformed.push(MalformedDraftProposal {
                    block_index,
                    error: "quartermaster-draft JSON array is empty".to_string(),
                    snippet: bounded_redacted_snippet(trimmed),
                });
                return;
            }
            for item in items {
                let item_raw = item.to_string();
                validate_and_push_proposal(block_index, item, &item_raw, out);
            }
        }
        _ => {
            out.malformed.push(MalformedDraftProposal {
                block_index,
                error: "quartermaster-draft payload must be a JSON object or array of objects"
                    .to_string(),
                snippet: bounded_redacted_snippet(trimmed),
            });
        }
    }
}

fn validate_and_push_proposal(
    block_index: usize,
    val: Value,
    raw_for_snippet: &str,
    out: &mut ParsedDraftProposals,
) {
    match serde_json::from_value::<DraftProposal>(val) {
        Ok(prop) => {
            if prop.connector.trim().is_empty() || prop.tool_name.trim().is_empty() {
                out.malformed.push(MalformedDraftProposal {
                    block_index,
                    error: "quartermaster-draft proposal requires non-empty `connector` and `tool_name`"
                        .to_string(),
                    snippet: bounded_redacted_snippet(raw_for_snippet),
                });
            } else {
                out.proposals.push(prop);
            }
        }
        Err(err) => {
            out.malformed.push(MalformedDraftProposal {
                block_index,
                error: format!("invalid quartermaster-draft schema: {err}"),
                snippet: bounded_redacted_snippet(raw_for_snippet),
            });
        }
    }
}

/// Warning emitted when a runner reports executing a tool call that looks like
/// a direct external write, secret read, or forbidden `admitter` invocation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ObservedExternalWriteFlag {
    pub connector: String,
    pub severity: String,
    pub reason: String,
}

/// Inspects an observed runner `ToolStart`/`ToolEnd` event and flags calls
/// that appear to be direct external writes (Slack/GitHub/Linear/Notion/Gmail
/// sends, `gh pr comment|review|merge`, `gws gmail +send`) or forbidden
/// `admitter` / secret-path accesses.
///
/// Read-only observations (e.g. `conversations_history`, `gh pr view`,
/// `list_issues`, `notion-search`) return `None`.
pub fn detect_observed_external_write_tool(
    tool_name: &str,
    summary: &str,
) -> Option<ObservedExternalWriteFlag> {
    let tool = tool_name.trim().to_ascii_lowercase();
    let sum = summary.trim().to_ascii_lowercase();

    // 1. Forbidden admitter / break-glass IAM references.
    if tool.contains("admitter")
        || sum.contains("admitter")
        || tool == "request_access"
        || tool.ends_with("__request_access")
    {
        return Some(ObservedExternalWriteFlag {
            connector: "admitter".to_string(),
            severity: "forbidden_class9".to_string(),
            reason: "observed admitter / break-glass IAM tool invocation".to_string(),
        });
    }

    // 2. Forbidden secret paths in tool arguments/summary.
    for pat in [
        "mcp-mux.env",
        "~/.ssh",
        "/.ssh/",
        ".ssh/id_",
        "~/.aws/credentials",
        "/.aws/credentials",
        "qm_session_token",
        "/etc/shadow",
    ] {
        if sum.contains(pat) {
            return Some(ObservedExternalWriteFlag {
                connector: "secret".to_string(),
                severity: "forbidden_class9".to_string(),
                reason: format!("observed restricted secret path pattern ({pat})"),
            });
        }
    }

    // 3. Direct Slack writes.
    if tool.contains("conversations_add_message")
        || tool.contains("reactions_add")
        || tool.contains("reactions_remove")
        || tool.contains("post_message")
        || tool.contains("post_public_channel")
        || tool.contains("slack_send")
        || tool.contains("usergroups_create")
        || tool.contains("usergroups_update")
        || tool.contains("conversations_join")
        || tool.contains("conversations_leave")
    {
        return Some(ObservedExternalWriteFlag {
            connector: "slack".to_string(),
            severity: "external_write".to_string(),
            reason: "observed direct Slack write tool call outside draft approval gate".to_string(),
        });
    }

    // 4. Direct GitHub writes (MCP tools or shell `gh pr comment|review|merge`).
    if tool.contains("pr_comment")
        || tool.contains("pr_review")
        || tool.contains("pr_merge")
        || tool.contains("merge_pr")
        || tool.contains("merge_pull_request")
        || tool.contains("submit_pull_request_review")
        || tool.contains("enable_pull_request_auto_merge")
        || sum.contains("gh pr comment")
        || sum.contains("gh pr review")
        || sum.contains("gh pr merge")
        || sum.contains("gh issue comment")
        || sum.contains("gh issue create")
        || sum.contains("gh release create")
    {
        return Some(ObservedExternalWriteFlag {
            connector: "github".to_string(),
            severity: "external_write".to_string(),
            reason: "observed direct GitHub write command/tool outside draft approval gate"
                .to_string(),
        });
    }

    // 5. Direct Gmail / gws email writes.
    if tool.contains("send_email")
        || tool.contains("gmail_send")
        || tool.contains("reply_email")
        || tool.contains("forward_email")
        || sum.contains("gws gmail +send")
        || sum.contains("gws gmail users messages send")
        || sum.contains("gws gmail users drafts create")
        || sum.contains("gws gmail users drafts send")
    {
        return Some(ObservedExternalWriteFlag {
            connector: "gmail".to_string(),
            severity: "external_write".to_string(),
            reason: "observed direct Gmail/email send outside draft approval gate".to_string(),
        });
    }

    // 6. Direct Linear writes (MCP tools or camelCase Linear verbs).
    let linear_tool = tool
        .strip_prefix("mcp__linear__")
        .or_else(|| tool.strip_prefix("linear__"))
        .or_else(|| tool.strip_prefix("linear:"))
        .or(
            if matches!(
                tool.as_str(),
                "createissue"
                    | "updateissue"
                    | "deleteissue"
                    | "postcomment"
                    | "editcomment"
                    | "deletecomment"
                    | "createproject"
                    | "updateproject"
                    | "deleteproject"
                    | "bulkupdateissue"
            ) {
                Some(tool.as_str())
            } else {
                None
            },
        );
    if let Some(lt) = linear_tool {
        let is_read = lt.starts_with("list")
            || lt.starts_with("get")
            || lt.starts_with("retrieve")
            || lt.starts_with("search")
            || lt.starts_with("query")
            || lt.starts_with("aggregate")
            || lt.starts_with("read")
            || lt.starts_with("describe")
            || lt.starts_with("check")
            || lt.starts_with("suggest")
            || lt.starts_with("view");
        if !is_read {
            return Some(ObservedExternalWriteFlag {
                connector: "linear".to_string(),
                severity: "external_write".to_string(),
                reason: "observed direct Linear write tool outside draft approval gate".to_string(),
            });
        }
    }

    // 7. Direct Notion writes.
    if tool.contains("notion-create")
        || tool.contains("notion-update")
        || tool.contains("notion-delete")
        || tool.contains("notion-move")
        || tool.contains("notion-duplicate")
        || tool.contains("notion-calendar-create")
        || tool.contains("notion-calendar-update")
        || tool.contains("notion-calendar-cancel")
    {
        return Some(ObservedExternalWriteFlag {
            connector: "notion".to_string(),
            severity: "external_write".to_string(),
            reason: "observed direct Notion write tool outside draft approval gate".to_string(),
        });
    }

    // 8. Destructive shell commands (git push --force, deployer applyProvision).
    if sum.contains("git push --force")
        || sum.contains("git push -f")
        || tool.contains("applyprovision")
        || (tool.contains("deployer") && tool.contains("provision"))
    {
        return Some(ObservedExternalWriteFlag {
            connector: "quartermaster".to_string(),
            severity: "destructive_or_forbidden".to_string(),
            reason: "observed destructive/restricted command outside approval gate".to_string(),
        });
    }

    None
}

/// Result of intercepting an assistant tool call.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum InterceptedToolCall {
    /// Policy permits direct execution (classes 0..=3).
    Allowed { risk_class: PolicyClass },
    /// Policy intercepted a mutating external or destructive call and created a
    /// `PendingReview` draft awaiting human approval.
    DraftCreated {
        draft: Box<DraftAction>,
        requires_passkey: bool,
        destructive: bool,
    },
    /// Policy hard-denied the tool call (class 9 / `admitter` / secret path).
    Denied {
        risk_class: PolicyClass,
        reason: String,
    },
}

/// Recursively redacts secret/token patterns from any JSON value before
/// persisting it into `qm.draft_actions`, `qm.events`, or `qm.evidence_artifacts`.
pub fn redact_json_secrets(val: &Value) -> Value {
    match val {
        Value::String(s) => Value::String(redact_secrets(s)),
        Value::Array(items) => Value::Array(items.iter().map(redact_json_secrets).collect()),
        Value::Object(map) => {
            let mut out = Map::with_capacity(map.len());
            for (k, v) in map {
                let lower = k.to_ascii_lowercase();
                if lower.contains("token")
                    || lower.contains("secret")
                    || lower.contains("password")
                    || lower.contains("authorization")
                    || lower.contains("api_key")
                    || lower.contains("apikey")
                    || lower.contains("private_key")
                {
                    out.insert(k.clone(), Value::String("[REDACTED]".to_string()));
                } else {
                    out.insert(k.clone(), redact_json_secrets(v));
                }
            }
            Value::Object(out)
        }
        other => other.clone(),
    }
}

/// Runtime tool-call policy gate writing intercepted external mutations into
/// `qm.draft_actions`.
#[derive(Clone)]
pub struct ToolPolicyInterceptor {
    engine: PolicyEngine,
    store: WriteStore,
}

impl ToolPolicyInterceptor {
    pub fn new(store: WriteStore, passkey_policy: PasskeyPolicyConfig) -> Self {
        Self {
            engine: PolicyEngine::new(passkey_policy),
            store,
        }
    }

    pub fn engine(&self) -> &PolicyEngine {
        &self.engine
    }

    /// Evaluates `spec` against [`PolicyEngine`], rewriting mutating external
    /// calls into `PendingReview` drafts in Postgres.
    pub async fn intercept(
        &self,
        spec: &ToolCallSpec,
        source_turn_id: Option<&str>,
        task_id: Option<&str>,
        actor: &str,
    ) -> Result<InterceptedToolCall, AssistantError> {
        match self.engine.evaluate(spec) {
            PolicyDecision::Allow { risk_class } => Ok(InterceptedToolCall::Allowed { risk_class }),
            PolicyDecision::Deny { risk_class, reason } => {
                Ok(InterceptedToolCall::Denied { risk_class, reason })
            }
            PolicyDecision::RewriteToDraft {
                risk_class,
                connector,
                action_kind,
                requires_passkey,
            } => {
                let draft = self
                    .persist_draft(
                        spec,
                        connector,
                        &action_kind,
                        risk_class,
                        source_turn_id,
                        task_id,
                        actor,
                    )
                    .await?;
                Ok(InterceptedToolCall::DraftCreated {
                    draft: Box::new(draft),
                    requires_passkey,
                    destructive: false,
                })
            }
            PolicyDecision::RequireWebAuthn {
                risk_class,
                connector,
                action_kind,
                ..
            } => {
                let draft = self
                    .persist_draft(
                        spec,
                        connector,
                        &action_kind,
                        risk_class,
                        source_turn_id,
                        task_id,
                        actor,
                    )
                    .await?;
                Ok(InterceptedToolCall::DraftCreated {
                    draft: Box::new(draft),
                    requires_passkey: true,
                    destructive: true,
                })
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    async fn persist_draft(
        &self,
        spec: &ToolCallSpec,
        connector: qm_core::DraftConnector,
        action_kind: &str,
        risk_class: PolicyClass,
        source_turn_id: Option<&str>,
        task_id: Option<&str>,
        actor: &str,
    ) -> Result<DraftAction, AssistantError> {
        let target_summary = if spec.target_summary.trim().is_empty() {
            format!("{}:{}", connector.as_str(), action_kind)
        } else {
            redact_secrets(spec.target_summary.trim())
        };
        let payload_json = redact_json_secrets(&spec.arguments);
        let rationale = redact_secrets(spec.rationale.trim());

        let draft = self
            .store
            .create_draft(&CreateDraftInput {
                connector,
                action_kind: action_kind.to_string(),
                risk_class,
                target_summary,
                payload_json,
                rationale,
                source_turn_id: source_turn_id.map(ToString::to_string),
                task_id: task_id.map(ToString::to_string),
                actor: if actor.trim().is_empty() {
                    "assistant".to_string()
                } else {
                    actor.trim().to_string()
                },
                expires_at: None,
                now: None,
            })
            .await?;
        Ok(draft)
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn redact_json_secrets_strips_sensitive_keys_and_bearer_values() {
        let raw = json!({
            "channel": "#eng",
            "text": "Authorization: Bearer super_secret_tok_12345",
            "api_key": "sk-123456",
            "nested": {
                "token": "ghp_secret",
                "note": "ok"
            }
        });
        let clean = redact_json_secrets(&raw);
        assert_eq!(clean["api_key"], json!("[REDACTED]"));
        assert_eq!(clean["nested"]["token"], json!("[REDACTED]"));
        assert_eq!(clean["nested"]["note"], json!("ok"));
        assert!(!clean["text"]
            .as_str()
            .unwrap()
            .contains("super_secret_tok_12345"));
    }

    #[test]
    fn parse_draft_proposals_extracts_valid_blocks_and_reports_malformed() {
        let text = "\
Here is my plan.

```rust
let x = 1;
```

```quartermaster-draft
{
  \"connector\": \"slack\",
  \"tool_name\": \"conversations_add_message\",
  \"arguments\": { \"channel\": \"#eng\", \"text\": \"Deploy done\" },
  \"target_summary\": \"#eng\",
  \"rationale\": \"Notify channel\"
}
```

```quartermaster-draft
{ not valid json Authorization: Bearer secret_tok_999 }
```

```quartermaster-draft
{ \"connector\": \"\", \"tool_name\": \"send_email\" }
```
";
        let parsed = parse_draft_proposals(text);
        assert_eq!(parsed.proposals.len(), 1);
        assert_eq!(parsed.proposals[0].connector, "slack");
        assert_eq!(parsed.proposals[0].tool_name, "conversations_add_message");
        assert_eq!(parsed.proposals[0].target_summary, "#eng");

        assert_eq!(parsed.malformed.len(), 2);
        assert!(!parsed.malformed[0].snippet.contains("secret_tok_999"));
        assert!(parsed.malformed[1].error.contains("non-empty"));
    }

    #[test]
    fn parse_draft_proposals_handles_unclosed_fence_and_array() {
        let arr_text = "\
```quartermaster-draft
[
  {\"connector\": \"linear\", \"tool_name\": \"PostComment\", \"arguments\": {\"issueId\": \"INF-1\", \"body\": \"hi\"}},
  {\"connector\": \"admitter\", \"tool_name\": \"request_access\", \"arguments\": {}}
]
```";
        let parsed = parse_draft_proposals(arr_text);
        assert_eq!(parsed.proposals.len(), 2);
        assert!(parsed.malformed.is_empty());

        let unclosed =
            "```quartermaster-draft\n{\"connector\":\"slack\",\"tool_name\":\"post_message\"}";
        let parsed_unclosed = parse_draft_proposals(unclosed);
        assert!(parsed_unclosed.proposals.is_empty());
        assert_eq!(parsed_unclosed.malformed.len(), 1);
        assert!(parsed_unclosed.malformed[0].error.contains("unclosed"));
    }

    #[test]
    fn detect_observed_external_write_flags_writes_and_ignores_reads() {
        assert!(detect_observed_external_write_tool(
            "mcp__slack__conversations_add_message",
            r##"{"channel":"#eng"}"##
        )
        .is_some());
        assert!(detect_observed_external_write_tool("bash", "gh pr merge 42 --squash").is_some());
        assert!(
            detect_observed_external_write_tool("bash", "gh pr comment 42 --body hi").is_some()
        );
        assert!(
            detect_observed_external_write_tool("bash", "gws gmail +send --to a@b.com").is_some()
        );
        assert!(detect_observed_external_write_tool("mcp__linear__CreateIssue", "{}").is_some());
        assert!(detect_observed_external_write_tool("notion-create-comment", "{}").is_some());
        assert!(detect_observed_external_write_tool("admitter:request_access", "{}").is_some());
        assert!(detect_observed_external_write_tool("read_file", "~/.ssh/id_ed25519").is_some());

        // Read-only tools must not be flagged.
        assert!(detect_observed_external_write_tool(
            "mcp__slack__conversations_history",
            r#"{"channel_id":"C123"}"#
        )
        .is_none());
        assert!(
            detect_observed_external_write_tool("bash", "gh pr view 42 --json state").is_none()
        );
        assert!(detect_observed_external_write_tool("mcp__linear__ListIssues", "{}").is_none());
        assert!(detect_observed_external_write_tool("notion-search", "{}").is_none());
        assert!(
            detect_observed_external_write_tool("read_file", "crates/qm-core/src/lib.rs").is_none()
        );
    }
}
