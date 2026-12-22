use std::collections::BTreeMap;
use std::future::Future;
use std::pin::Pin;

use qm_core::clean_posix_path;

use crate::client::{HerdrSocketClient, DEFAULT_AGENT_START_TIMEOUT_MS};
use crate::error::HerdrError;
use crate::protocol::StartedAgent;

pub type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

/// Summary of an already-running worker agent observed in Herdr.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunningAgent {
    pub name: String,
    pub agent_kind: String,
    pub status: String,
    pub workspace_id: String,
    pub tab_id: String,
    pub pane_id: String,
    pub cwd: Option<String>,
}

/// Request to open or reuse a Herdr workspace + pane for a task worktree.
#[derive(Debug, Clone)]
pub struct OpenPaneRequest {
    pub worktree_path: String,
    pub agent_name: String,
    pub tab_label: String,
    pub env: BTreeMap<String, String>,
    pub focus: bool,
}

/// Opened (or reused) Herdr workspace + pane ready for `agent.start`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OpenedPane {
    pub workspace_id: String,
    pub tab_id: Option<String>,
    pub pane_id: String,
    pub reused_workspace: bool,
}

/// Request to launch an interactive agent inside an open Herdr pane.
#[derive(Debug, Clone)]
pub struct StartAgentRequest {
    pub agent_name: String,
    pub kind: String,
    pub pane_id: String,
    pub args: Vec<String>,
    pub timeout_ms: u64,
}

/// Thin async integration seam between dispatch/focus orchestration and Herdr,
/// so dispatch and focus logic can be tested cleanly without a live Herdr server.
pub trait HerdrBackend: Send + Sync {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>>;

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>>;

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>>;

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>>;

    fn focus_dispatch<'a>(
        &'a self,
        workspace_id: &'a str,
        pane_id: &'a str,
        agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>>;
}

/// Production [`HerdrBackend`] talking directly over Herdr's Unix socket.
#[derive(Debug, Clone)]
pub struct SocketHerdrBackend {
    client: HerdrSocketClient,
}

impl SocketHerdrBackend {
    pub fn new(client: HerdrSocketClient) -> Self {
        Self { client }
    }

    pub fn from_env(config_override: Option<&str>) -> Self {
        Self::new(HerdrSocketClient::from_env(config_override))
    }

    pub fn client(&self) -> &HerdrSocketClient {
        &self.client
    }
}

impl HerdrBackend for SocketHerdrBackend {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        Box::pin(async move {
            let agents = self.client.agent_list().await?;
            let found = agents.into_iter().find(|a| {
                a.name.as_deref() == Some(agent_name)
                    || recorded_pane_id
                        .filter(|p| !p.is_empty())
                        .is_some_and(|p| a.pane_id == p && a.agent.is_some())
            });
            Ok(found.map(|a| RunningAgent {
                name: a.name.unwrap_or_else(|| agent_name.to_string()),
                agent_kind: a.agent.unwrap_or_default(),
                status: a.agent_status,
                workspace_id: a.workspace_id,
                tab_id: a.tab_id,
                pane_id: a.pane_id,
                cwd: a.cwd,
            }))
        })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        Box::pin(async move {
            let want_path = clean_posix_path(&req.worktree_path);
            let workspaces = self.client.workspace_list().await?;
            let existing_ws = workspaces.into_iter().find(|ws| {
                ws.label == req.agent_name
                    || ws
                        .worktree
                        .as_ref()
                        .is_some_and(|wt| clean_posix_path(&wt.checkout_path) == want_path)
            });

            if let Some(ws) = existing_ws {
                // Creating a fresh tab inside the existing workspace passes `env`
                // (including QUARTERMASTER_TASK) directly to the spawned PTY
                // regardless of the user's interactive shell.
                let opened = self
                    .client
                    .tab_create(
                        &ws.workspace_id,
                        &req.worktree_path,
                        &req.tab_label,
                        &req.env,
                        req.focus,
                    )
                    .await?;
                return Ok(OpenedPane {
                    workspace_id: opened.workspace_id,
                    tab_id: Some(opened.tab_id),
                    pane_id: opened.pane_id,
                    reused_workspace: true,
                });
            }

            let opened = self
                .client
                .workspace_create(&req.worktree_path, &req.agent_name, &req.env, req.focus)
                .await?;
            if let Some(ref tab_id) = opened.tab_id {
                if !req.tab_label.trim().is_empty() {
                    let _ = self.client.tab_rename(tab_id, &req.tab_label).await;
                }
            }
            Ok(OpenedPane {
                workspace_id: opened.workspace_id,
                tab_id: opened.tab_id,
                pane_id: opened.pane_id,
                reused_workspace: false,
            })
        })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        Box::pin(async move {
            let timeout_ms = if req.timeout_ms == 0 {
                DEFAULT_AGENT_START_TIMEOUT_MS
            } else {
                req.timeout_ms
            };
            self.client
                .agent_start(
                    &req.agent_name,
                    &req.kind,
                    &req.pane_id,
                    &req.args,
                    timeout_ms,
                )
                .await
        })
    }

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let _ = self.client.agent_prompt(target, text).await?;
            Ok(())
        })
    }

    fn focus_dispatch<'a>(
        &'a self,
        workspace_id: &'a str,
        pane_id: &'a str,
        agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        Box::pin(async move {
            self.client
                .focus_dispatch(workspace_id, pane_id, agent_name)
                .await
        })
    }
}
