use std::collections::BTreeMap;
use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use qm_core::{is_valid_herdr_token_key, PaneMetadata, PANE_METADATA_MAX_TOKENS};
use serde::de::DeserializeOwned;
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::unix::{OwnedReadHalf, OwnedWriteHalf};
use tokio::net::UnixStream;
use tokio::time::timeout;

use crate::error::HerdrError;
use crate::protocol::{
    evaluate_agent_readiness, resolve_socket_path, AgentInfo, AgentReadiness, AgentViewStatus,
    OpenedTab, OpenedWorkspace, PaneInfo, PaneProcessInfo, RpcRequest, RpcResponse, StartedAgent,
    TabInfo, WorkspaceInfo, WorktreeInfo, RPC_CLIENT_ID,
};

pub const DEFAULT_RPC_TIMEOUT: Duration = Duration::from_secs(10);
pub const DEFAULT_AGENT_START_TIMEOUT_MS: u64 = 30_000;
pub const DEFAULT_SOCKET_POOL_SIZE: usize = 4;
const MAX_RESPONSE_LINE_BYTES: usize = 4 * 1024 * 1024;

/// Observability counters for [`HerdrSocketClient`]'s persistent Unix-socket pool.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct HerdrPoolStats {
    pub connects: u64,
    pub reuses: u64,
    pub reconnects: u64,
    pub idle_connections: usize,
}

struct PooledSocketConn {
    reader: BufReader<OwnedReadHalf>,
    writer: OwnedWriteHalf,
}

struct SocketPool {
    max_idle: usize,
    idle: Mutex<Vec<PooledSocketConn>>,
    connects: AtomicU64,
    reuses: AtomicU64,
    reconnects: AtomicU64,
}

impl SocketPool {
    fn new(max_idle: usize) -> Self {
        Self {
            max_idle,
            idle: Mutex::new(Vec::with_capacity(max_idle)),
            connects: AtomicU64::new(0),
            reuses: AtomicU64::new(0),
            reconnects: AtomicU64::new(0),
        }
    }

    fn checkout(&self) -> Option<PooledSocketConn> {
        if self.max_idle == 0 {
            return None;
        }
        let mut guard = self.idle.lock().unwrap_or_else(|e| e.into_inner());
        guard.pop()
    }

    fn checkin(&self, conn: PooledSocketConn) {
        if self.max_idle == 0 {
            return;
        }
        let mut guard = self.idle.lock().unwrap_or_else(|e| e.into_inner());
        if guard.len() < self.max_idle {
            guard.push(conn);
        }
    }

    fn stats(&self) -> HerdrPoolStats {
        let idle_connections = self.idle.lock().unwrap_or_else(|e| e.into_inner()).len();
        HerdrPoolStats {
            connects: self.connects.load(Ordering::Relaxed),
            reuses: self.reuses.load(Ordering::Relaxed),
            reconnects: self.reconnects.load(Ordering::Relaxed),
            idle_connections,
        }
    }
}

impl fmt::Debug for SocketPool {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let stats = self.stats();
        f.debug_struct("SocketPool")
            .field("max_idle", &self.max_idle)
            .field("stats", &stats)
            .finish()
    }
}

enum ExchangeError {
    Eof,
    Transport {
        context: String,
        source: std::io::Error,
    },
    Protocol(HerdrError),
}

async fn connect_pooled(path: &Path) -> Result<PooledSocketConn, HerdrError> {
    let stream = match UnixStream::connect(path).await {
        Ok(s) => s,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            return Err(HerdrError::SocketNotFound(path.to_path_buf()));
        }
        Err(source) => {
            return Err(HerdrError::Connect {
                path: path.to_path_buf(),
                source,
            });
        }
    };
    let (reader, writer) = stream.into_split();
    Ok(PooledSocketConn {
        reader: BufReader::new(reader),
        writer,
    })
}

async fn read_bounded_line(
    reader: &mut BufReader<OwnedReadHalf>,
    method: &str,
) -> Result<String, ExchangeError> {
    let mut buf: Vec<u8> = Vec::new();
    loop {
        let available = reader
            .fill_buf()
            .await
            .map_err(|source| ExchangeError::Transport {
                context: format!("read herdr response for {method}"),
                source,
            })?;
        if available.is_empty() {
            if buf.is_empty() {
                return Err(ExchangeError::Eof);
            }
            break;
        }
        if let Some(pos) = available.iter().position(|&b| b == b'\n') {
            let take = pos + 1;
            if buf.len() + take > MAX_RESPONSE_LINE_BYTES {
                reader.consume(take);
                return Err(ExchangeError::Protocol(HerdrError::Protocol(format!(
                    "herdr response for {method} exceeded {MAX_RESPONSE_LINE_BYTES} bytes"
                ))));
            }
            buf.extend_from_slice(&available[..take]);
            reader.consume(take);
            break;
        }
        let len = available.len();
        if buf.len() + len >= MAX_RESPONSE_LINE_BYTES {
            reader.consume(len);
            return Err(ExchangeError::Protocol(HerdrError::Protocol(format!(
                "herdr response for {method} exceeded {MAX_RESPONSE_LINE_BYTES} bytes"
            ))));
        }
        buf.extend_from_slice(available);
        reader.consume(len);
    }

    String::from_utf8(buf).map_err(|err| {
        ExchangeError::Protocol(HerdrError::Protocol(format!(
            "herdr response for {method} was not valid UTF-8: {err}"
        )))
    })
}

async fn exchange_on_conn(
    conn: &mut PooledSocketConn,
    method: &str,
    payload: &[u8],
) -> Result<Result<Value, HerdrError>, ExchangeError> {
    conn.writer
        .write_all(payload)
        .await
        .map_err(|source| ExchangeError::Transport {
            context: format!("write herdr request {method}"),
            source,
        })?;
    conn.writer
        .flush()
        .await
        .map_err(|source| ExchangeError::Transport {
            context: format!("flush herdr request {method}"),
            source,
        })?;

    let line = read_bounded_line(&mut conn.reader, method).await?;
    let resp: RpcResponse = serde_json::from_str(&line).map_err(|err| {
        ExchangeError::Protocol(HerdrError::Protocol(format!(
            "decode herdr response for {method}: {err}"
        )))
    })?;
    if let Some(err) = resp.error {
        return Ok(Err(HerdrError::Rpc {
            method: method.to_string(),
            code: err.code,
            message: err.message,
        }));
    }
    Ok(Ok(resp.result.unwrap_or_else(|| json!({}))))
}

/// Direct Unix-socket JSON-RPC client for Herdr's protocol 22 API.
///
/// Maintains a bounded persistent Unix-socket connection pool shared across
/// clones so sweeps and concurrent reconciliation passes avoid per-RPC
/// connect/teardown churn while transparently reconnecting if the server
/// closes idle or single-request connections.
#[derive(Debug, Clone)]
pub struct HerdrSocketClient {
    socket_path: PathBuf,
    default_timeout: Duration,
    pool: Arc<SocketPool>,
}

impl HerdrSocketClient {
    pub fn new(socket_path: impl Into<PathBuf>) -> Self {
        Self {
            socket_path: socket_path.into(),
            default_timeout: DEFAULT_RPC_TIMEOUT,
            pool: Arc::new(SocketPool::new(DEFAULT_SOCKET_POOL_SIZE)),
        }
    }

    /// Creates a client using `$HERDR_SOCKET_PATH`, `$HERDR_SESSION`,
    /// `config_override`, or `~/.config/herdr/herdr.sock`.
    pub fn from_env(config_override: Option<&str>) -> Self {
        Self::new(resolve_socket_path(config_override))
    }

    pub fn with_timeout(mut self, timeout: Duration) -> Self {
        self.default_timeout = timeout;
        self
    }

    /// Configures the maximum number of idle persistent Unix-socket connections
    /// kept in the pool (`0` disables pooling and opens a fresh socket per RPC).
    pub fn with_pool_size(mut self, max_idle: usize) -> Self {
        self.pool = Arc::new(SocketPool::new(max_idle));
        self
    }

    pub fn pool_stats(&self) -> HerdrPoolStats {
        self.pool.stats()
    }

    pub fn socket_path(&self) -> &Path {
        &self.socket_path
    }

    /// Sends one line-delimited JSON-RPC request to the Herdr Unix socket and
    /// returns the decoded `result` JSON value, reusing a pooled persistent
    /// connection when available and transparently reconnecting on stale EOF.
    pub async fn call(
        &self,
        method: &str,
        params: Value,
        call_timeout: Duration,
    ) -> Result<Value, HerdrError> {
        let effective_timeout = if call_timeout.is_zero() {
            self.default_timeout
        } else {
            call_timeout
        };
        let path = self.socket_path.clone();
        let method_owned = method.to_string();
        let pool = Arc::clone(&self.pool);

        let req = RpcRequest {
            id: RPC_CLIENT_ID,
            method: &method_owned,
            params,
        };
        let mut payload = serde_json::to_vec(&req)
            .map_err(|err| HerdrError::Protocol(format!("encode {method_owned}: {err}")))?;
        payload.push(b'\n');

        timeout(effective_timeout, async move {
            // 1. Try a pooled persistent connection first.
            if let Some(mut conn) = pool.checkout() {
                match exchange_on_conn(&mut conn, &method_owned, &payload).await {
                    Ok(rpc_result) => {
                        pool.reuses.fetch_add(1, Ordering::Relaxed);
                        pool.checkin(conn);
                        return rpc_result;
                    }
                    Err(ExchangeError::Eof | ExchangeError::Transport { .. }) => {
                        // Server closed an idle or single-request socket; drop
                        // the stale connection and reconnect cleanly once.
                        pool.reconnects.fetch_add(1, Ordering::Relaxed);
                    }
                    Err(ExchangeError::Protocol(err)) => {
                        // Do not return a desynchronized stream to the pool.
                        return Err(err);
                    }
                }
            }

            // 2. Connect fresh and execute the RPC.
            let mut conn = connect_pooled(&path).await?;
            pool.connects.fetch_add(1, Ordering::Relaxed);
            match exchange_on_conn(&mut conn, &method_owned, &payload).await {
                Ok(rpc_result) => {
                    pool.checkin(conn);
                    rpc_result
                }
                Err(ExchangeError::Eof) => Err(HerdrError::Protocol(format!(
                    "herdr closed socket before responding to {method_owned}"
                ))),
                Err(ExchangeError::Transport { context, source }) => {
                    Err(HerdrError::Io { context, source })
                }
                Err(ExchangeError::Protocol(err)) => Err(err),
            }
        })
        .await
        .map_err(|_| HerdrError::Timeout {
            method: method.to_string(),
            timeout: effective_timeout,
        })?
    }

    pub async fn ping(&self) -> Result<(), HerdrError> {
        let _ = self.call("ping", json!({}), self.default_timeout).await?;
        Ok(())
    }

    pub async fn agent_list(&self) -> Result<Vec<AgentInfo>, HerdrError> {
        let res = self
            .call("agent.list", json!({}), self.default_timeout)
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            agents: Vec<AgentInfo>,
        }
        let out: Out = decode_result("agent.list", res)?;
        Ok(out.agents)
    }

    pub async fn agent_get(&self, target: &str) -> Result<AgentInfo, HerdrError> {
        let res = self
            .call(
                "agent.get",
                json!({ "target": target }),
                self.default_timeout,
            )
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            agent: AgentInfo,
        }
        let out: Out = decode_result("agent.get", res)?;
        Ok(out.agent)
    }

    /// Queries Herdr `agent.get` for readiness signals (`interactive_ready`,
    /// `launch_pending`, `agent_status`) without breaking minimal socket stubs
    /// that omit `agent.get`.
    pub async fn agent_readiness(&self, target: &str) -> Result<AgentReadiness, HerdrError> {
        let res = match self
            .call(
                "agent.get",
                json!({ "target": target }),
                self.default_timeout,
            )
            .await
        {
            Ok(val) => val,
            Err(HerdrError::Rpc { code, message, .. }) => {
                return match code.as_str() {
                    "agent_not_found" | "pane_not_found" => Ok(AgentReadiness::NotFound),
                    "agent_not_ready" => Ok(AgentReadiness::NotReady { reason: message }),
                    "unknown_method" | "method_not_found" => Ok(AgentReadiness::Unsupported),
                    _ => Err(HerdrError::Rpc {
                        method: "agent.get".to_string(),
                        code,
                        message,
                    }),
                };
            }
            Err(err) => return Err(err),
        };

        let Some(agent_val) = res.get("agent").filter(|v| !v.is_null()) else {
            return Ok(AgentReadiness::Unsupported);
        };

        #[derive(serde::Deserialize)]
        struct RawReadiness {
            #[serde(default)]
            agent_status: String,
            #[serde(default)]
            interactive_ready: Option<bool>,
            #[serde(default)]
            launch_pending: Option<bool>,
        }

        let raw: RawReadiness = decode_result("agent.get", agent_val.clone())?;
        Ok(evaluate_agent_readiness(
            &raw.agent_status,
            raw.interactive_ready,
            raw.launch_pending,
        ))
    }

    pub async fn agent_start(
        &self,
        name: &str,
        kind: &str,
        pane_id: &str,
        args: &[String],
        timeout_ms: u64,
    ) -> Result<StartedAgent, HerdrError> {
        let effective_ms = timeout_ms.clamp(3_001, 300_000);
        let rpc_timeout = Duration::from_millis(effective_ms + 10_000);
        let mut params = serde_json::Map::new();
        params.insert("name".to_string(), json!(name));
        params.insert("kind".to_string(), json!(kind));
        params.insert("pane_id".to_string(), json!(pane_id));
        params.insert("timeout_ms".to_string(), json!(effective_ms));
        if !args.is_empty() {
            params.insert("args".to_string(), json!(args));
        }
        let res = self
            .call("agent.start", Value::Object(params), rpc_timeout)
            .await?;
        decode_result("agent.start", res)
    }

    pub async fn agent_prompt(&self, target: &str, text: &str) -> Result<AgentInfo, HerdrError> {
        let res = self
            .call(
                "agent.prompt",
                json!({ "target": target, "text": text }),
                self.default_timeout,
            )
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            agent: AgentInfo,
        }
        let out: Out = decode_result("agent.prompt", res)?;
        Ok(out.agent)
    }

    pub async fn agent_focus(&self, target: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "agent.focus",
                json!({ "target": target }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn agent_rename(&self, target: &str, name: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "agent.rename",
                json!({ "target": target, "name": name }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    /// Sets Herdr's agent sidebar view (`agent.view.set`) to sort agents by
    /// `state_change_seq` descending (most recently prompted/finished at top).
    pub async fn agent_view_set_recent(
        &self,
        source: &str,
        label: &str,
    ) -> Result<AgentViewStatus, HerdrError> {
        let trimmed_source = source.trim();
        if trimmed_source.is_empty() {
            return Err(HerdrError::InvalidInput(
                "agent.view.set requires a non-empty source".to_string(),
            ));
        }
        let mut params = serde_json::Map::new();
        params.insert("source".to_string(), json!(trimmed_source));
        if !label.trim().is_empty() {
            params.insert("label".to_string(), json!(label.trim()));
        }
        params.insert(
            "sort".to_string(),
            json!([{ "field": "state_change_seq", "order": "desc" }]),
        );
        let res = self
            .call(
                "agent.view.set",
                Value::Object(params),
                self.default_timeout,
            )
            .await?;
        decode_result("agent.view.set", res)
    }

    /// Clears a custom Herdr agent sidebar view (`agent.view.clear`), restoring
    /// `config.toml`'s configured `agent_panel_sort`.
    pub async fn agent_view_clear(
        &self,
        source: Option<&str>,
    ) -> Result<AgentViewStatus, HerdrError> {
        let params = match source.map(str::trim).filter(|s| !s.is_empty()) {
            Some(s) => json!({ "source": s }),
            None => json!({}),
        };
        let res = self
            .call("agent.view.clear", params, self.default_timeout)
            .await?;
        decode_result("agent.view.clear", res)
    }

    pub async fn workspace_list(&self) -> Result<Vec<WorkspaceInfo>, HerdrError> {
        let res = self
            .call("workspace.list", json!({}), self.default_timeout)
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            workspaces: Vec<WorkspaceInfo>,
        }
        let out: Out = decode_result("workspace.list", res)?;
        Ok(out.workspaces)
    }

    pub async fn workspace_get(&self, workspace_id: &str) -> Result<WorkspaceInfo, HerdrError> {
        let res = self
            .call(
                "workspace.get",
                json!({ "workspace_id": workspace_id }),
                self.default_timeout,
            )
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            workspace: WorkspaceInfo,
        }
        let out: Out = decode_result("workspace.get", res)?;
        Ok(out.workspace)
    }

    pub async fn workspace_create(
        &self,
        cwd: &str,
        label: &str,
        env: &BTreeMap<String, String>,
        focus: bool,
    ) -> Result<OpenedWorkspace, HerdrError> {
        let mut params = serde_json::Map::new();
        params.insert("cwd".to_string(), json!(cwd));
        params.insert("label".to_string(), json!(label));
        params.insert("focus".to_string(), json!(focus));
        if !env.is_empty() {
            params.insert("env".to_string(), json!(env));
        }
        let res = self
            .call(
                "workspace.create",
                Value::Object(params),
                self.default_timeout,
            )
            .await?;
        parse_opened_workspace("workspace.create", res)
    }

    pub async fn workspace_focus(&self, workspace_id: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "workspace.focus",
                json!({ "workspace_id": workspace_id }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn workspace_close(&self, workspace_id: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "workspace.close",
                json!({ "workspace_id": workspace_id }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn tab_create(
        &self,
        workspace_id: &str,
        cwd: &str,
        label: &str,
        env: &BTreeMap<String, String>,
        focus: bool,
    ) -> Result<OpenedTab, HerdrError> {
        let mut params = serde_json::Map::new();
        params.insert("workspace_id".to_string(), json!(workspace_id));
        params.insert("cwd".to_string(), json!(cwd));
        params.insert("label".to_string(), json!(label));
        params.insert("focus".to_string(), json!(focus));
        if !env.is_empty() {
            params.insert("env".to_string(), json!(env));
        }
        let res = self
            .call("tab.create", Value::Object(params), self.default_timeout)
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            tab: TabInfo,
            #[serde(default)]
            root_pane: PaneInfo,
        }
        let out: Out = decode_result("tab.create", res)?;
        if out.root_pane.pane_id.is_empty() {
            return Err(HerdrError::Protocol(
                "herdr tab.create returned no root_pane.pane_id".to_string(),
            ));
        }
        Ok(OpenedTab {
            workspace_id: if out.tab.workspace_id.is_empty() {
                workspace_id.to_string()
            } else {
                out.tab.workspace_id
            },
            tab_id: out.tab.tab_id,
            pane_id: out.root_pane.pane_id,
        })
    }

    pub async fn tab_rename(&self, tab_id: &str, label: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "tab.rename",
                json!({ "tab_id": tab_id, "label": label }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn tab_close(&self, tab_id: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "tab.close",
                json!({ "tab_id": tab_id }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn pane_list(&self, workspace_id: Option<&str>) -> Result<Vec<PaneInfo>, HerdrError> {
        let params = match workspace_id.map(str::trim).filter(|s| !s.is_empty()) {
            Some(ws) => json!({ "workspace_id": ws }),
            None => json!({}),
        };
        let res = self.call("pane.list", params, self.default_timeout).await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            panes: Vec<PaneInfo>,
        }
        let out: Out = decode_result("pane.list", res)?;
        Ok(out.panes)
    }

    pub async fn pane_get(&self, pane_id: &str) -> Result<PaneInfo, HerdrError> {
        let res = self
            .call(
                "pane.get",
                json!({ "pane_id": pane_id }),
                self.default_timeout,
            )
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            pane: PaneInfo,
        }
        let out: Out = decode_result("pane.get", res)?;
        Ok(out.pane)
    }

    /// Returns true if the pane's terminal viewport is currently scrolled up
    /// (`scroll.offset_from_bottom > 0`). Fails open (`Ok(false)`) when `pane.get`
    /// is unsupported or returns no scroll metadata.
    pub async fn pane_is_scrolled(&self, pane_id: &str) -> Result<bool, HerdrError> {
        let trimmed = pane_id.trim();
        if trimmed.is_empty() {
            return Ok(false);
        }
        let res = match self
            .call(
                "pane.get",
                json!({ "pane_id": trimmed }),
                self.default_timeout,
            )
            .await
        {
            Ok(val) => val,
            Err(HerdrError::Rpc { ref code, .. })
                if code == "pane_not_found"
                    || code == "unknown_method"
                    || code == "method_not_found" =>
            {
                return Ok(false);
            }
            Err(err) => return Err(err),
        };
        let offset = res
            .pointer("/pane/scroll/offset_from_bottom")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        Ok(offset > 0)
    }

    /// Reports display-only metadata (`pane.report_metadata`) for `pane_id`.
    ///
    /// Omits `ttl_ms` so task metadata persists across idle periods without
    /// expiring. Token entries with `None` serialize as JSON `null` to clear
    /// stale tokens on the pane.
    pub async fn pane_report_metadata(
        &self,
        pane_id: &str,
        metadata: &PaneMetadata,
    ) -> Result<(), HerdrError> {
        let trimmed_pane = pane_id.trim();
        if trimmed_pane.is_empty() {
            return Err(HerdrError::InvalidInput(
                "pane.report_metadata requires a non-empty pane_id".to_string(),
            ));
        }
        let trimmed_source = metadata.source.trim();
        if trimmed_source.is_empty() {
            return Err(HerdrError::InvalidInput(
                "pane.report_metadata requires a non-empty source".to_string(),
            ));
        }
        if metadata.tokens.len() > PANE_METADATA_MAX_TOKENS {
            return Err(HerdrError::InvalidInput(format!(
                "pane.report_metadata supports at most {PANE_METADATA_MAX_TOKENS} tokens"
            )));
        }
        for key in metadata.tokens.keys() {
            if !is_valid_herdr_token_key(key) {
                return Err(HerdrError::InvalidInput(format!(
                    "invalid Herdr metadata token key {key:?}"
                )));
            }
        }

        let mut params = serde_json::Map::new();
        params.insert("pane_id".to_string(), json!(trimmed_pane));
        params.insert("source".to_string(), json!(trimmed_source));
        if let Some(ref title) = metadata.title {
            if !title.trim().is_empty() {
                params.insert("title".to_string(), json!(title));
            }
        }
        if let Some(ref display_agent) = metadata.display_agent {
            if !display_agent.trim().is_empty() {
                params.insert("display_agent".to_string(), json!(display_agent));
            }
        }
        if !metadata.tokens.is_empty() {
            params.insert("tokens".to_string(), json!(metadata.tokens));
        }
        let _ = self
            .call(
                "pane.report_metadata",
                Value::Object(params),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn pane_process_info(&self, pane_id: &str) -> Result<PaneProcessInfo, HerdrError> {
        let res = self
            .call(
                "pane.process_info",
                json!({ "pane_id": pane_id }),
                self.default_timeout,
            )
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            process_info: PaneProcessInfo,
        }
        let out: Out = decode_result("pane.process_info", res)?;
        Ok(out.process_info)
    }

    pub async fn pane_focus(&self, pane_id: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "pane.focus",
                json!({ "pane_id": pane_id }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn pane_close(&self, pane_id: &str) -> Result<(), HerdrError> {
        let _ = self
            .call(
                "pane.close",
                json!({ "pane_id": pane_id }),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn pane_send_input(
        &self,
        pane_id: &str,
        text: Option<&str>,
        keys: &[String],
    ) -> Result<(), HerdrError> {
        let mut params = serde_json::Map::new();
        params.insert("pane_id".to_string(), json!(pane_id));
        if let Some(t) = text {
            params.insert("text".to_string(), json!(t));
        }
        if !keys.is_empty() {
            params.insert("keys".to_string(), json!(keys));
        }
        let _ = self
            .call(
                "pane.send_input",
                Value::Object(params),
                self.default_timeout,
            )
            .await?;
        Ok(())
    }

    pub async fn worktree_list(&self, cwd: &str) -> Result<Vec<WorktreeInfo>, HerdrError> {
        let res = self
            .call("worktree.list", json!({ "cwd": cwd }), self.default_timeout)
            .await?;
        #[derive(serde::Deserialize)]
        struct Out {
            #[serde(default)]
            worktrees: Vec<WorktreeInfo>,
        }
        let out: Out = decode_result("worktree.list", res)?;
        Ok(out.worktrees)
    }

    pub async fn worktree_open(
        &self,
        cwd: &str,
        path: &str,
        label: &str,
        focus: bool,
    ) -> Result<OpenedWorkspace, HerdrError> {
        let res = self
            .call(
                "worktree.open",
                json!({
                    "cwd": cwd,
                    "path": path,
                    "label": label,
                    "focus": focus,
                }),
                Duration::from_secs(60),
            )
            .await?;
        parse_opened_workspace("worktree.open", res)
    }

    /// Focuses a recorded dispatch in Herdr, preferring `agent.focus`, falling
    /// back to `pane.focus` (if the agent exited to shell), and finally
    /// `workspace.focus`.
    pub async fn focus_dispatch(
        &self,
        workspace_id: &str,
        pane_id: &str,
        agent_name: &str,
    ) -> Result<String, HerdrError> {
        let mut last_err: Option<HerdrError> = None;

        if !agent_name.trim().is_empty() {
            match self.agent_focus(agent_name.trim()).await {
                Ok(()) => return Ok(format!("agent:{}", agent_name.trim())),
                Err(err) if is_not_found_or_unknown(&err) => {
                    last_err = Some(err);
                }
                Err(err) => return Err(err),
            }
        }

        if !pane_id.trim().is_empty() {
            match self.pane_focus(pane_id.trim()).await {
                Ok(()) => return Ok(format!("pane:{}", pane_id.trim())),
                Err(err) if is_not_found_or_unknown(&err) => {
                    last_err = Some(err);
                }
                Err(err) => return Err(err),
            }
        }

        if !workspace_id.trim().is_empty() {
            self.workspace_focus(workspace_id.trim()).await?;
            return Ok(format!("workspace:{}", workspace_id.trim()));
        }

        Err(last_err.unwrap_or_else(|| {
            HerdrError::InvalidInput("dispatch record has no focusable target".to_string())
        }))
    }
}

fn is_not_found_or_unknown(err: &HerdrError) -> bool {
    matches!(
        err,
        HerdrError::Rpc { code, .. }
            if code.contains("not_found")
                || code == "unknown_method"
                || code == "method_not_found"
    )
}

fn decode_result<T: DeserializeOwned>(method: &str, val: Value) -> Result<T, HerdrError> {
    serde_json::from_value(val)
        .map_err(|err| HerdrError::Protocol(format!("decode herdr {method} result: {err}")))
}

fn parse_opened_workspace(method: &str, res: Value) -> Result<OpenedWorkspace, HerdrError> {
    #[derive(serde::Deserialize)]
    struct Out {
        #[serde(default)]
        workspace: WorkspaceInfo,
        #[serde(default)]
        tab: Option<TabInfo>,
        #[serde(default)]
        root_pane: PaneInfo,
        #[serde(default)]
        worktree: Option<WorktreeInfo>,
        #[serde(default)]
        already_open: bool,
    }
    let out: Out = decode_result(method, res)?;
    if out.root_pane.pane_id.is_empty() {
        return Err(HerdrError::Protocol(format!(
            "herdr {method} returned no root_pane.pane_id"
        )));
    }
    let path = out
        .worktree
        .map(|w| w.path)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            out.workspace
                .worktree
                .as_ref()
                .map(|w| w.checkout_path.clone())
                .filter(|s| !s.is_empty())
        })
        .or_else(|| out.root_pane.cwd.clone().filter(|s| !s.is_empty()));
    let tab_id = out
        .tab
        .map(|t| t.tab_id)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            if out.root_pane.tab_id.is_empty() {
                None
            } else {
                Some(out.root_pane.tab_id.clone())
            }
        });
    Ok(OpenedWorkspace {
        workspace_id: out.workspace.workspace_id,
        tab_id,
        pane_id: out.root_pane.pane_id,
        path,
        already_open: out.already_open,
    })
}
