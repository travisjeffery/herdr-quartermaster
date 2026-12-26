//! `mcp-mux` connector client (`http://127.0.0.1:9444/<upstream>/mcp`) with
//! strict upstream allowlist that unconditionally refuses `"admitter"` at both
//! construction and call time, plus [`SlackConnector`], [`LinearConnector`],
//! and [`NotionConnector`].

use std::collections::BTreeSet;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, UNIX_EPOCH};

use async_trait::async_trait;
use qm_core::{parse_rfc3339_utc, DraftAction, DraftConnector};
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

/// Safety margin (seconds) subtracted from `attempt_started_at` when checking
/// whether a bounded history window covers an ambiguous send attempt.
const RECONCILE_CLOCK_SKEW_MARGIN_SECS: f64 = 60.0;

/// Unwraps and validates an HTTP 200 `mcp-mux` JSON-RPC / MCP tool response for
/// read-back verification. Rejects JSON-RPC errors, MCP `isError: true`, empty
/// or unparseable bodies (`{"raw": ...}`), and `"ok": false` error payloads so
/// callers fail closed to `StillUncertain`.
fn extract_mcp_verify_payload(body: &Value) -> Result<Value, String> {
    let Some(root) = body.as_object() else {
        return Err("MCP response body is not a JSON object".to_string());
    };
    if root.is_empty() {
        return Err("MCP response body is empty".to_string());
    }
    if let Some(err_obj) = root.get("error") {
        let msg = err_obj
            .get("message")
            .and_then(Value::as_str)
            .unwrap_or("JSON-RPC error payload");
        return Err(format!("MCP JSON-RPC error: {}", redact_secrets(msg)));
    }
    if root.contains_key("raw") && !root.contains_key("result") {
        return Err("MCP transport returned unparseable non-JSON body".to_string());
    }

    let target = root.get("result").unwrap_or(body);
    let Some(target_obj) = target.as_object() else {
        return Err("MCP result payload is not a JSON object".to_string());
    };
    if target_obj.is_empty() {
        return Err("MCP result payload is empty".to_string());
    }
    if target_obj
        .get("isError")
        .or_else(|| target_obj.get("is_error"))
        .and_then(Value::as_bool)
        == Some(true)
    {
        return Err("MCP tool response reported isError=true".to_string());
    }

    let unwrapped = if let Some(content) = target_obj.get("content").and_then(Value::as_array) {
        let mut parsed_item: Option<Value> = None;
        for item in content {
            if let Some(text) = item.get("text").and_then(Value::as_str) {
                let trimmed = text.trim();
                if trimmed.is_empty() {
                    continue;
                }
                let parsed = serde_json::from_str::<Value>(trimmed).map_err(|_| {
                    "MCP content text is not valid structured JSON for read-back".to_string()
                })?;
                parsed_item = Some(parsed);
                break;
            }
        }
        parsed_item
            .ok_or_else(|| "MCP content array contained no structured JSON payload".to_string())?
    } else {
        target.clone()
    };

    if let Some(obj) = unwrapped.as_object() {
        if obj.is_empty() {
            return Err("MCP unwrapped payload is empty".to_string());
        }
        if obj.get("ok").and_then(Value::as_bool) == Some(false) {
            let err_msg = obj
                .get("error")
                .and_then(Value::as_str)
                .unwrap_or("ok=false");
            return Err(format!(
                "upstream reported error: {}",
                redact_secrets(err_msg)
            ));
        }
        if let Some(err_val) = obj.get("error") {
            if !err_val.is_null() && err_val != &Value::Bool(false) {
                let msg = err_val
                    .as_str()
                    .map(redact_secrets)
                    .unwrap_or_else(|| "error payload".to_string());
                return Err(format!("upstream returned error field: {msg}"));
            }
        }
    }

    Ok(unwrapped)
}

fn parse_attempt_epoch_secs(draft: &DraftAction) -> Option<f64> {
    let raw = draft.attempt_started_at.as_deref()?;
    let st = parse_rfc3339_utc(raw).ok()?;
    let dur = st.duration_since(UNIX_EPOCH).ok()?;
    Some(dur.as_secs_f64())
}

fn parse_slack_ts(val: &Value) -> Option<f64> {
    val.as_str()
        .and_then(|s| s.trim().parse::<f64>().ok())
        .or_else(|| val.as_f64())
}

fn slack_text_matches(msg_text: &str, expected: &str) -> bool {
    let a = msg_text.trim();
    let b = expected.trim();
    !b.is_empty() && (a == b || a.contains(b))
}

/// Recursively inspects structured entity/comment JSON objects for `needle` in
/// content/title/body fields and returns `(id, url)` of the matching entity.
fn find_matching_structured_item(
    val: &Value,
    needle: &str,
    fields: &[&str],
) -> Option<(Option<String>, Option<String>)> {
    let trimmed = needle.trim();
    if trimmed.is_empty() {
        return None;
    }
    match val {
        Value::Object(map) => {
            for field in fields {
                if let Some(s) = map.get(*field).and_then(Value::as_str) {
                    if s.contains(trimmed) {
                        let id = map
                            .get("id")
                            .or_else(|| map.get("identifier"))
                            .or_else(|| map.get("page_id"))
                            .and_then(Value::as_str)
                            .map(ToString::to_string);
                        let url = map
                            .get("url")
                            .or_else(|| map.get("permalink"))
                            .and_then(Value::as_str)
                            .map(ToString::to_string);
                        return Some((id, url));
                    }
                }
            }
            for child in map.values() {
                if let Some(found) = find_matching_structured_item(child, trimmed, fields) {
                    return Some(found);
                }
            }
            None
        }
        Value::Array(items) => {
            for item in items {
                if let Some(found) = find_matching_structured_item(item, trimmed, fields) {
                    return Some(found);
                }
            }
            None
        }
        _ => None,
    }
}

fn explicit_pagination_complete(val: &Value) -> bool {
    if val.get("has_more").and_then(Value::as_bool) == Some(false) {
        return true;
    }
    if val.get("complete").and_then(Value::as_bool) == Some(true)
        && val.get("has_more").and_then(Value::as_bool) != Some(true)
    {
        return true;
    }
    if let Some(pi) = val.get("pageInfo").and_then(Value::as_object) {
        if pi.get("hasNextPage").and_then(Value::as_bool) == Some(false) {
            return true;
        }
    }
    false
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
            .map(str::trim)
            .unwrap_or("");
        let expected_text = draft
            .payload_json
            .get("text")
            .or_else(|| draft.payload_json.get("payload"))
            .and_then(Value::as_str)
            .map(str::trim)
            .unwrap_or("");
        if channel.is_empty() || expected_text.is_empty() {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload lacks channel/text for Slack read-back verification"
                    .to_string(),
            };
        }

        let thread_ts = draft
            .payload_json
            .get("thread_ts")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let attempt_secs = parse_attempt_epoch_secs(draft);

        let (tool, mut args) = if let Some(ts) = thread_ts {
            (
                "conversations_replies",
                json!({ "channel_id": channel, "ts": ts, "limit": 100 }),
            )
        } else {
            (
                "conversations_history",
                json!({ "channel_id": channel, "limit": 100 }),
            )
        };
        if let Some(secs) = attempt_secs {
            let oldest = (secs - RECONCILE_CLOCK_SKEW_MARGIN_SECS).max(0.0);
            args["oldest"] = json!(format!("{oldest:.6}"));
        }

        let res = self.client.call_tool("slack", tool, &args).await;
        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let payload = match extract_mcp_verify_payload(&resp.body) {
                    Ok(p) => p,
                    Err(detail) => {
                        return ConnectorVerifyOutcome::StillUncertain {
                            detail: format!("Slack read-back inconclusive: {detail}"),
                        };
                    }
                };
                let Some(messages) = payload.get("messages").and_then(Value::as_array) else {
                    return ConnectorVerifyOutcome::StillUncertain {
                        detail: "Slack read-back missing `messages` array".to_string(),
                    };
                };

                // 1. Positive presence check across structured message entries.
                for msg in messages {
                    if let Some(text) = msg.get("text").and_then(Value::as_str) {
                        if slack_text_matches(text, expected_text) {
                            let ts = msg
                                .get("ts")
                                .or_else(|| msg.get("message_ts"))
                                .and_then(Value::as_str)
                                .map(ToString::to_string)
                                .unwrap_or_else(|| format!("slack-verified-{}", draft.draft_id));
                            let url = msg
                                .get("permalink")
                                .and_then(Value::as_str)
                                .map(ToString::to_string);
                            return ConnectorVerifyOutcome::ConfirmedSent {
                                external_id: ts,
                                external_url: url,
                                summary: format!("verified message present in Slack {channel}"),
                                raw_response: redact_json_secrets(&payload),
                            };
                        }
                    }
                }

                // 2. Conservative proven-absent check: require explicit `ok: true` AND
                //    proof that the returned window covers the attempt time completely.
                let ok_true = payload.get("ok").and_then(Value::as_bool) == Some(true);
                if !ok_true {
                    return ConnectorVerifyOutcome::StillUncertain {
                        detail: "Slack read-back lacked explicit `ok: true`; cannot prove absence"
                            .to_string(),
                    };
                }

                let has_more = payload.get("has_more").and_then(Value::as_bool);
                let window_complete = has_more == Some(false);
                let window_spans_before_attempt = match attempt_secs {
                    Some(t) => messages
                        .iter()
                        .filter_map(|m| m.get("ts").and_then(parse_slack_ts))
                        .any(|msg_ts| msg_ts < t - RECONCILE_CLOCK_SKEW_MARGIN_SECS),
                    None => false,
                };

                if window_complete || window_spans_before_attempt {
                    ConnectorVerifyOutcome::ConfirmedNotSent {
                        detail: format!(
                            "verified absent across complete Slack {channel} window covering attempt"
                        ),
                    }
                } else {
                    ConnectorVerifyOutcome::StillUncertain {
                        detail: format!(
                            "Slack {channel} read-back was bounded/truncated (has_more={has_more:?}) and does not prove the attempt window is covered"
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
        let needle = draft
            .payload_json
            .get("body")
            .or_else(|| draft.payload_json.get("title"))
            .or_else(|| draft.payload_json.get("description"))
            .and_then(Value::as_str)
            .map(str::trim)
            .unwrap_or("");
        if needle.is_empty() {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload lacks body/title/description for Linear read-back"
                    .to_string(),
            };
        }

        let exact_id = draft
            .payload_json
            .get("issueId")
            .or_else(|| draft.payload_json.get("id"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());

        let (used_exact_fetch, res) = if let Some(eid) = exact_id {
            (
                true,
                self.client
                    .call_tool("linear", "RetrieveEntities", &json!({ "ids": [eid] }))
                    .await,
            )
        } else {
            let query = draft
                .payload_json
                .get("title")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .unwrap_or(&draft.target_summary);
            (
                false,
                self.client
                    .call_tool("linear", "SearchEntities", &json!({ "query": query }))
                    .await,
            )
        };

        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let payload = match extract_mcp_verify_payload(&resp.body) {
                    Ok(p) => p,
                    Err(detail) => {
                        return ConnectorVerifyOutcome::StillUncertain {
                            detail: format!("Linear read-back inconclusive: {detail}"),
                        };
                    }
                };

                if let Some((found_id, found_url)) = find_matching_structured_item(
                    &payload,
                    needle,
                    &["body", "title", "description"],
                ) {
                    let ext_id = found_id
                        .or_else(|| extract_first_string(&payload, &["id", "identifier"]))
                        .unwrap_or_else(|| format!("linear-verified-{}", draft.draft_id));
                    return ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ext_id,
                        external_url: found_url
                            .or_else(|| extract_first_string(&payload, &["url"])),
                        summary: format!("verified Linear write for {}", draft.target_summary),
                        raw_response: redact_json_secrets(&payload),
                    };
                }

                // Only prove absence for an exact entity lookup whose target entity and
                // non-truncated fields/comments are positively present. Bounded fuzzy
                // searches (`SearchEntities`) cannot prove absence.
                if used_exact_fetch {
                    let entity = find_linear_entity_by_id(&payload, exact_id.unwrap_or(""));
                    if let Some(ent) = entity {
                        let is_comment = draft.action_kind.to_ascii_lowercase().contains("comment");
                        let complete_view = if is_comment {
                            ent.get("comments").is_some_and(|c| {
                                explicit_pagination_complete(c)
                                    || explicit_pagination_complete(&payload)
                            })
                        } else {
                            ent.get("title").is_some()
                                || ent.get("description").is_some()
                                || explicit_pagination_complete(&payload)
                        };
                        if complete_view {
                            return ConnectorVerifyOutcome::ConfirmedNotSent {
                                detail: format!(
                                    "verified absent in complete Linear entity read-back for {}",
                                    draft.target_summary
                                ),
                            };
                        }
                    }
                }

                ConnectorVerifyOutcome::StillUncertain {
                    detail: format!(
                        "Linear read-back did not find {} and did not prove a complete result set; verify in Linear before retrying",
                        draft.target_summary
                    ),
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

fn find_linear_entity_by_id<'a>(payload: &'a Value, id: &str) -> Option<&'a Value> {
    let matches_id = |obj: &Value| {
        obj.get("id").and_then(Value::as_str) == Some(id)
            || obj.get("identifier").and_then(Value::as_str) == Some(id)
    };
    if matches_id(payload) {
        return Some(payload);
    }
    for key in ["entities", "issues", "nodes", "results", "items"] {
        if let Some(arr) = payload.get(key).and_then(Value::as_array) {
            if let Some(found) = arr.iter().find(|item| matches_id(item)) {
                return Some(found);
            }
        }
    }
    if let Some(issue) = payload.get("issue") {
        if matches_id(issue) {
            return Some(issue);
        }
    }
    None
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
        let needle = draft
            .payload_json
            .get("content")
            .or_else(|| draft.payload_json.get("title"))
            .or_else(|| draft.payload_json.get("rich_text"))
            .and_then(Value::as_str)
            .map(str::trim)
            .unwrap_or("");
        if needle.is_empty() {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload lacks content/title/rich_text for Notion read-back"
                    .to_string(),
            };
        }

        let page_id = draft
            .payload_json
            .get("page_id")
            .or_else(|| draft.payload_json.get("id"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let is_comment = draft.action_kind.to_ascii_lowercase().contains("comment");

        enum NotionProbeKind {
            FetchPage(String),
            GetComments,
            Search,
        }

        let (probe_kind, res) = match page_id {
            Some(pid) if is_comment => (
                NotionProbeKind::GetComments,
                self.client
                    .call_tool("notion", "notion-get-comments", &json!({ "page_id": pid }))
                    .await,
            ),
            Some(pid) => (
                NotionProbeKind::FetchPage(pid.to_string()),
                self.client
                    .call_tool("notion", "notion-fetch", &json!({ "id": pid }))
                    .await,
            ),
            None => (
                NotionProbeKind::Search,
                self.client
                    .call_tool(
                        "notion",
                        "notion-search",
                        &json!({ "query": draft.target_summary }),
                    )
                    .await,
            ),
        };

        match res {
            Ok(resp) if (200..300).contains(&resp.status_code) => {
                let payload = match extract_mcp_verify_payload(&resp.body) {
                    Ok(p) => p,
                    Err(detail) => {
                        return ConnectorVerifyOutcome::StillUncertain {
                            detail: format!("Notion read-back inconclusive: {detail}"),
                        };
                    }
                };

                if let Some((found_id, found_url)) = find_matching_structured_item(
                    &payload,
                    needle,
                    &[
                        "content",
                        "markdown",
                        "title",
                        "rich_text",
                        "text",
                        "plain_text",
                    ],
                ) {
                    let ext_id = found_id
                        .or_else(|| extract_first_string(&payload, &["id", "page_id"]))
                        .unwrap_or_else(|| format!("notion-verified-{}", draft.draft_id));
                    return ConnectorVerifyOutcome::ConfirmedSent {
                        external_id: ext_id,
                        external_url: found_url
                            .or_else(|| extract_first_string(&payload, &["url"])),
                        summary: format!("verified Notion write for {}", draft.target_summary),
                        raw_response: redact_json_secrets(&payload),
                    };
                }

                // Conservative proven-absent check:
                // - `notion-fetch`: exact page ID matches, content/markdown/title is present, and not truncated.
                // - `notion-get-comments`: comments array present AND `has_more: false`.
                // - `notion-search`: bounded/eventually-consistent search can NEVER prove absence.
                match probe_kind {
                    NotionProbeKind::FetchPage(expected_pid) => {
                        let id_matches = payload.get("id").and_then(Value::as_str)
                            == Some(expected_pid.as_str())
                            || payload.get("page_id").and_then(Value::as_str)
                                == Some(expected_pid.as_str());
                        let has_body_field = payload.get("content").is_some()
                            || payload.get("markdown").is_some()
                            || payload.get("title").is_some();
                        let truncated = payload.get("truncated").and_then(Value::as_bool)
                            == Some(true)
                            || payload.get("has_more").and_then(Value::as_bool) == Some(true);
                        if id_matches && has_body_field && !truncated {
                            return ConnectorVerifyOutcome::ConfirmedNotSent {
                                detail: format!(
                                    "verified absent in complete Notion page fetch for {expected_pid}"
                                ),
                            };
                        }
                    }
                    NotionProbeKind::GetComments => {
                        let has_list = payload.get("results").and_then(Value::as_array).is_some()
                            || payload.get("comments").and_then(Value::as_array).is_some();
                        if has_list && explicit_pagination_complete(&payload) {
                            return ConnectorVerifyOutcome::ConfirmedNotSent {
                                detail: format!(
                                    "verified absent in complete Notion comment list for {}",
                                    draft.target_summary
                                ),
                            };
                        }
                    }
                    NotionProbeKind::Search => {}
                }

                ConnectorVerifyOutcome::StillUncertain {
                    detail: format!(
                        "Notion read-back did not find {} and did not prove a complete/untruncated view; verify in Notion before retrying",
                        draft.target_summary
                    ),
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

    struct StaticMcpTransport {
        status_code: u16,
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
                status_code: self.status_code,
                body: self.body.clone(),
            })
        }
    }

    fn client_with_response(status_code: u16, body: Value) -> Arc<McpMuxClient> {
        Arc::new(
            McpMuxClient::with_transport(
                McpMuxConfig::default(),
                Arc::new(StaticMcpTransport { status_code, body }),
            )
            .unwrap(),
        )
    }

    fn sample_draft(
        connector: DraftConnector,
        action_kind: &str,
        payload_json: Value,
        attempt_started_at: Option<&str>,
    ) -> DraftAction {
        DraftAction {
            draft_id: "drf-0123456789ab".into(),
            connector,
            action_kind: action_kind.into(),
            risk_class: qm_core::PolicyClass::Class6,
            state: qm_core::DraftState::SendUncertain,
            revision: 1,
            target_summary: "target".into(),
            payload_json,
            payload_sha256: "a".repeat(64),
            rationale: "test".into(),
            source_turn_id: None,
            task_id: None,
            approved_by: "travis".into(),
            approved_via: "desk_session".into(),
            approved_digest: "a".repeat(64),
            approved_at: Some("2026-12-26T00:00:00Z".into()),
            webauthn_challenge_id: String::new(),
            send_fencing: 1,
            attempt_started_at: attempt_started_at.map(ToString::to_string),
            delivery_artifact_id: None,
            error_detail: "timeout".into(),
            expires_at: "2026-12-29T00:00:00Z".into(),
            created_at: "2026-12-26T00:00:00Z".into(),
            updated_at: "2026-12-26T00:00:01Z".into(),
        }
    }

    #[tokio::test]
    async fn slack_verify_delivery_found_proven_absent_and_inconclusive() {
        let draft = sample_draft(
            DraftConnector::Slack,
            "post_message",
            json!({ "channel": "C123", "text": "deploy complete" }),
            // 2026-12-26T00:00:00Z = 1798243200
            Some("2026-12-26T00:00:00Z"),
        );

        // 1. Found inside MCP content JSON wrapper -> ConfirmedSent.
        let found_inner = json!({
            "ok": true,
            "has_more": true,
            "messages": [
                { "ts": "1798243205.000100", "text": "deploy complete", "permalink": "https://slack.example/p1" }
            ]
        });
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "result": {
                    "isError": false,
                    "content": [{ "type": "text", "text": found_inner.to_string() }]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::ConfirmedSent { ref external_id, .. } if external_id == "1798243205.000100"
        ));

        // 2. Proven absent via explicit `ok: true, has_more: false` -> ConfirmedNotSent.
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({ "result": { "ok": true, "has_more": false, "messages": [{ "ts": "1798243202.000100", "text": "other" }] } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        // 3. Proven absent via bounded page spanning strictly before attempt - 60s -> ConfirmedNotSent.
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({
                "result": {
                    "ok": true,
                    "has_more": true,
                    "messages": [
                        { "ts": "1798243250.000100", "text": "newer" },
                        { "ts": "1798243100.000100", "text": "older before attempt" }
                    ]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        // 4. Inconclusive: bounded window (`has_more: true`) does NOT reach before attempt -> StillUncertain.
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({
                "result": {
                    "ok": true,
                    "has_more": true,
                    "messages": [
                        { "ts": "1798243300.000100", "text": "msg 1" },
                        { "ts": "1798243210.000100", "text": "msg 2" }
                    ]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 5. Inconclusive: `ok: false` inside HTTP 200 -> StillUncertain.
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({ "result": { "ok": false, "error": "ratelimited", "messages": [] } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 6. Inconclusive: MCP `isError: true` inside HTTP 200 -> StillUncertain.
        let conn = SlackConnector::new(client_with_response(
            200,
            json!({ "result": { "isError": true, "content": [{ "type": "text", "text": "{\"ok\":true,\"messages\":[]}" }] } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 7. Inconclusive: unparseable / raw or empty body inside HTTP 200 -> StillUncertain.
        for bad_body in [
            json!({}),
            Value::Null,
            json!({ "raw": "<html>gateway timeout</html>" }),
            json!({ "error": { "code": -32000, "message": "upstream failure" } }),
        ] {
            let conn = SlackConnector::new(client_with_response(200, bad_body));
            assert!(matches!(
                conn.verify_delivery(&draft).await,
                ConnectorVerifyOutcome::StillUncertain { .. }
            ));
        }
    }

    #[tokio::test]
    async fn linear_verify_delivery_found_proven_absent_and_inconclusive() {
        let comment_draft = sample_draft(
            DraftConnector::Linear,
            "PostComment",
            json!({ "issueId": "INF-42", "body": "Shipped PR #572" }),
            Some("2026-12-26T00:00:00Z"),
        );

        // 1. Found -> ConfirmedSent.
        let conn = LinearConnector::new(client_with_response(
            200,
            json!({
                "result": {
                    "entities": [{
                        "id": "INF-42",
                        "url": "https://linear.app/o/issue/INF-42",
                        "comments": {
                            "nodes": [{ "id": "cmt-1", "body": "Shipped PR #572" }],
                            "pageInfo": { "hasNextPage": false }
                        }
                    }]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::ConfirmedSent { .. }
        ));

        // 2. Proven absent: exact entity fetched with `hasNextPage: false` -> ConfirmedNotSent.
        let conn = LinearConnector::new(client_with_response(
            200,
            json!({
                "result": {
                    "entities": [{
                        "id": "INF-42",
                        "comments": {
                            "nodes": [{ "id": "cmt-0", "body": "earlier comment" }],
                            "pageInfo": { "hasNextPage": false }
                        }
                    }]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        // 3. Inconclusive: paginated comments (`hasNextPage: true`) -> StillUncertain.
        let conn = LinearConnector::new(client_with_response(
            200,
            json!({
                "result": {
                    "entities": [{
                        "id": "INF-42",
                        "comments": {
                            "nodes": [{ "id": "cmt-0", "body": "earlier comment" }],
                            "pageInfo": { "hasNextPage": true }
                        }
                    }]
                }
            }),
        ));
        assert!(matches!(
            conn.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 4. Inconclusive: bounded SearchEntities (no issueId) missing needle -> StillUncertain.
        let create_draft = sample_draft(
            DraftConnector::Linear,
            "CreateIssue",
            json!({ "title": "New infra ticket" }),
            Some("2026-12-26T00:00:00Z"),
        );
        let conn = LinearConnector::new(client_with_response(
            200,
            json!({ "result": { "entities": [] } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&create_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 5. Inconclusive: MCP `isError: true` -> StillUncertain.
        let conn = LinearConnector::new(client_with_response(
            200,
            json!({ "result": { "isError": true, "content": [{ "type": "text", "text": "auth error" }] } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));
    }

    #[tokio::test]
    async fn notion_verify_delivery_found_proven_absent_and_inconclusive() {
        let page_draft = sample_draft(
            DraftConnector::Notion,
            "notion-update-page",
            json!({ "page_id": "pg-99", "content": "Sprint 2 summary" }),
            Some("2026-12-26T00:00:00Z"),
        );

        // 1. Found -> ConfirmedSent.
        let conn = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "id": "pg-99", "content": "Intro\nSprint 2 summary", "url": "https://notion.so/pg-99" } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&page_draft).await,
            ConnectorVerifyOutcome::ConfirmedSent { .. }
        ));

        // 2. Proven absent on complete untruncated page fetch -> ConfirmedNotSent.
        let conn = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "id": "pg-99", "content": "Only old text", "truncated": false } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&page_draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        // 3. Inconclusive on truncated page fetch -> StillUncertain.
        let conn = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "id": "pg-99", "content": "Only old text", "truncated": true } }),
        ));
        assert!(matches!(
            conn.verify_delivery(&page_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 4. Comment verification: `has_more: false` proves absent, `has_more: true` is StillUncertain.
        let comment_draft = sample_draft(
            DraftConnector::Notion,
            "notion-create-comment",
            json!({ "page_id": "pg-99", "content": "Looks good!" }),
            Some("2026-12-26T00:00:00Z"),
        );
        let conn_complete = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "results": [], "has_more": false } }),
        ));
        assert!(matches!(
            conn_complete.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));
        let conn_partial = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "results": [], "has_more": true } }),
        ));
        assert!(matches!(
            conn_partial.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        // 5. Bounded `notion-search` (no page_id) never proves absence -> StillUncertain.
        let search_draft = sample_draft(
            DraftConnector::Notion,
            "notion-create-pages",
            json!({ "title": "Weekly Update" }),
            Some("2026-12-26T00:00:00Z"),
        );
        let conn_search = NotionConnector::new(client_with_response(
            200,
            json!({ "result": { "results": [] } }),
        ));
        assert!(matches!(
            conn_search.verify_delivery(&search_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));
    }
}
