//! Email adapter trait (`EmailAdapter`), `gws` CLI implementation
//! ([`GwsEmailAdapter`]), dry-run adapter ([`DryRunEmailAdapter`]), and
//! [`GmailConnector`] implementing [`ExternalConnector`].
//!
//! Uses the existing authenticated `gws` Gmail CLI behind configuration so zero
//! new OAuth apps or credentials are needed. Tests always use fake/dry-run
//! adapters or a fake [`CommandRunner`] and NEVER invoke real `gws` send.

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use base64::Engine as _;
use qm_core::{DraftAction, DraftConnector};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::connectors::{
    CommandRunner, ConnectorDeliveryOutcome, ConnectorVerifyOutcome, ExternalConnector,
    TokioCommandRunner,
};
use crate::runner::redact_secrets;

/// Normalized email message extracted from a `gmail` draft payload.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct EmailMessage {
    pub to: Vec<String>,
    #[serde(default)]
    pub cc: Vec<String>,
    #[serde(default)]
    pub bcc: Vec<String>,
    pub subject: String,
    pub body: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thread_id: Option<String>,
}

impl EmailMessage {
    pub fn from_payload(payload: &Value) -> Result<Self, String> {
        let to = parse_recipients(payload.get("to"))?;
        if to.is_empty() {
            return Err("email draft payload missing non-empty `to` recipient(s)".to_string());
        }
        let cc = payload
            .get("cc")
            .map(|v| parse_recipients(Some(v)))
            .transpose()?
            .unwrap_or_default();
        let bcc = payload
            .get("bcc")
            .map(|v| parse_recipients(Some(v)))
            .transpose()?
            .unwrap_or_default();
        let subject = payload
            .get("subject")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| "email draft payload missing non-empty `subject`".to_string())?
            .to_string();
        let body = payload
            .get("body")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| "email draft payload missing non-empty `body`".to_string())?
            .to_string();
        let thread_id = payload
            .get("thread_id")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);

        Ok(Self {
            to,
            cc,
            bcc,
            subject,
            body,
            thread_id,
        })
    }

    /// Formats a minimal RFC 2822 message for Gmail `users.drafts.create`.
    pub fn to_rfc2822_raw_base64url(&self) -> String {
        let mut raw = format!("To: {}\r\n", self.to.join(", "));
        if !self.cc.is_empty() {
            raw.push_str(&format!("Cc: {}\r\n", self.cc.join(", ")));
        }
        if !self.bcc.is_empty() {
            raw.push_str(&format!("Bcc: {}\r\n", self.bcc.join(", ")));
        }
        raw.push_str(&format!(
            "Subject: {}\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n{}",
            self.subject, self.body
        ));
        base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(raw.as_bytes())
    }
}

fn parse_recipients(val: Option<&Value>) -> Result<Vec<String>, String> {
    let Some(v) = val else {
        return Ok(Vec::new());
    };
    match v {
        Value::String(s) => Ok(s
            .split(',')
            .map(str::trim)
            .filter(|r| !r.is_empty())
            .map(ToString::to_string)
            .collect()),
        Value::Array(arr) => {
            let mut out = Vec::with_capacity(arr.len());
            for item in arr {
                let s = item
                    .as_str()
                    .ok_or_else(|| "email recipient array elements must be strings".to_string())?
                    .trim();
                if !s.is_empty() {
                    out.push(s.to_string());
                }
            }
            Ok(out)
        }
        Value::Null => Ok(Vec::new()),
        _ => Err("email recipients must be a comma-separated string or string array".to_string()),
    }
}

/// Pluggable email adapter trait supporting `gws` CLI in production and fake/dry-run
/// adapters in tests.
#[async_trait]
pub trait EmailAdapter: Send + Sync {
    /// Creates an external email draft (does NOT send).
    async fn create_draft(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome;

    /// Sends an operator-approved email.
    async fn send_email(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome;

    /// Read-only check verifying whether an uncertain email actually landed in Sent.
    async fn verify_sent(&self, msg: &EmailMessage, draft_id: &str) -> ConnectorVerifyOutcome;
}

/// Configuration for [`GwsEmailAdapter`].
#[derive(Debug, Clone)]
pub struct GwsEmailConfig {
    pub gws_bin: String,
    pub dry_run: bool,
    pub timeout: Duration,
}

impl Default for GwsEmailConfig {
    fn default() -> Self {
        Self {
            gws_bin: "gws".to_string(),
            dry_run: false,
            timeout: Duration::from_secs(30),
        }
    }
}

/// Email adapter invoking the host's authenticated `gws` Gmail CLI.
#[derive(Clone)]
pub struct GwsEmailAdapter {
    config: GwsEmailConfig,
    runner: Arc<dyn CommandRunner>,
}

impl GwsEmailAdapter {
    pub fn new(config: GwsEmailConfig) -> Self {
        Self {
            config,
            runner: Arc::new(TokioCommandRunner),
        }
    }

    pub fn with_runner(config: GwsEmailConfig, runner: Arc<dyn CommandRunner>) -> Self {
        Self { config, runner }
    }
}

#[async_trait]
impl EmailAdapter for GwsEmailAdapter {
    async fn create_draft(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome {
        let raw_b64 = msg.to_rfc2822_raw_base64url();
        let mut msg_obj = json!({ "raw": raw_b64 });
        if let Some(tid) = &msg.thread_id {
            msg_obj["threadId"] = json!(tid);
        }
        let body_json = json!({ "message": msg_obj }).to_string();
        let mut argv = vec![
            "gmail".into(),
            "users".into(),
            "drafts".into(),
            "create".into(),
            "--params".into(),
            r#"{"userId":"me"}"#.into(),
            "--json".into(),
            body_json,
        ];
        if self.config.dry_run {
            argv.push("--dry-run".into());
        }
        run_gws_command(
            &*self.runner,
            &self.config.gws_bin,
            &argv,
            self.config.timeout,
            "gmail_draft",
        )
        .await
    }

    async fn send_email(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome {
        let mut argv = vec![
            "gmail".into(),
            "+send".into(),
            "--to".into(),
            msg.to.join(","),
            "--subject".into(),
            msg.subject.clone(),
            "--body".into(),
            msg.body.clone(),
        ];
        if !msg.cc.is_empty() {
            argv.push("--cc".into());
            argv.push(msg.cc.join(","));
        }
        if !msg.bcc.is_empty() {
            argv.push("--bcc".into());
            argv.push(msg.bcc.join(","));
        }
        if self.config.dry_run {
            argv.push("--dry-run".into());
        }
        run_gws_command(
            &*self.runner,
            &self.config.gws_bin,
            &argv,
            self.config.timeout,
            "gmail_send",
        )
        .await
    }

    async fn verify_sent(&self, msg: &EmailMessage, draft_id: &str) -> ConnectorVerifyOutcome {
        let primary_to = msg.to.first().map(String::as_str).unwrap_or("");
        let query = format!("in:sent to:{primary_to} subject:\"{}\"", msg.subject);
        let params = json!({
            "userId": "me",
            "q": query,
            "maxResults": 5,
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
        match self
            .runner
            .run(&self.config.gws_bin, &argv, self.config.timeout)
            .await
        {
            Ok(out) if !out.timed_out && out.status_code == 0 => {
                let parsed: Value = match serde_json::from_str::<Value>(out.stdout.trim()) {
                    Ok(v) if v.is_object() => v,
                    _ => {
                        return ConnectorVerifyOutcome::StillUncertain {
                            detail: format!(
                                "gws gmail list returned empty or unparseable JSON for {primary_to}"
                            ),
                        };
                    }
                };
                if parsed.get("error").is_some() {
                    return ConnectorVerifyOutcome::StillUncertain {
                        detail: format!(
                            "gws gmail list returned error payload inside exit-0 JSON for {primary_to}"
                        ),
                    };
                }
                let msgs = parsed
                    .get("messages")
                    .and_then(Value::as_array)
                    .cloned()
                    .unwrap_or_default();
                if let Some(first) = msgs.first() {
                    let ext_id = first
                        .get("id")
                        .and_then(Value::as_str)
                        .unwrap_or(draft_id)
                        .to_string();
                    ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ext_id,
                        external_url: None,
                        summary: format!("verified email present in Gmail Sent ({primary_to})"),
                        raw_response: parsed,
                    }
                } else {
                    // Gmail Sent search is bounded and eventually consistent; absence from a
                    // search query does not positively prove non-delivery.
                    ConnectorVerifyOutcome::StillUncertain {
                        detail: format!(
                            "no matching message returned by bounded Gmail Sent search for {primary_to}; verify Sent folder before retrying"
                        ),
                    }
                }
            }
            Ok(out) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!(
                    "gws gmail list failed: {}",
                    redact_secrets(out.stderr.trim())
                ),
            },
            Err(e) => ConnectorVerifyOutcome::StillUncertain {
                detail: redact_secrets(&e),
            },
        }
    }
}

async fn run_gws_command(
    runner: &dyn CommandRunner,
    bin: &str,
    argv: &[String],
    timeout: Duration,
    label: &str,
) -> ConnectorDeliveryOutcome {
    match runner.run(bin, argv, timeout).await {
        Err(e) => ConnectorDeliveryOutcome::AmbiguousFailure {
            message: redact_secrets(&e),
        },
        Ok(out) if out.timed_out => ConnectorDeliveryOutcome::AmbiguousFailure {
            message: redact_secrets(&out.stderr),
        },
        Ok(out) if out.status_code == 0 => {
            let parsed: Value = serde_json::from_str(out.stdout.trim())
                .unwrap_or_else(|_| json!({ "stdout": redact_secrets(out.stdout.trim()) }));
            let external_id = parsed
                .get("id")
                .or_else(|| parsed.get("message").and_then(|m| m.get("id")))
                .and_then(Value::as_str)
                .map(ToString::to_string)
                .unwrap_or_else(|| format!("{label}-ok"));
            ConnectorDeliveryOutcome::Delivered {
                external_id: external_id.clone(),
                external_url: None,
                summary: format!("gws {label} succeeded ({external_id})"),
                raw_response: parsed,
            }
        }
        Ok(out) => {
            let lower = out.stderr.to_ascii_lowercase();
            let is_definite = lower.contains("invalid")
                || lower.contains("400")
                || lower.contains("401")
                || lower.contains("403")
                || lower.contains("unauthenticated");
            if is_definite {
                ConnectorDeliveryOutcome::DefiniteFailure {
                    message: redact_secrets(out.stderr.trim()),
                    retryable_after_edit: true,
                }
            } else {
                ConnectorDeliveryOutcome::AmbiguousFailure {
                    message: redact_secrets(out.stderr.trim()),
                }
            }
        }
    }
}

/// Pure dry-run email adapter that never spawns a subprocess or sends email.
#[derive(Debug, Default, Clone)]
pub struct DryRunEmailAdapter;

#[async_trait]
impl EmailAdapter for DryRunEmailAdapter {
    async fn create_draft(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome {
        ConnectorDeliveryOutcome::Delivered {
            external_id: format!("dry-run-draft:{}", msg.subject),
            external_url: None,
            summary: format!("dry-run email draft to {}", msg.to.join(", ")),
            raw_response: json!({ "dry_run": true, "mode": "draft", "to": msg.to }),
        }
    }

    async fn send_email(&self, msg: &EmailMessage) -> ConnectorDeliveryOutcome {
        ConnectorDeliveryOutcome::Delivered {
            external_id: format!("dry-run-send:{}", msg.subject),
            external_url: None,
            summary: format!("dry-run email send to {}", msg.to.join(", ")),
            raw_response: json!({ "dry_run": true, "mode": "send", "to": msg.to }),
        }
    }

    async fn verify_sent(&self, msg: &EmailMessage, _draft_id: &str) -> ConnectorVerifyOutcome {
        ConnectorVerifyOutcome::ConfirmedNotSent {
            detail: format!("dry-run adapter never sends real emails ({})", msg.subject),
        }
    }
}

/// [`ExternalConnector`] bridging `DraftConnector::Gmail` onto any [`EmailAdapter`].
#[derive(Clone)]
pub struct GmailConnector {
    adapter: Arc<dyn EmailAdapter>,
}

impl GmailConnector {
    pub fn new(adapter: Arc<dyn EmailAdapter>) -> Self {
        Self { adapter }
    }
}

#[async_trait]
impl ExternalConnector for GmailConnector {
    fn connector_kind(&self) -> DraftConnector {
        DraftConnector::Gmail
    }

    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome {
        let msg = match EmailMessage::from_payload(&draft.payload_json) {
            Ok(m) => m,
            Err(e) => {
                return ConnectorDeliveryOutcome::DefiniteFailure {
                    message: e,
                    retryable_after_edit: true,
                };
            }
        };
        match draft.action_kind.as_str() {
            "create_draft" | "draft_email" | "gmail_draft" => self.adapter.create_draft(&msg).await,
            _ => self.adapter.send_email(&msg).await,
        }
    }

    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome {
        let msg = match EmailMessage::from_payload(&draft.payload_json) {
            Ok(m) => m,
            Err(e) => {
                return ConnectorVerifyOutcome::StillUncertain { detail: e };
            }
        };
        self.adapter.verify_sent(&msg, &draft.draft_id).await
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Mutex;

    use qm_core::{DraftState, PolicyClass};

    use super::*;
    use crate::connectors::CommandOutput;

    struct FakeGwsRunner {
        calls: Mutex<Vec<(String, Vec<String>)>>,
        reply: CommandOutput,
    }

    #[async_trait]
    impl CommandRunner for FakeGwsRunner {
        async fn run(
            &self,
            program: &str,
            args: &[String],
            _timeout: Duration,
        ) -> Result<CommandOutput, String> {
            self.calls
                .lock()
                .unwrap()
                .push((program.to_string(), args.to_vec()));
            Ok(self.reply.clone())
        }
    }

    #[tokio::test]
    async fn gws_email_adapter_invokes_gws_gmail_send_and_verify_with_fake_runner() {
        let runner = Arc::new(FakeGwsRunner {
            calls: Mutex::new(Vec::new()),
            reply: CommandOutput {
                status_code: 0,
                stdout: r#"{"id":"msg-12345","threadId":"thr-1"}"#.into(),
                stderr: String::new(),
                timed_out: false,
            },
        });
        let adapter = Arc::new(GwsEmailAdapter::with_runner(
            GwsEmailConfig::default(),
            runner.clone(),
        ));
        let conn = GmailConnector::new(adapter);

        let draft = DraftAction {
            draft_id: "drf-0123456789ab".into(),
            connector: DraftConnector::Gmail,
            action_kind: "send_email".into(),
            risk_class: PolicyClass::Class7,
            state: DraftState::Sending,
            revision: 1,
            target_summary: "alice@example.com".into(),
            payload_json: json!({
                "to": "alice@example.com",
                "cc": "bob@example.com",
                "subject": "Status",
                "body": "All green!"
            }),
            payload_sha256: "a".repeat(64),
            rationale: "send".into(),
            source_turn_id: None,
            task_id: None,
            approved_by: "travis".into(),
            approved_via: "webauthn".into(),
            approved_digest: "a".repeat(64),
            approved_at: Some("2026-12-26T00:00:00Z".into()),
            webauthn_challenge_id: "chl-1".into(),
            send_fencing: 1,
            attempt_started_at: None,
            delivery_artifact_id: None,
            error_detail: String::new(),
            expires_at: "2026-12-29T00:00:00Z".into(),
            created_at: "2026-12-26T00:00:00Z".into(),
            updated_at: "2026-12-26T00:00:00Z".into(),
        };

        let out = conn.execute_approved(&draft).await;
        assert!(matches!(
            out,
            ConnectorDeliveryOutcome::Delivered { ref external_id, .. } if external_id == "msg-12345"
        ));
        let calls = runner.calls.lock().unwrap();
        assert_eq!(calls.len(), 1);
        assert_eq!(calls[0].0, "gws");
        assert_eq!(calls[0].1[0], "gmail");
        assert_eq!(calls[0].1[1], "+send");
        assert!(calls[0].1.contains(&"alice@example.com".to_string()));
        assert!(calls[0].1.contains(&"--cc".to_string()));
    }

    #[tokio::test]
    async fn gws_verify_sent_is_conservative_on_empty_or_unparseable_responses() {
        let msg = EmailMessage {
            to: vec!["alice@example.com".into()],
            cc: Vec::new(),
            bcc: Vec::new(),
            subject: "Status".into(),
            body: "All green!".into(),
            thread_id: None,
        };

        let found_adapter = GwsEmailAdapter::with_runner(
            GwsEmailConfig::default(),
            Arc::new(FakeGwsRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: r#"{"messages":[{"id":"m-99"}]}"#.into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            found_adapter.verify_sent(&msg, "drf-0123456789ab").await,
            ConnectorVerifyOutcome::ConfirmedSent { ref external_id, .. } if external_id == "m-99"
        ));

        for raw in ["", "not-json", r#"{"messages":[]}"#, r#"{"error":"quota"}"#] {
            let inc_adapter = GwsEmailAdapter::with_runner(
                GwsEmailConfig::default(),
                Arc::new(FakeGwsRunner {
                    calls: Mutex::new(Vec::new()),
                    reply: CommandOutput {
                        status_code: 0,
                        stdout: raw.into(),
                        stderr: String::new(),
                        timed_out: false,
                    },
                }),
            );
            assert!(matches!(
                inc_adapter.verify_sent(&msg, "drf-0123456789ab").await,
                ConnectorVerifyOutcome::StillUncertain { .. }
            ));
        }
    }
}
