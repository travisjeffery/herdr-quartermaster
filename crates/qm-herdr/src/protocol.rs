use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use serde_json::Value;

pub const HERDR_SOCKET_PATH_ENV: &str = "HERDR_SOCKET_PATH";
pub const HERDR_SESSION_ENV: &str = "HERDR_SESSION";
pub const HERDR_PANE_ID_ENV: &str = "HERDR_PANE_ID";
pub const RPC_CLIENT_ID: &str = "quartermaster";

/// Resolves the local Herdr Unix socket path using Herdr's lookup order:
///
/// 1. `$HERDR_SOCKET_PATH`
/// 2. `$HERDR_SESSION` -> `<config_base>/herdr/sessions/<session>/herdr.sock`
/// 3. Optional `config_override` (`herdr_socket` in Quartermaster `config.toml`)
/// 4. `<config_base>/herdr/herdr.sock`
pub fn resolve_socket_path(config_override: Option<&str>) -> PathBuf {
    if let Ok(path) = std::env::var(HERDR_SOCKET_PATH_ENV) {
        let trimmed = path.trim();
        if !trimmed.is_empty() {
            return expand_tilde(trimmed);
        }
    }
    if let Ok(session) = std::env::var(HERDR_SESSION_ENV) {
        let sess = session.trim();
        if !sess.is_empty()
            && sess != "."
            && sess != ".."
            && !sess.contains('/')
            && !sess.contains('\\')
        {
            return config_base_dir()
                .join("herdr")
                .join("sessions")
                .join(sess)
                .join("herdr.sock");
        }
    }
    if let Some(path) = config_override.map(str::trim).filter(|s| !s.is_empty()) {
        return expand_tilde(path);
    }
    config_base_dir().join("herdr").join("herdr.sock")
}

fn config_base_dir() -> PathBuf {
    if let Ok(xdg) = std::env::var("XDG_CONFIG_HOME") {
        let trimmed = xdg.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed);
        }
    }
    if let Some(home) = std::env::var_os("HOME") {
        return PathBuf::from(home).join(".config");
    }
    PathBuf::from(".config")
}

fn expand_tilde(raw: &str) -> PathBuf {
    if raw == "~" {
        if let Some(home) = std::env::var_os("HOME") {
            return PathBuf::from(home);
        }
    } else if let Some(rest) = raw.strip_prefix("~/") {
        if let Some(home) = std::env::var_os("HOME") {
            return PathBuf::from(home).join(rest);
        }
    }
    PathBuf::from(raw)
}

#[derive(Debug, Serialize)]
pub(crate) struct RpcRequest<'a> {
    pub id: &'a str,
    pub method: &'a str,
    pub params: Value,
}

#[derive(Debug, Deserialize)]
pub(crate) struct RpcResponse {
    #[serde(default)]
    pub result: Option<Value>,
    #[serde(default)]
    pub error: Option<RpcErrorPayload>,
}

#[derive(Debug, Deserialize)]
pub(crate) struct RpcErrorPayload {
    pub code: String,
    pub message: String,
}

/// Live agent entry returned by Herdr's `agent.list`, `agent.get`,
/// `agent.start`, and `agent.prompt`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct AgentInfo {
    #[serde(default)]
    pub name: Option<String>,
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub agent_status: String,
    #[serde(default)]
    pub pane_id: String,
    #[serde(default)]
    pub tab_id: String,
    #[serde(default)]
    pub workspace_id: String,
    #[serde(default)]
    pub cwd: Option<String>,
    #[serde(default)]
    pub focused: bool,
    #[serde(default)]
    pub state_change_seq: u64,
}

/// Worktree metadata attached to a Herdr workspace (`WorkspaceWorktreeInfo`).
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct WorkspaceWorktreeInfo {
    #[serde(default)]
    pub repo_key: String,
    #[serde(default)]
    pub repo_name: String,
    #[serde(default)]
    pub repo_root: String,
    #[serde(default)]
    pub checkout_path: String,
    #[serde(default)]
    pub is_linked_worktree: bool,
}

/// Workspace entry returned by `workspace.list`, `workspace.get`, and
/// `workspace.create`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct WorkspaceInfo {
    #[serde(default)]
    pub workspace_id: String,
    #[serde(default)]
    pub label: String,
    #[serde(default)]
    pub focused: bool,
    #[serde(default)]
    pub pane_count: usize,
    #[serde(default)]
    pub tab_count: usize,
    #[serde(default)]
    pub active_tab_id: String,
    #[serde(default)]
    pub worktree: Option<WorkspaceWorktreeInfo>,
}

/// Tab entry returned by `workspace.create` and `tab.create`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct TabInfo {
    #[serde(default)]
    pub tab_id: String,
    #[serde(default)]
    pub workspace_id: String,
    #[serde(default)]
    pub label: String,
    #[serde(default)]
    pub focused: bool,
}

/// Pane entry returned by `pane.list`, `pane.get`, `workspace.create`, and `tab.create`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct PaneInfo {
    #[serde(default)]
    pub pane_id: String,
    #[serde(default)]
    pub workspace_id: String,
    #[serde(default)]
    pub tab_id: String,
    #[serde(default)]
    pub agent: Option<String>,
    #[serde(default)]
    pub agent_status: String,
    #[serde(default)]
    pub cwd: Option<String>,
    #[serde(default)]
    pub foreground_cwd: Option<String>,
    #[serde(default)]
    pub label: Option<String>,
    #[serde(default)]
    pub title: Option<String>,
    #[serde(default)]
    pub restore_error: Option<String>,
    #[serde(default)]
    pub focused: bool,
}

/// Foreground process entry returned inside `pane.process_info`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct PaneProcessEntry {
    #[serde(default)]
    pub pid: u32,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub cmdline: String,
    #[serde(default)]
    pub argv: Vec<String>,
    #[serde(default)]
    pub cwd: Option<String>,
}

/// Process summary returned by Herdr's `pane.process_info`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct PaneProcessInfo {
    #[serde(default)]
    pub pane_id: String,
    #[serde(default)]
    pub shell_pid: Option<u32>,
    #[serde(default)]
    pub foreground_process_group_id: Option<u32>,
    #[serde(default)]
    pub foreground_processes: Vec<PaneProcessEntry>,
    #[serde(default)]
    pub tty: Option<String>,
}

/// Worktree entry returned by `worktree.list`, `worktree.create`, and `worktree.open`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct WorktreeInfo {
    #[serde(default)]
    pub path: String,
    #[serde(default)]
    pub branch: Option<String>,
    #[serde(default)]
    pub is_linked_worktree: bool,
    #[serde(default)]
    pub is_prunable: bool,
    #[serde(default)]
    pub open_workspace_id: Option<String>,
}

/// Normalized workspace/tab/pane handle returned by workspace/worktree creation.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct OpenedWorkspace {
    pub workspace_id: String,
    pub tab_id: Option<String>,
    pub pane_id: String,
    pub path: Option<String>,
    pub already_open: bool,
}

/// Normalized tab/pane handle returned by `tab.create`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct OpenedTab {
    pub workspace_id: String,
    pub tab_id: String,
    pub pane_id: String,
}

/// Result returned by `agent.start`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct StartedAgent {
    pub agent: AgentInfo,
    #[serde(default)]
    pub argv: Vec<String>,
}

/// Active sidebar agent-view status returned by `agent.view.set` and `agent.view.clear`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct AgentViewStatus {
    #[serde(default)]
    pub active: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
}

/// Observed readiness state of a Herdr agent pane before prompt delivery.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum AgentReadiness {
    /// The agent was observed in Herdr and is interactive and ready for input.
    Ready,
    /// The agent is present or starting up, but is not yet ready for input.
    NotReady { reason: String },
    /// No agent matching the requested target was found yet.
    NotFound,
    /// The backend does not expose explicit readiness probing (e.g. legacy
    /// test stubs); callers proceed once `start_agent` succeeds.
    Unsupported,
}

/// Evaluates Herdr `agent.get` readiness fields into [`AgentReadiness`].
pub fn evaluate_agent_readiness(
    agent_status: &str,
    interactive_ready: Option<bool>,
    launch_pending: Option<bool>,
) -> AgentReadiness {
    if launch_pending == Some(true) {
        return AgentReadiness::NotReady {
            reason: "agent launch is still pending".to_string(),
        };
    }
    if interactive_ready == Some(false) {
        return AgentReadiness::NotReady {
            reason: "pane interactive_ready is false".to_string(),
        };
    }
    let status = agent_status.trim().to_ascii_lowercase();
    match status.as_str() {
        "blocked" => AgentReadiness::NotReady {
            reason: "agent status is blocked".to_string(),
        },
        "stopped" | "failed" | "exited" | "dead" => AgentReadiness::NotReady {
            reason: format!("agent status is {status}"),
        },
        "unknown" if interactive_ready != Some(true) => AgentReadiness::NotReady {
            reason: "agent status is unknown and interactive_ready is not true".to_string(),
        },
        _ => AgentReadiness::Ready,
    }
}
