//! Strictly read-only Gmail query watch probe via injectable [`CommandRunner`]
//! (`gws gmail users messages list`). Never sends or mutates email.

use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use qm_core::{ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};

use crate::connectors::{CommandRunner, TokioCommandRunner};
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

const DEFAULT_GMAIL_PROBE_TIMEOUT: Duration = Duration::from_secs(15);
const MAX_CURSOR_SEEN_IDS: usize = 200;

/// Read-only `gmail_query` probe listing messages matching a Gmail query via `gws`.
#[derive(Clone)]
pub struct GmailQueryProbe {
    gws_bin: String,
    timeout: Duration,
    runner: Arc<dyn CommandRunner>,
}

impl GmailQueryProbe {
    pub fn new(gws_bin: impl Into<String>) -> Self {
        Self::with_runner(gws_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(gws_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self {
            gws_bin: gws_bin.into(),
            timeout: DEFAULT_GMAIL_PROBE_TIMEOUT,
            runner,
        }
    }
}

#[async_trait]
impl WatchProbe for GmailQueryProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::GmailQuery
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(query) = watch
            .probe_spec_json
            .get("query")
            .or_else(|| watch.probe_spec_json.get("q"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "gmail_query spec missing `query`".into(),
            };
        };

        let max_results = watch
            .probe_spec_json
            .get("max_results")
            .and_then(Value::as_u64)
            .unwrap_or(10)
            .clamp(1, 50);

        let params = json!({
            "userId": "me",
            "q": query,
            "maxResults": max_results,
        })
        .to_string();

        let argv = vec![
            "gmail".into(),
            "users".into(),
            "messages".into(),
            "list".into(),
            "--params".into(),
            params,
        ];

        let out = match self.runner.run(&self.gws_bin, &argv, self.timeout).await {
            Ok(o) if !o.timed_out && o.status_code == 0 => o,
            Ok(o) => {
                return ProbeResult::Error {
                    message: format!("gws gmail list failed: {}", redact_secrets(o.stderr.trim())),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let parsed: Value = match serde_json::from_str::<Value>(out.stdout.trim()) {
            Ok(v) if v.is_object() => v,
            _ => {
                return ProbeResult::Error {
                    message: "gws gmail list returned invalid JSON".into(),
                };
            }
        };

        let messages = parsed
            .get("messages")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();

        let has_prev_cursor = watch.cursor_json.get("seen_ids").is_some();
        let mut seen: BTreeSet<String> = watch
            .cursor_json
            .get("seen_ids")
            .and_then(Value::as_array)
            .map(|arr| {
                arr.iter()
                    .filter_map(Value::as_str)
                    .map(ToString::to_string)
                    .collect()
            })
            .unwrap_or_default();

        let trigger_on_initial = watch
            .probe_spec_json
            .get("trigger_on_initial")
            .and_then(Value::as_bool)
            .unwrap_or(true);

        let mut new_envelopes = Vec::new();
        for msg in &messages {
            let Some(id) = msg.get("id").and_then(Value::as_str) else {
                continue;
            };
            if seen.insert(id.to_string()) && (has_prev_cursor || trigger_on_initial) {
                let subject = msg.get("subject").and_then(Value::as_str).unwrap_or("");
                let from = msg.get("from").and_then(Value::as_str).unwrap_or("");
                let snippet = msg.get("snippet").and_then(Value::as_str).unwrap_or("");
                let content = if subject.is_empty() && snippet.is_empty() {
                    format!("Gmail message {id} matched query {query:?}")
                } else {
                    format!("subject: {subject}\nsnippet: {snippet}")
                };
                new_envelopes.push(ExternalIngressEnvelope {
                    source: "gmail".into(),
                    item_id: id.to_string(),
                    author: from.to_string(),
                    timestamp: String::new(),
                    content: redact_secrets(&content),
                });
            }
        }

        let bounded_seen: Vec<String> = seen.into_iter().rev().take(MAX_CURSOR_SEEN_IDS).collect();
        let next_cursor = json!({ "seen_ids": bounded_seen });
        let evidence = json!({
            "query": query,
            "matched_count": messages.len(),
            "new_count": new_envelopes.len(),
        });

        if new_envelopes.is_empty() {
            ProbeResult::NotMet {
                next_cursor,
                summary: format!("gmail query matched {} seen message(s)", messages.len()),
                evidence_json: evidence,
                next_check_override_secs: None,
            }
        } else {
            ProbeResult::Triggered {
                next_cursor,
                summary: format!("{} new Gmail message(s) matched query", new_envelopes.len()),
                evidence_json: evidence,
                ingress_envelopes: new_envelopes,
                next_check_override_secs: None,
            }
        }
    }
}
