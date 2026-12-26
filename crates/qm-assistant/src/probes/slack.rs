//! Strictly read-only Slack thread/channel watch probe via allowlisted
//! [`McpMuxClient`] (`"slack"` upstream; `"admitter"` unconditionally refused).

use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use qm_core::{ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};

use crate::connectors::McpMuxClient;
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

/// Read-only `slack_thread` probe watching a Slack thread (`conversations_replies`)
/// or channel (`conversations_history`) using `cursor_json.last_ts`.
#[derive(Clone)]
pub struct SlackThreadProbe {
    client: Arc<McpMuxClient>,
}

impl SlackThreadProbe {
    pub fn new(client: Arc<McpMuxClient>) -> Self {
        Self { client }
    }
}

#[async_trait]
impl WatchProbe for SlackThreadProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::SlackThread
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(channel_id) = watch
            .probe_spec_json
            .get("channel_id")
            .or_else(|| watch.probe_spec_json.get("channel"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "slack_thread spec missing `channel_id`".into(),
            };
        };
        let thread_ts = watch
            .probe_spec_json
            .get("thread_ts")
            .or_else(|| watch.probe_spec_json.get("ts"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());

        let (tool, args) = if let Some(ts) = thread_ts {
            (
                "conversations_replies",
                json!({ "channel_id": channel_id, "ts": ts, "limit": 50 }),
            )
        } else {
            (
                "conversations_history",
                json!({ "channel_id": channel_id, "limit": 50 }),
            )
        };

        let resp = match self.client.call_tool("slack", tool, &args).await {
            Ok(r) if (200..300).contains(&r.status_code) => r,
            Ok(r) => {
                return ProbeResult::Error {
                    message: format!("slack {tool} returned HTTP {}", r.status_code),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e.to_string()),
                };
            }
        };

        let payload = unwrap_mcp_json(&resp.body);
        let Some(messages) = payload.get("messages").and_then(Value::as_array) else {
            return ProbeResult::Error {
                message: "slack probe response missing `messages` array".into(),
            };
        };

        let prev_ts = watch
            .cursor_json
            .get("last_ts")
            .and_then(Value::as_str)
            .and_then(|s| s.parse::<f64>().ok());

        let mut max_ts_str = watch
            .cursor_json
            .get("last_ts")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let mut max_ts_num = prev_ts.unwrap_or(0.0);
        let mut new_envelopes = Vec::new();

        for msg in messages {
            let ts_str = msg.get("ts").and_then(Value::as_str).unwrap_or("");
            let ts_num = ts_str.parse::<f64>().unwrap_or(0.0);
            if ts_num > max_ts_num {
                max_ts_num = ts_num;
                max_ts_str = ts_str.to_string();
            }
            // On first poll without prior cursor, record watermark unless `trigger_on_initial` is set.
            let trigger_initial = watch
                .probe_spec_json
                .get("trigger_on_initial")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let is_new = match prev_ts {
                Some(p) => ts_num > p,
                None => trigger_initial && !ts_str.is_empty(),
            };
            if is_new {
                let text = msg.get("text").and_then(Value::as_str).unwrap_or("");
                let user = msg.get("user").and_then(Value::as_str).unwrap_or("");
                new_envelopes.push(ExternalIngressEnvelope {
                    source: "slack".into(),
                    item_id: format!("{channel_id}/{ts_str}"),
                    author: user.to_string(),
                    timestamp: ts_str.to_string(),
                    content: redact_secrets(text),
                });
            }
        }

        let next_cursor = json!({ "last_ts": max_ts_str });
        let evidence = json!({
            "channel_id": channel_id,
            "thread_ts": thread_ts,
            "total_messages": messages.len(),
            "new_messages": new_envelopes.len(),
            "last_ts": max_ts_str,
        });

        if new_envelopes.is_empty() {
            ProbeResult::NotMet {
                next_cursor,
                summary: format!("slack {channel_id} unchanged (last_ts={max_ts_str})"),
                evidence_json: evidence,
                next_check_override_secs: None,
            }
        } else {
            ProbeResult::Triggered {
                next_cursor,
                summary: format!(
                    "{} new Slack message(s) in {channel_id}",
                    new_envelopes.len()
                ),
                evidence_json: evidence,
                ingress_envelopes: new_envelopes,
                next_check_override_secs: None,
            }
        }
    }
}

pub(crate) fn unwrap_mcp_json(body: &Value) -> Value {
    let target = body.get("result").unwrap_or(body);
    if let Some(content) = target.get("content").and_then(Value::as_array) {
        for item in content {
            if let Some(text) = item.get("text").and_then(Value::as_str) {
                if let Ok(parsed) = serde_json::from_str::<Value>(text.trim()) {
                    return parsed;
                }
            }
        }
    }
    target.clone()
}
