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
}
