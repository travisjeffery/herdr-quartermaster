//! Strictly read-only watch and routine probes (`gh-pr`, `gh-run`, `gh-release`,
//! `slack-thread`, `linear-issue`, `gmail-query`, `http`, `task-state`, `cron-routine`).
//!
//! Security invariants:
//! - Every probe is strictly read-only and never mutates external systems.
//! - Every external payload (Slack messages, GitHub comments, emails, Linear text,
//!   HTTP bodies) is wrapped in [`ExternalIngressEnvelope`] (`[external-untrusted ...]`).
//! - `mcp-mux` probes reuse [`crate::McpMuxClient`], unconditionally refusing `"admitter"`.

pub mod github;
pub mod gmail;
pub mod http;
pub mod linear;
pub mod slack;
pub mod task;

use std::collections::HashMap;
use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use qm_core::{ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde::{Deserialize, Serialize};
use serde_json::Value;

pub use github::{GhPrProbe, GhReleaseProbe, GhRunProbe};
pub use gmail::GmailQueryProbe;
pub use http::{
    check_public_ip, validate_public_url, CommandHttpTransport, HostResolver, HttpProbe,
    HttpResponse, HttpTransport, SystemHostResolver, ValidatedPublicUrl,
};
pub use linear::LinearIssueProbe;
pub use slack::SlackThreadProbe;
pub use task::{CronRoutineProbe, TaskStateProbe};

/// Outcome returned by executing one read-only [`WatchProbe`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "outcome", rename_all = "snake_case")]
pub enum ProbeResult {
    /// Probe succeeded and the watch condition is not yet met.
    NotMet {
        next_cursor: Value,
        summary: String,
        evidence_json: Value,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        next_check_override_secs: Option<i64>,
    },
    /// Probe succeeded and detected a matching condition or new change.
    Triggered {
        next_cursor: Value,
        summary: String,
        evidence_json: Value,
        ingress_envelopes: Vec<ExternalIngressEnvelope>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        next_check_override_secs: Option<i64>,
    },
    /// Probe failed transiently (timeout, transport error, upstream 5xx).
    Error { message: String },
}

/// Strictly read-only probe trait for a [`WatchProbeKind`].
#[async_trait]
pub trait WatchProbe: Send + Sync {
    fn probe_kind(&self) -> WatchProbeKind;

    async fn probe(&self, watch: &WatchRecord, now: SystemTime) -> ProbeResult;
}

/// Registry dispatching each [`WatchProbeKind`] to its read-only [`WatchProbe`].
#[derive(Default, Clone)]
pub struct ProbeRegistry {
    probes: HashMap<WatchProbeKind, Arc<dyn WatchProbe>>,
}

impl ProbeRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn register(&mut self, probe: Arc<dyn WatchProbe>) {
        self.probes.insert(probe.probe_kind(), probe);
    }

    pub fn get(&self, kind: WatchProbeKind) -> Option<Arc<dyn WatchProbe>> {
        self.probes.get(&kind).cloned()
    }
}

#[cfg(test)]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use qm_core::{WatchOnTrigger, WatchState};
    use serde_json::json;

    use super::*;
    use crate::connectors::mcp_mux::{
        McpMuxClient, McpMuxConfig, McpMuxTransport, McpTransportResponse,
    };
    use crate::connectors::{CommandOutput, CommandRunner, ZeroizedSecret};

    struct StaticCmdRunner {
        stdout: String,
    }

    #[async_trait]
    impl CommandRunner for StaticCmdRunner {
        async fn run(
            &self,
            _program: &str,
            _args: &[String],
            _timeout: Duration,
        ) -> Result<CommandOutput, String> {
            Ok(CommandOutput {
                status_code: 0,
                stdout: self.stdout.clone(),
                stderr: String::new(),
                timed_out: false,
            })
        }
    }

    struct StaticMcpTransport {
        body: Value,
    }

    #[async_trait]
    impl McpMuxTransport for StaticMcpTransport {
        async fn call_json_rpc(
            &self,
            _upstream: &str,
            _tool_name: &str,
            _arguments: &Value,
            _bearer_token: Option<&ZeroizedSecret>,
            _timeout: Duration,
        ) -> Result<McpTransportResponse, String> {
            Ok(McpTransportResponse {
                status_code: 200,
                body: self.body.clone(),
            })
        }
    }

    struct StaticHttpTransport {
        body: String,
    }

    #[async_trait]
    impl HttpTransport for StaticHttpTransport {
        async fn fetch_readonly(
            &self,
            _url: &str,
            _method: &str,
            _timeout: Duration,
        ) -> Result<HttpResponse, String> {
            Ok(HttpResponse {
                status_code: 200,
                etag: Some("etag-1".into()),
                body: self.body.clone(),
            })
        }
    }

    fn sample_watch(kind: WatchProbeKind, spec: Value, cursor: Value) -> WatchRecord {
        WatchRecord {
            watch_id: "wtc-0123456789ab".into(),
            label: "Test Watch".into(),
            probe_kind: kind,
            probe_spec_json: spec,
            state: WatchState::Evaluating,
            on_trigger: WatchOnTrigger::WakeAssistant,
            interval_secs: 60,
            max_triggers: Some(1),
            trigger_count: 0,
            wake_window: None,
            cursor_json: cursor,
            eval_fencing: 1,
            consecutive_failures: 0,
            last_error: String::new(),
            task_id: None,
            source_turn_id: None,
            root_correlation_id: "root-test".into(),
            causal_depth: 0,
            next_check_at: "2026-12-26T10:00:00Z".into(),
            snoozed_until: None,
            expires_at: None,
            last_checked_at: None,
            last_triggered_at: None,
            created_at: "2026-12-26T09:55:00Z".into(),
            updated_at: "2026-12-26T10:00:00Z".into(),
        }
    }

    #[tokio::test]
    async fn readonly_probes_detect_changes_and_frame_untrusted_envelopes() {
        let now = UNIX_EPOCH + Duration::from_secs(1_798_280_000);

        // 1. gh_run probe
        let run_probe = GhRunProbe::with_runner(
            "gh",
            Arc::new(StaticCmdRunner {
                stdout: json!({"databaseId": 77, "status": "completed", "conclusion": "success", "name": "CI"}).to_string(),
            }),
        );
        let r = run_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::GhRun,
                    json!({"repo": "o/r", "run_id": 77}),
                    json!({}),
                ),
                now,
            )
            .await;
        assert!(matches!(r, ProbeResult::Triggered { .. }));

        // 2. gh_release probe
        let rel_probe = GhReleaseProbe::with_runner(
            "gh",
            Arc::new(StaticCmdRunner {
                stdout: json!([{"tagName": "v2.0.0", "name": "v2", "publishedAt": "2026-12-26T10:00:00Z"}]).to_string(),
            }),
        );
        let r = rel_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::GhRelease,
                    json!({"repo": "o/r"}),
                    json!({"last_tag": "v1.0.0"}),
                ),
                now,
            )
            .await;
        assert!(matches!(r, ProbeResult::Triggered { .. }));

        // 3. slack_thread probe via allowlisted McpMuxClient
        let mcp_slack = Arc::new(
            McpMuxClient::with_transport(
                McpMuxConfig::default(),
                Arc::new(StaticMcpTransport {
                    body: json!({"result": {"ok": true, "messages": [{"ts": "1700.2", "user": "U1", "text": "hello"}]}}),
                }),
            )
            .unwrap(),
        );
        let slack_probe = SlackThreadProbe::new(mcp_slack);
        let r = slack_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::SlackThread,
                    json!({"channel_id": "C1", "thread_ts": "1700.1"}),
                    json!({"last_ts": "1700.1"}),
                ),
                now,
            )
            .await;
        assert!(
            matches!(r, ProbeResult::Triggered { ref ingress_envelopes, .. } if ingress_envelopes.len() == 1)
        );

        // 4. linear_issue probe
        let mcp_linear = Arc::new(
            McpMuxClient::with_transport(
                McpMuxConfig::default(),
                Arc::new(StaticMcpTransport {
                    body: json!({"result": {"issues": [{"id": "INF-1", "title": "Fix", "state": {"name": "Done"}, "updatedAt": "2026-12-26T10:00:00Z"}]}}),
                }),
            )
            .unwrap(),
        );
        let linear_probe = LinearIssueProbe::new(mcp_linear);
        let r = linear_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::LinearIssue,
                    json!({"issue_id": "INF-1", "expect_state": "Done"}),
                    json!({"state": "In Progress"}),
                ),
                now,
            )
            .await;
        assert!(matches!(r, ProbeResult::Triggered { .. }));

        // 5. gmail_query probe
        let gmail_probe = GmailQueryProbe::with_runner(
            "gws",
            Arc::new(StaticCmdRunner {
                stdout:
                    json!({"messages": [{"id": "m-2", "subject": "Alert", "snippet": "Check now"}]})
                        .to_string(),
            }),
        );
        let r = gmail_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::GmailQuery,
                    json!({"query": "is:unread"}),
                    json!({"seen_ids": ["m-1"]}),
                ),
                now,
            )
            .await;
        assert!(matches!(r, ProbeResult::Triggered { .. }));

        // 6. http probe rejects mutating methods (POST) and detects body change on GET.
        let http_probe = HttpProbe::new(Arc::new(StaticHttpTransport {
            body: "v2 ok".into(),
        }));
        let err = http_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::Http,
                    json!({"url": "https://example.invalid", "method": "POST"}),
                    json!({}),
                ),
                now,
            )
            .await;
        assert!(matches!(err, ProbeResult::Error { .. }));

        let ok = http_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::Http,
                    json!({"url": "https://example.invalid", "contains": "v2 ok"}),
                    json!({}),
                ),
                now,
            )
            .await;
        assert!(matches!(ok, ProbeResult::Triggered { .. }));

        // 7. cron_routine probe
        let cron_probe = CronRoutineProbe;
        let cr = cron_probe
            .probe(
                &sample_watch(
                    WatchProbeKind::CronRoutine,
                    json!({"cron": "*/5 * * * *", "prompt": "daily check"}),
                    json!({}),
                ),
                now,
            )
            .await;
        assert!(
            matches!(cr, ProbeResult::Triggered { next_check_override_secs: Some(s), .. } if s > 0)
        );
    }
}
