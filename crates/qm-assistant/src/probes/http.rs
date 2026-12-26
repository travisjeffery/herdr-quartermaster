//! Strictly read-only HTTP GET/HEAD watch probe behind an injectable
//! [`HttpTransport`] trait (so tests never make real network requests).

use std::sync::Arc;
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use qm_core::{sha256_hex, ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};

use crate::connectors::{CommandRunner, TokioCommandRunner};
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

const DEFAULT_HTTP_PROBE_TIMEOUT: Duration = Duration::from_secs(15);

/// Response returned by an [`HttpTransport`] read-only probe.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HttpResponse {
    pub status_code: u16,
    pub etag: Option<String>,
    pub body: String,
}

/// Strictly read-only HTTP transport (`GET` or `HEAD` only).
#[async_trait]
pub trait HttpTransport: Send + Sync {
    async fn fetch_readonly(
        &self,
        url: &str,
        method: &str,
        timeout: Duration,
    ) -> Result<HttpResponse, String>;
}

/// Production read-only HTTP transport backed by `curl` via [`CommandRunner`].
#[derive(Clone)]
pub struct CommandHttpTransport {
    curl_bin: String,
    runner: Arc<dyn CommandRunner>,
}

impl Default for CommandHttpTransport {
    fn default() -> Self {
        Self::new("curl")
    }
}

impl CommandHttpTransport {
    pub fn new(curl_bin: impl Into<String>) -> Self {
        Self::with_runner(curl_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(curl_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self {
            curl_bin: curl_bin.into(),
            runner,
        }
    }
}

#[async_trait]
impl HttpTransport for CommandHttpTransport {
    async fn fetch_readonly(
        &self,
        url: &str,
        method: &str,
        timeout: Duration,
    ) -> Result<HttpResponse, String> {
        let m = method.trim().to_ascii_uppercase();
        if m != "GET" && m != "HEAD" {
            return Err(format!(
                "http watch probe is strictly read-only (GET/HEAD); refused method {m:?}"
            ));
        }
        if !url.starts_with("https://") && !url.starts_with("http://") {
            return Err(format!(
                "http watch probe requires http(s) URL, got {url:?}"
            ));
        }
        let max_secs = timeout.as_secs().max(1).to_string();
        let mut argv = vec![
            "-sS".into(),
            "-L".into(),
            "--max-time".into(),
            max_secs,
            "-w".into(),
            "\n__QM_HTTP_STATUS__:%{http_code}".into(),
        ];
        if m == "HEAD" {
            argv.push("-I".into());
        } else {
            argv.push("-X".into());
            argv.push("GET".into());
        }
        argv.push(url.to_string());

        let out = self.runner.run(&self.curl_bin, &argv, timeout).await?;
        if out.timed_out {
            return Err(format!("http probe timed out: {}", out.stderr));
        }
        if out.status_code != 0 {
            return Err(format!(
                "curl exited {}: {}",
                out.status_code,
                redact_secrets(out.stderr.trim())
            ));
        }

        let (body, status_code) = match out.stdout.rsplit_once("\n__QM_HTTP_STATUS__:") {
            Some((b, code)) => (b.to_string(), code.trim().parse::<u16>().unwrap_or(0)),
            None => (out.stdout, 200),
        };

        Ok(HttpResponse {
            status_code,
            etag: None,
            body,
        })
    }
}

/// Read-only `http` probe supporting `expect_status`, `contains`, or body-hash change detection.
#[derive(Clone)]
pub struct HttpProbe {
    timeout: Duration,
    transport: Arc<dyn HttpTransport>,
}

impl HttpProbe {
    pub fn new(transport: Arc<dyn HttpTransport>) -> Self {
        Self {
            timeout: DEFAULT_HTTP_PROBE_TIMEOUT,
            transport,
        }
    }
}

#[async_trait]
impl WatchProbe for HttpProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::Http
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(url) = watch
            .probe_spec_json
            .get("url")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "http spec missing `url`".into(),
            };
        };
        let method = watch
            .probe_spec_json
            .get("method")
            .and_then(Value::as_str)
            .unwrap_or("GET")
            .trim()
            .to_ascii_uppercase();
        if method != "GET" && method != "HEAD" {
            return ProbeResult::Error {
                message: format!("http watch probe refuses mutating method {method:?}"),
            };
        }

        let resp = match self
            .transport
            .fetch_readonly(url, &method, self.timeout)
            .await
        {
            Ok(r) => r,
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let body_sha256 = sha256_hex(resp.body.as_bytes());
        let next_cursor = json!({
            "status_code": resp.status_code,
            "etag": resp.etag,
            "body_sha256": body_sha256,
        });
        let evidence = json!({
            "url": url,
            "method": method,
            "status_code": resp.status_code,
            "etag": resp.etag,
            "body_sha256": body_sha256,
        });

        let expect_status = watch
            .probe_spec_json
            .get("expect_status")
            .and_then(Value::as_u64)
            .map(|n| n as u16);
        let contains = watch
            .probe_spec_json
            .get("contains")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty());

        let prev_hash = watch.cursor_json.get("body_sha256").and_then(Value::as_str);
        let prev_status = watch
            .cursor_json
            .get("status_code")
            .and_then(Value::as_u64)
            .map(|n| n as u16);

        let matched = if expect_status.is_some() || contains.is_some() {
            let status_ok = expect_status.is_none_or(|s| resp.status_code == s);
            let body_ok = contains.is_none_or(|needle| resp.body.contains(needle));
            status_ok && body_ok
        } else {
            prev_hash.is_some_and(|p| p != body_sha256)
                || prev_status.is_some_and(|p| p != resp.status_code)
        };

        if !matched {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("HTTP {url} status={} unchanged", resp.status_code),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        let snippet: String = redact_secrets(&resp.body).chars().take(500).collect();
        ProbeResult::Triggered {
            next_cursor,
            summary: format!("HTTP {url} matched (status={})", resp.status_code),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "http".into(),
                item_id: url.to_string(),
                author: String::new(),
                timestamp: String::new(),
                content: format!("HTTP {} from {url}\n{snippet}", resp.status_code),
            }],
            next_check_override_secs: None,
        }
    }
}
