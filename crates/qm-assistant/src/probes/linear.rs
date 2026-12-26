//! Strictly read-only Linear issue watch probe via allowlisted [`McpMuxClient`]
//! (`"linear"` upstream).

use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use qm_core::{ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};

use crate::connectors::McpMuxClient;
use crate::probes::slack::unwrap_mcp_json;
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

/// Read-only `linear_issue` probe calling `RetrieveEntities` on `mcp-mux` `linear`.
#[derive(Clone)]
pub struct LinearIssueProbe {
    client: Arc<McpMuxClient>,
}

impl LinearIssueProbe {
    pub fn new(client: Arc<McpMuxClient>) -> Self {
        Self { client }
    }
}

#[async_trait]
impl WatchProbe for LinearIssueProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::LinearIssue
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(issue_id) = watch
            .probe_spec_json
            .get("issue_id")
            .or_else(|| watch.probe_spec_json.get("identifier"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "linear_issue spec missing `issue_id`".into(),
            };
        };

        let args = json!({
            "ids": [issue_id],
            "entityType": "Issue",
        });
        let resp = match self
            .client
            .call_tool("linear", "RetrieveEntities", &args)
            .await
        {
            Ok(r) if (200..300).contains(&r.status_code) => r,
            Ok(r) => {
                return ProbeResult::Error {
                    message: format!("linear probe returned HTTP {}", r.status_code),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e.to_string()),
                };
            }
        };

        let payload = unwrap_mcp_json(&resp.body);
        let issue = payload
            .get("issues")
            .and_then(Value::as_array)
            .and_then(|a| a.first())
            .or_else(|| {
                payload
                    .get("entities")
                    .and_then(Value::as_array)
                    .and_then(|a| a.first())
            })
            .unwrap_or(&payload);

        let state = issue
            .get("state")
            .and_then(|s| s.get("name").and_then(Value::as_str).or_else(|| s.as_str()))
            .unwrap_or("")
            .to_string();
        let updated_at = issue
            .get("updatedAt")
            .or_else(|| issue.get("updated_at"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let title = issue
            .get("title")
            .and_then(Value::as_str)
            .unwrap_or(issue_id)
            .to_string();

        let next_cursor = json!({
            "state": state,
            "updated_at": updated_at,
        });
        let evidence = json!({
            "issue_id": issue_id,
            "state": state,
            "updated_at": updated_at,
        });

        let expect_state = watch
            .probe_spec_json
            .get("expect_state")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let prev_state = watch.cursor_json.get("state").and_then(Value::as_str);
        let prev_updated = watch.cursor_json.get("updated_at").and_then(Value::as_str);

        let triggered = if let Some(es) = expect_state {
            state.eq_ignore_ascii_case(es) && prev_state != Some(state.as_str())
        } else {
            prev_updated.is_some_and(|p| p != updated_at && !updated_at.is_empty())
                || prev_state.is_some_and(|p| p != state && !state.is_empty())
        };

        if !triggered {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("Linear {issue_id} unchanged (state={state})"),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("Linear {issue_id} updated (state={state})"),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "linear".into(),
                item_id: issue_id.to_string(),
                author: String::new(),
                timestamp: updated_at,
                content: redact_secrets(&format!("{issue_id}: {title} [state={state}]")),
            }],
            next_check_override_secs: None,
        }
    }
}
