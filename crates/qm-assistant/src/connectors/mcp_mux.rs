//! `mcp-mux` connector client (`http://127.0.0.1:9444/<upstream>/mcp`) with
//! strict upstream allowlist that unconditionally refuses `"admitter"` at both
//! construction and call time, plus [`SlackConnector`], [`LinearConnector`],
//! and [`NotionConnector`].

use std::collections::BTreeSet;
use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use qm_core::{DraftAction, DraftConnector};
use serde_json::{json, Value};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;

use crate::connectors::{
    ConnectorDeliveryOutcome, ConnectorError, ConnectorVerifyOutcome, ExternalConnector,
    ZeroizedSecret,
};
use crate::policy::redact_json_secrets;
use crate::runner::redact_secrets;

/// Default eligible `mcp-mux` upstreams per design doc Section 1.3.
/// Notice `"admitter"` is explicitly excluded.
pub const ALLOWED_MCP_UPSTREAMS: &[&str] = &[
    "notion",
    "linear",
    "deployer",
    "grafana",
    "kubernetes",
    "radar",
    "victorialogs",
    "victoriametrics",
    "victoriatraces",
    "memory",
    "context7",
    "slack",
    "playwright",
    "unifi",
];

/// Hard-coded forbidden upstreams that MUST NEVER be wired or called.
pub const FORBIDDEN_MCP_UPSTREAMS: &[&str] = &["admitter"];

/// Returns `true` if `upstream` references `"admitter"` in any form.
pub fn is_forbidden_upstream(upstream: &str) -> bool {
    let norm = upstream.trim().to_ascii_lowercase();
    FORBIDDEN_MCP_UPSTREAMS
        .iter()
        .any(|f| norm == *f || norm.contains(f))
}

/// Validates that `upstream` is not forbidden (`admitter`) and is present in `allowed`.
pub fn validate_allowed_upstream(
    upstream: &str,
    allowed: &BTreeSet<String>,
) -> Result<String, ConnectorError> {
    let norm = upstream.trim().to_ascii_lowercase();
    if norm.is_empty() {
        return Err(ConnectorError::UpstreamNotAllowed(String::new()));
    }
    if is_forbidden_upstream(&norm) {
        return Err(ConnectorError::ForbiddenUpstream(norm));
    }
    if !allowed.contains(&norm) {
        return Err(ConnectorError::UpstreamNotAllowed(norm));
    }
    Ok(norm)
}

/// Configuration for [`McpMuxClient`].
#[derive(Debug, Clone)]
pub struct McpMuxConfig {
    pub base_url: String,
    pub allowed_upstreams: Vec<String>,
    pub bearer_token: Option<ZeroizedSecret>,
    pub timeout: Duration,
}

impl Default for McpMuxConfig {
    fn default() -> Self {
        Self {
            base_url: "http://127.0.0.1:9444".to_string(),
            allowed_upstreams: ALLOWED_MCP_UPSTREAMS
                .iter()
                .map(|s| (*s).to_string())
                .collect(),
            bearer_token: None,
            timeout: Duration::from_secs(20),
        }
    }
}

impl McpMuxConfig {
    /// Loads a bearer token from an env file (e.g. `$XDG_CONFIG_HOME/mcp-mux/mcp-mux.env`)
    /// into a [`ZeroizedSecret`] without logging or exposing its value.
    pub fn load_token_from_env_file(path: &Path) -> Result<Option<ZeroizedSecret>, String> {
        let raw = std::fs::read_to_string(path)
            .map_err(|e| format!("read mcp-mux env file {}: {e}", path.display()))?;
        for line in raw.lines() {
            let trimmed = line.trim();
            if trimmed.is_empty() || trimmed.starts_with('#') {
                continue;
            }
            let stripped = trimmed.strip_prefix("export ").unwrap_or(trimmed).trim();
            if let Some((k, v)) = stripped.split_once('=') {
                let key = k.trim();
                if matches!(
                    key,
                    "MCP_MUX_TOKEN" | "MCP_MUX_BEARER_TOKEN" | "BEARER_TOKEN" | "AUTH_TOKEN"
                ) {
                    let val = v.trim().trim_matches('"').trim_matches('\'');
                    if !val.is_empty() {
                        return Ok(Some(ZeroizedSecret::new(val)));
                    }
                }
            }
        }
        Ok(None)
    }
}

/// Raw MCP tool-call response returned by an [`McpMuxTransport`].
#[derive(Debug, Clone)]
pub struct McpTransportResponse {
    pub status_code: u16,
    pub body: Value,
}

/// Transport abstraction so tests can exercise [`McpMuxClient`] and connectors
/// without hitting any live `mcp-mux` server.
#[async_trait]
pub trait McpMuxTransport: Send + Sync {
    async fn call_json_rpc(
        &self,
        upstream: &str,
        tool_name: &str,
        arguments: &Value,
        bearer_token: Option<&ZeroizedSecret>,
        timeout: Duration,
    ) -> Result<McpTransportResponse, String>;
}

/// Production loopback-only HTTP/1.1 JSON-RPC 2.0 transport talking to
/// `http://127.0.0.1:<port>/<upstream>/mcp`.
#[derive(Debug, Clone)]
pub struct LoopbackHttpMcpTransport {
    host: String,
    port: u16,
}

impl LoopbackHttpMcpTransport {
    pub fn from_base_url(base_url: &str) -> Result<Self, ConnectorError> {
        let trimmed = base_url.trim().trim_end_matches('/');
        let rest = trimmed.strip_prefix("http://").ok_or_else(|| {
            ConnectorError::InvalidConfig("mcp_mux_url must use http:// on loopback".into())
        })?;
        let authority = rest.split('/').next().unwrap_or("");
        let (host, port) = if let Some(bracketed) = authority.strip_prefix('[') {
            let (h, tail) = bracketed
                .split_once(']')
                .ok_or_else(|| ConnectorError::InvalidConfig("malformed IPv6 host".into()))?;
            let port_str = tail.strip_prefix(':').unwrap_or("9444");
            let p: u16 = port_str
                .parse()
                .map_err(|_| ConnectorError::InvalidConfig("invalid mcp_mux_url port".into()))?;
            (h.to_string(), p)
        } else if let Some((h, port_str)) = authority.rsplit_once(':') {
            let p: u16 = port_str
                .parse()
                .map_err(|_| ConnectorError::InvalidConfig("invalid mcp_mux_url port".into()))?;
            (h.to_string(), p)
        } else {
            (authority.to_string(), 9444)
        };

        let is_loopback = matches!(host.as_str(), "127.0.0.1" | "localhost" | "::1");
        if !is_loopback {
            return Err(ConnectorError::InvalidConfig(format!(
                "mcp_mux_url host {host:?} must be loopback (127.0.0.1, localhost, or ::1) so bearer tokens never leave the host"
            )));
        }
        Ok(Self { host, port })
    }
}

#[async_trait]
impl McpMuxTransport for LoopbackHttpMcpTransport {
    async fn call_json_rpc(
        &self,
        upstream: &str,
        tool_name: &str,
        arguments: &Value,
        bearer_token: Option<&ZeroizedSecret>,
        timeout: Duration,
    ) -> Result<McpTransportResponse, String> {
        let addr = if self.host.contains(':') {
            format!("[{}]:{}", self.host, self.port)
        } else {
            format!("{}:{}", self.host, self.port)
        };
        let path = format!("/{upstream}/mcp");
        let rpc_body = serde_json::to_string(&json!({
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {
                "name": tool_name,
                "arguments": arguments,
            }
        }))
        .map_err(|e| e.to_string())?;

        let mut req = format!(
            "POST {path} HTTP/1.1\r\n\
             Host: {}\r\n\
             Content-Type: application/json\r\n\
             Accept: application/json\r\n\
             Content-Length: {}\r\n",
            addr,
            rpc_body.len()
        );
        if let Some(tok) = bearer_token {
            if !tok.is_empty() {
                req.push_str(&format!("Authorization: Bearer {}\r\n", tok.expose()));
            }
        }
        req.push_str("Connection: close\r\n\r\n");
        req.push_str(&rpc_body);

        let fut = async {
            let mut stream = TcpStream::connect(&addr)
                .await
                .map_err(|e| format!("connect mcp-mux {addr}: {e}"))?;
            stream
                .write_all(req.as_bytes())
                .await
                .map_err(|e| format!("write mcp-mux request: {e}"))?;
            stream
                .flush()
                .await
                .map_err(|e| format!("flush mcp-mux request: {e}"))?;

            let mut raw = Vec::new();
            stream
                .read_to_end(&mut raw)
                .await
                .map_err(|e| format!("read mcp-mux response: {e}"))?;
            let text = String::from_utf8_lossy(&raw);
            let Some((headers, body_part)) = text.split_once("\r\n\r\n") else {
                return Err("malformed HTTP response from mcp-mux".to_string());
            };
            let status_code: u16 = headers
                .lines()
                .next()
                .and_then(|l| l.split_whitespace().nth(1))
                .and_then(|s| s.parse().ok())
                .unwrap_or(500);
            let parsed = serde_json::from_str(body_part.trim())
                .unwrap_or_else(|_| json!({ "raw": redact_secrets(body_part.trim()) }));
            Ok(McpTransportResponse {
                status_code,
                body: parsed,
            })
        };

        match tokio::time::timeout(timeout, fut).await {
            Ok(res) => res,
            Err(_) => Err(format!(
                "mcp-mux call to {upstream}/{tool_name} timed out after {}s",
                timeout.as_secs()
            )),
        }
    }
}

/// Allowlist-enforcing `mcp-mux` client that refuses `"admitter"` at
/// construction AND at every call site.
#[derive(Clone)]
pub struct McpMuxClient {
    allowed_upstreams: BTreeSet<String>,
    bearer_token: Option<ZeroizedSecret>,
    timeout: Duration,
    transport: Arc<dyn McpMuxTransport>,
}

impl McpMuxClient {
    /// Constructs a production loopback [`McpMuxClient`], refusing `"admitter"`
    /// if present anywhere in `config.allowed_upstreams`.
    pub fn new(config: McpMuxConfig) -> Result<Self, ConnectorError> {
        let transport = Arc::new(LoopbackHttpMcpTransport::from_base_url(&config.base_url)?);
        Self::with_transport(config, transport)
    }

    /// Constructs an [`McpMuxClient`] with an injected [`McpMuxTransport`]
    /// (for unit/integration tests), still strictly refusing `"admitter"` at construction.
    pub fn with_transport(
        config: McpMuxConfig,
        transport: Arc<dyn McpMuxTransport>,
    ) -> Result<Self, ConnectorError> {
        let mut allowed = BTreeSet::new();
        for up in &config.allowed_upstreams {
            let norm = up.trim().to_ascii_lowercase();
            if norm.is_empty() {
                continue;
            }
            if is_forbidden_upstream(&norm) {
                return Err(ConnectorError::ForbiddenUpstream(norm));
            }
            if !ALLOWED_MCP_UPSTREAMS.contains(&norm.as_str()) {
                return Err(ConnectorError::UpstreamNotAllowed(norm));
            }
            allowed.insert(norm);
        }
        Ok(Self {
            allowed_upstreams: allowed,
            bearer_token: config.bearer_token,
            timeout: config.timeout,
            transport,
        })
    }

    pub fn allowed_upstreams(&self) -> &BTreeSet<String> {
        &self.allowed_upstreams
    }

    /// Calls `tool_name` on `upstream`, validating the allowlist and refusing
    /// `"admitter"` at call time as well as construction time.
    pub async fn call_tool(
        &self,
        upstream: &str,
        tool_name: &str,
        arguments: &Value,
    ) -> Result<McpTransportResponse, ConnectorError> {
        let norm_upstream = validate_allowed_upstream(upstream, &self.allowed_upstreams)?;
        if is_forbidden_upstream(tool_name) {
            return Err(ConnectorError::ForbiddenUpstream(tool_name.to_string()));
        }
        self.transport
            .call_json_rpc(
                &norm_upstream,
                tool_name,
                arguments,
                self.bearer_token.as_ref(),
                self.timeout,
            )
            .await
            .map_err(|e| ConnectorError::Transport(redact_secrets(&e)))
    }
}

fn classify_mcp_result(
    res: Result<McpTransportResponse, ConnectorError>,
    connector_label: &str,
    id_keys: &[&str],
) -> ConnectorDeliveryOutcome {
    match res {
        Err(ConnectorError::ForbiddenUpstream(u)) => ConnectorDeliveryOutcome::DefiniteFailure {
            message: format!("forbidden upstream {u:?}"),
            retryable_after_edit: false,
        },
        Err(ConnectorError::UpstreamNotAllowed(u)) => ConnectorDeliveryOutcome::DefiniteFailure {
            message: format!("upstream {u:?} not allowed"),
            retryable_after_edit: false,
        },
        Err(ConnectorError::InvalidPayload(msg)) | Err(ConnectorError::InvalidConfig(msg)) => {
            ConnectorDeliveryOutcome::DefiniteFailure {
                message: msg,
                retryable_after_edit: true,
            }
        }
        // Network/timeout/socket errors after writing are ambiguous -> SendUncertain!
        Err(ConnectorError::Transport(msg)) => ConnectorDeliveryOutcome::AmbiguousFailure {
            message: redact_secrets(&msg),
        },
        Ok(resp) if (200..300).contains(&resp.status_code) => {
            if let Some(err_obj) = resp.body.get("error") {
                let code = err_obj.get("code").and_then(Value::as_i64).unwrap_or(0);
                let msg = err_obj
                    .get("message")
                    .and_then(Value::as_str)
                    .unwrap_or("mcp-mux RPC error");
                // JSON-RPC invalid params / client error -> definite failure; server error -> ambiguous.
                if (-32603..=-32600).contains(&code) && code != -32603 {
                    return ConnectorDeliveryOutcome::DefiniteFailure {
                        message: redact_secrets(msg),
                        retryable_after_edit: true,
                    };
                }
                return ConnectorDeliveryOutcome::AmbiguousFailure {
                    message: redact_secrets(msg),
                };
            }
            let result_val = resp.body.get("result").unwrap_or(&resp.body);
            let external_id = extract_first_string(result_val, id_keys)
                .unwrap_or_else(|| format!("{connector_label}-ok"));
            let external_url = extract_first_string(result_val, &["url", "permalink", "html_url"]);
            ConnectorDeliveryOutcome::Delivered {
                external_id: external_id.clone(),
                external_url,
                summary: format!("{connector_label} delivered ({external_id})"),
                raw_response: redact_json_secrets(result_val),
            }
        }
        Ok(resp) if (400..500).contains(&resp.status_code) => {
            ConnectorDeliveryOutcome::DefiniteFailure {
                message: format!(
                    "{connector_label} rejected request with HTTP {}",
                    resp.status_code
                ),
                retryable_after_edit: true,
            }
        }
        Ok(resp) => ConnectorDeliveryOutcome::AmbiguousFailure {
            message: format!(
                "{connector_label} returned ambiguous HTTP {}",
                resp.status_code
            ),
        },
    }
}

fn extract_first_string(val: &Value, keys: &[&str]) -> Option<String> {
    for k in keys {
        if let Some(s) = val.get(*k).and_then(Value::as_str) {
            let t = s.trim();
            if !t.is_empty() {
                return Some(t.to_string());
            }
        }
    }
    if let Some(content) = val.get("content").and_then(Value::as_array) {
        for item in content {
            if let Some(text) = item.get("text").and_then(Value::as_str) {
                if let Ok(parsed) = serde_json::from_str::<Value>(text) {
                    for k in keys {
                        if let Some(s) = parsed.get(*k).and_then(Value::as_str) {
                            let t = s.trim();
                            if !t.is_empty() {
                                return Some(t.to_string());
                            }
                        }
                    }
                }
            }
        }
    }
    None
}

// ---------------------------------------------------------------------------
// Slack Connector (via mcp-mux "slack" upstream)
// ---------------------------------------------------------------------------

#[derive(Clone)]
pub struct SlackConnector {
    client: Arc<McpMuxClient>,
}

impl SlackConnector {
    pub fn new(client: Arc<McpMuxClient>) -> Self {
        Self { client }
    }
}

#[async_trait]
impl ExternalConnector for SlackConnector {
    fn connector_kind(&self) -> DraftConnector {
        DraftConnector::Slack
    }

    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome {
        let tool = match draft.action_kind.as_str() {
            "reactions_add" => "reactions_add",
            "reactions_remove" => "reactions_remove",
            _ => "conversations_add_message",
        };
        let res = self
            .client
            .call_tool("slack", tool, &draft.payload_json)
            .await;
        classify_mcp_result(res, "slack", &["ts", "message_ts", "id"])
    }

    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome {
        let channel = draft
            .payload_json
            .get("channel")
            .or_else(|| draft.payload_json.get("channel_id"))
            .and_then(Value::as_str)
            .unwrap_or("");
        let expected_text = draft
            .payload_json
            .get("text")
            .or_else(|| draft.payload_json.get("payload"))
            .and_then(Value::as_str)
            .unwrap_or("");
        if channel.is_empty() || expected_text.is_empty() {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload lacks channel/text for Slack read-back verification"
                    .to_string(),
            };
        }
        let res = self
            .client
            .call_tool(
                "slack",
                "conversations_history",
                &json!({ "channel_id": channel, "limit": 20 }),
            )
            .await;
        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let raw = resp.body.to_string();
                if raw.contains(expected_text) {
                    let ts = extract_first_string(&resp.body, &["ts", "message_ts"])
                        .unwrap_or_else(|| format!("slack-verified-{}", draft.draft_id));
                    ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ts,
                        external_url: extract_first_string(&resp.body, &["permalink"]),
                        summary: format!("verified message present in Slack {channel}"),
                        raw_response: redact_json_secrets(&resp.body),
                    }
                } else {
                    ConnectorVerifyOutcome::ConfirmedNotSent {
                        detail: format!(
                            "message text not found in recent history of Slack {channel}"
                        ),
                    }
                }
            }
            Ok(resp) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Slack history probe returned HTTP {}", resp.status_code),
            },
            Err(e) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Slack history probe failed: {e}"),
            },
        }
    }
}

// ---------------------------------------------------------------------------
// Linear Connector (via mcp-mux "linear" upstream)
// ---------------------------------------------------------------------------

#[derive(Clone)]
pub struct LinearConnector {
    client: Arc<McpMuxClient>,
}

impl LinearConnector {
    pub fn new(client: Arc<McpMuxClient>) -> Self {
        Self { client }
    }
}

#[async_trait]
impl ExternalConnector for LinearConnector {
    fn connector_kind(&self) -> DraftConnector {
        DraftConnector::Linear
    }

    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome {
        let res = self
            .client
            .call_tool("linear", &draft.action_kind, &draft.payload_json)
            .await;
        classify_mcp_result(res, "linear", &["id", "identifier", "issueId"])
    }

    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome {
        let query = draft
            .payload_json
            .get("issueId")
            .or_else(|| draft.payload_json.get("id"))
            .or_else(|| draft.payload_json.get("title"))
            .and_then(Value::as_str)
            .unwrap_or(&draft.target_summary);
        let res = self
            .client
            .call_tool("linear", "SearchEntities", &json!({ "query": query }))
            .await;
        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let needle = draft
                    .payload_json
                    .get("body")
                    .or_else(|| draft.payload_json.get("title"))
                    .and_then(Value::as_str)
                    .unwrap_or("");
                if !needle.is_empty() && resp.body.to_string().contains(needle) {
                    let ext_id = extract_first_string(&resp.body, &["id", "identifier"])
                        .unwrap_or_else(|| format!("linear-verified-{}", draft.draft_id));
                    ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ext_id,
                        external_url: extract_first_string(&resp.body, &["url"]),
                        summary: format!("verified Linear write for {}", draft.target_summary),
                        raw_response: redact_json_secrets(&resp.body),
                    }
                } else {
                    ConnectorVerifyOutcome::ConfirmedNotSent {
                        detail: format!("Linear read-back did not find {}", draft.target_summary),
                    }
                }
            }
            Ok(resp) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Linear verify probe returned HTTP {}", resp.status_code),
            },
            Err(e) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Linear verify probe failed: {e}"),
            },
        }
    }
}

// ---------------------------------------------------------------------------
// Notion Connector (via mcp-mux "notion" upstream)
// ---------------------------------------------------------------------------

#[derive(Clone)]
pub struct NotionConnector {
    client: Arc<McpMuxClient>,
}

impl NotionConnector {
    pub fn new(client: Arc<McpMuxClient>) -> Self {
        Self { client }
    }
}

#[async_trait]
impl ExternalConnector for NotionConnector {
    fn connector_kind(&self) -> DraftConnector {
        DraftConnector::Notion
    }

    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome {
        let res = self
            .client
            .call_tool("notion", &draft.action_kind, &draft.payload_json)
            .await;
        classify_mcp_result(res, "notion", &["id", "page_id", "comment_id"])
    }

    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome {
        let page_id = draft
            .payload_json
            .get("page_id")
            .or_else(|| draft.payload_json.get("id"))
            .and_then(Value::as_str);
        let res = if let Some(pid) = page_id {
            self.client
                .call_tool("notion", "notion-fetch", &json!({ "id": pid }))
                .await
        } else {
            self.client
                .call_tool(
                    "notion",
                    "notion-search",
                    &json!({ "query": draft.target_summary }),
                )
                .await
        };
        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let needle = draft
                    .payload_json
                    .get("content")
                    .or_else(|| draft.payload_json.get("title"))
                    .or_else(|| draft.payload_json.get("rich_text"))
                    .and_then(Value::as_str)
                    .unwrap_or("");
                if !needle.is_empty() && resp.body.to_string().contains(needle) {
                    let ext_id = extract_first_string(&resp.body, &["id", "page_id"])
                        .unwrap_or_else(|| format!("notion-verified-{}", draft.draft_id));
                    ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ext_id,
                        external_url: extract_first_string(&resp.body, &["url"]),
                        summary: format!("verified Notion write for {}", draft.target_summary),
                        raw_response: redact_json_secrets(&resp.body),
                    }
                } else {
                    ConnectorVerifyOutcome::ConfirmedNotSent {
                        detail: format!("Notion read-back did not find {}", draft.target_summary),
                    }
                }
            }
            Ok(resp) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Notion verify probe returned HTTP {}", resp.status_code),
            },
            Err(e) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("Notion verify probe failed: {e}"),
            },
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct PanicTransport;

    #[async_trait]
    impl McpMuxTransport for PanicTransport {
        async fn call_json_rpc(
            &self,
            _upstream: &str,
            _tool_name: &str,
            _arguments: &Value,
            _bearer_token: Option<&ZeroizedSecret>,
            _timeout: Duration,
        ) -> Result<McpTransportResponse, String> {
            panic!("transport must never be called for forbidden/unlisted upstreams");
        }
    }

    #[test]
    fn mcp_mux_refuses_admitter_at_construction() {
        let mut cfg = McpMuxConfig::default();
        cfg.allowed_upstreams.push("admitter".to_string());
        let err = McpMuxClient::with_transport(cfg, Arc::new(PanicTransport))
            .err()
            .expect("must refuse admitter at construction");
        assert!(matches!(err, ConnectorError::ForbiddenUpstream(_)));

        let mut cfg_upper = McpMuxConfig::default();
        cfg_upper.allowed_upstreams.push("ADMITTER".to_string());
        let err_upper = McpMuxClient::with_transport(cfg_upper, Arc::new(PanicTransport))
            .err()
            .expect("must refuse ADMITTER at construction");
        assert!(matches!(err_upper, ConnectorError::ForbiddenUpstream(_)));
    }

    #[tokio::test]
    async fn mcp_mux_refuses_admitter_and_unlisted_upstreams_at_call_time() {
        let client =
            McpMuxClient::with_transport(McpMuxConfig::default(), Arc::new(PanicTransport))
                .expect("default allowlist constructs cleanly");

        let err = client
            .call_tool("admitter", "request_access", &json!({}))
            .await
            .unwrap_err();
        assert!(matches!(err, ConnectorError::ForbiddenUpstream(_)));

        let err_tool = client
            .call_tool("slack", "admitter:request_access", &json!({}))
            .await
            .unwrap_err();
        assert!(matches!(err_tool, ConnectorError::ForbiddenUpstream(_)));

        let err_unknown = client
            .call_tool("evil_upstream", "do_thing", &json!({}))
            .await
            .unwrap_err();
        assert!(matches!(err_unknown, ConnectorError::UpstreamNotAllowed(_)));
    }

    #[test]
    fn mcp_mux_rejects_non_loopback_base_url() {
        let cfg = McpMuxConfig {
            base_url: "http://evil.example.com:9444".into(),
            ..Default::default()
        };
        let err = McpMuxClient::new(cfg)
            .err()
            .expect("non-loopback url must fail");
        assert!(matches!(err, ConnectorError::InvalidConfig(_)));
    }

    #[test]
    fn zeroized_secret_redacts_debug_and_display() {
        let sec = ZeroizedSecret::new("super-secret-token-xyz");
        assert_eq!(format!("{sec}"), "[REDACTED]");
        assert_eq!(format!("{sec:?}"), "[REDACTED]");
    }
}
