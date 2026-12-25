//! Deterministic fault-injecting [`qm_herdr::HerdrBackend`] fake consolidating
//! workspace, tab, pane, agent, prompt, metadata, and fault simulation for DST
//! and unit/integration tests.

use std::collections::{BTreeMap, VecDeque};
use std::sync::Mutex;

use qm_core::PaneMetadata;
use qm_herdr::{
    AgentInfo, AgentReadiness, BoxFuture, HerdrBackend, HerdrError, InspectedPane, OpenPaneRequest,
    OpenedPane, PaneFenceProbe, PaneInfo, RunningAgent, StartAgentRequest, StartedAgent,
    WorkspaceInfo, TRANSIENT_RPC_CODE_AGENT_NOT_READY, TRANSIENT_RPC_CODE_AGENT_PANE_BUSY,
};

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InjectedHerdrFault {
    AgentNotReady,
    AgentPaneBusy,
    ReadinessNotReady(String),
    PromptNotReady,
    SocketError(String),
}

#[derive(Debug, Clone)]
pub struct SimPane {
    pub workspace_id: String,
    pub tab_id: String,
    pub pane_id: String,
    pub worktree_path: String,
    pub env: BTreeMap<String, String>,
    pub agent_name: Option<String>,
    pub agent_kind: Option<String>,
    pub agent_status: Option<String>,
    pub interactive_ready: bool,
    pub prompts: Vec<String>,
    pub metadata: Option<PaneMetadata>,
    pub scrolled: bool,
    pub closed: bool,
}

#[derive(Debug)]
struct HerdrInner {
    next_ws: u32,
    next_pane: u32,
    panes: BTreeMap<String, SimPane>,
    start_faults: VecDeque<InjectedHerdrFault>,
    readiness_faults: VecDeque<InjectedHerdrFault>,
    prompt_faults: VecDeque<InjectedHerdrFault>,
    start_calls: u32,
    prompt_calls: u32,
    readiness_calls: u32,
}

#[derive(Debug)]
pub struct FaultInjectingHerdr {
    inner: Mutex<HerdrInner>,
}

impl Default for FaultInjectingHerdr {
    fn default() -> Self {
        Self::new()
    }
}

impl FaultInjectingHerdr {
    pub fn new() -> Self {
        Self {
            inner: Mutex::new(HerdrInner {
                next_ws: 1,
                next_pane: 1,
                panes: BTreeMap::new(),
                start_faults: VecDeque::new(),
                readiness_faults: VecDeque::new(),
                prompt_faults: VecDeque::new(),
                start_calls: 0,
                prompt_calls: 0,
                readiness_calls: 0,
            }),
        }
    }

    pub fn inject_start_fault(&self, fault: InjectedHerdrFault) {
        self.inner.lock().unwrap().start_faults.push_back(fault);
    }

    pub fn inject_readiness_fault(&self, fault: InjectedHerdrFault) {
        self.inner.lock().unwrap().readiness_faults.push_back(fault);
    }

    pub fn inject_prompt_fault(&self, fault: InjectedHerdrFault) {
        self.inner.lock().unwrap().prompt_faults.push_back(fault);
    }

    pub fn set_pane_status(&self, pane_id: &str, status: &str) {
        let mut g = self.inner.lock().unwrap();
        if let Some(p) = g.panes.get_mut(pane_id) {
            p.agent_status = Some(status.to_string());
            p.interactive_ready = matches!(status, "idle" | "done" | "working");
        }
    }

    pub fn crash_pane(&self, pane_id: &str) {
        self.set_pane_status(pane_id, "exited");
    }

    pub fn pane(&self, pane_id: &str) -> Option<SimPane> {
        self.inner.lock().unwrap().panes.get(pane_id).cloned()
    }

    pub fn live_panes(&self) -> Vec<SimPane> {
        self.inner
            .lock()
            .unwrap()
            .panes
            .values()
            .filter(|p| !p.closed)
            .cloned()
            .collect()
    }

    pub fn start_calls(&self) -> u32 {
        self.inner.lock().unwrap().start_calls
    }

    pub fn prompt_calls(&self) -> u32 {
        self.inner.lock().unwrap().prompt_calls
    }

    pub fn readiness_calls(&self) -> u32 {
        self.inner.lock().unwrap().readiness_calls
    }
}

impl HerdrBackend for FaultInjectingHerdr {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            let found = g.panes.values().find(|p| {
                !p.closed
                    && (p.agent_name.as_deref() == Some(agent_name)
                        || recorded_pane_id.is_some_and(|pid| pid == p.pane_id))
            });
            Ok(found.map(|p| RunningAgent {
                name: p.agent_name.clone().unwrap_or_default(),
                agent_kind: p.agent_kind.clone().unwrap_or_default(),
                status: p
                    .agent_status
                    .clone()
                    .unwrap_or_else(|| "exited".to_string()),
                workspace_id: p.workspace_id.clone(),
                tab_id: p.tab_id.clone(),
                pane_id: p.pane_id.clone(),
                cwd: Some(p.worktree_path.clone()),
            }))
        })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            let ws_id = format!("ws{}", g.next_ws);
            g.next_ws += 1;
            let tab_id = format!("{ws_id}:t1");
            let pane_id = format!("{ws_id}:p{}", g.next_pane);
            g.next_pane += 1;
            g.panes.insert(
                pane_id.clone(),
                SimPane {
                    workspace_id: ws_id.clone(),
                    tab_id: tab_id.clone(),
                    pane_id: pane_id.clone(),
                    worktree_path: req.worktree_path.clone(),
                    env: req.env.clone(),
                    agent_name: None,
                    agent_kind: None,
                    agent_status: None,
                    interactive_ready: false,
                    prompts: Vec::new(),
                    metadata: None,
                    scrolled: false,
                    closed: false,
                },
            );
            Ok(OpenedPane {
                workspace_id: ws_id,
                tab_id: Some(tab_id),
                pane_id,
                reused_workspace: false,
            })
        })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            g.start_calls += 1;
            if let Some(fault) = g.start_faults.pop_front() {
                match fault {
                    InjectedHerdrFault::AgentNotReady => {
                        if let Some(p) = g.panes.get_mut(&req.pane_id) {
                            p.agent_name = Some(req.agent_name.clone());
                            p.agent_kind = Some(req.kind.clone());
                            p.agent_status = Some("starting".to_string());
                            p.interactive_ready = false;
                        }
                        return Err(HerdrError::Rpc {
                            method: "agent.start".to_string(),
                            code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                            message: "simulated agent_not_ready".to_string(),
                        });
                    }
                    InjectedHerdrFault::AgentPaneBusy => {
                        return Err(HerdrError::Rpc {
                            method: "agent.start".to_string(),
                            code: TRANSIENT_RPC_CODE_AGENT_PANE_BUSY.to_string(),
                            message: "simulated agent_pane_busy".to_string(),
                        });
                    }
                    InjectedHerdrFault::SocketError(msg) => {
                        return Err(HerdrError::Protocol(msg));
                    }
                    InjectedHerdrFault::ReadinessNotReady(_)
                    | InjectedHerdrFault::PromptNotReady => {}
                }
            }

            let pane = g
                .panes
                .get_mut(&req.pane_id)
                .ok_or_else(|| HerdrError::Rpc {
                    method: "agent.start".to_string(),
                    code: "pane_not_found".to_string(),
                    message: format!("pane {} not found", req.pane_id),
                })?;
            pane.agent_name = Some(req.agent_name.clone());
            pane.agent_kind = Some(req.kind.clone());
            pane.agent_status = Some("working".to_string());
            pane.interactive_ready = true;
            Ok(StartedAgent {
                agent: AgentInfo {
                    name: Some(req.agent_name.clone()),
                    agent: Some(req.kind.clone()),
                    agent_status: "working".to_string(),
                    pane_id: req.pane_id.clone(),
                    tab_id: pane.tab_id.clone(),
                    workspace_id: pane.workspace_id.clone(),
                    cwd: Some(pane.worktree_path.clone()),
                    ..Default::default()
                },
                argv: req.args.clone(),
            })
        })
    }

    fn check_agent_readiness<'a>(
        &'a self,
        _agent_name: &'a str,
        pane_id: &'a str,
    ) -> BoxFuture<'a, Result<AgentReadiness, HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            g.readiness_calls += 1;
            if let Some(fault) = g.readiness_faults.pop_front() {
                return match fault {
                    InjectedHerdrFault::ReadinessNotReady(reason) => {
                        Ok(AgentReadiness::NotReady { reason })
                    }
                    InjectedHerdrFault::AgentNotReady => Ok(AgentReadiness::NotReady {
                        reason: "simulated startup dialog".to_string(),
                    }),
                    InjectedHerdrFault::SocketError(msg) => Err(HerdrError::Protocol(msg)),
                    _ => Ok(AgentReadiness::Ready),
                };
            }
            let Some(p) = g.panes.get_mut(pane_id) else {
                return Ok(AgentReadiness::NotFound);
            };
            if p.closed || p.agent_name.is_none() {
                return Ok(AgentReadiness::NotFound);
            }
            p.interactive_ready = true;
            if p.agent_status.as_deref() == Some("starting") {
                p.agent_status = Some("working".to_string());
            }
            Ok(AgentReadiness::Ready)
        })
    }

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            g.prompt_calls += 1;
            if let Some(fault) = g.prompt_faults.pop_front() {
                return match fault {
                    InjectedHerdrFault::PromptNotReady | InjectedHerdrFault::AgentNotReady => {
                        Err(HerdrError::Rpc {
                            method: "agent.prompt".to_string(),
                            code: TRANSIENT_RPC_CODE_AGENT_NOT_READY.to_string(),
                            message: "simulated prompt not ready".to_string(),
                        })
                    }
                    InjectedHerdrFault::AgentPaneBusy => Err(HerdrError::Rpc {
                        method: "agent.prompt".to_string(),
                        code: TRANSIENT_RPC_CODE_AGENT_PANE_BUSY.to_string(),
                        message: "simulated prompt busy".to_string(),
                    }),
                    InjectedHerdrFault::SocketError(msg) => Err(HerdrError::Protocol(msg)),
                    InjectedHerdrFault::ReadinessNotReady(_) => Ok(()),
                };
            }
            let pane = g
                .panes
                .values_mut()
                .find(|p| {
                    !p.closed && (p.agent_name.as_deref() == Some(target) || p.pane_id == target)
                })
                .ok_or_else(|| HerdrError::Rpc {
                    method: "agent.prompt".to_string(),
                    code: "agent_not_found".to_string(),
                    message: format!("agent {target} not found"),
                })?;
            pane.prompts.push(text.to_string());
            Ok(())
        })
    }

    fn focus_dispatch<'a>(
        &'a self,
        _workspace_id: &'a str,
        pane_id: &'a str,
        _agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        let pid = pane_id.to_string();
        Box::pin(async move { Ok(pid) })
    }

    fn inspect_pane<'a>(
        &'a self,
        pane_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<InspectedPane>, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            Ok(g.panes.get(pane_id).filter(|p| !p.closed).map(|p| {
                let qm_task = p.env.get("QUARTERMASTER_TASK").cloned();
                InspectedPane {
                    pane_id: p.pane_id.clone(),
                    workspace_id: p.workspace_id.clone(),
                    tab_id: Some(p.tab_id.clone()),
                    workspace_label: None,
                    workspace_worktree_path: Some(p.worktree_path.clone()),
                    workspace_repo_root: None,
                    cwd: Some(p.worktree_path.clone()),
                    foreground_cwd: Some(p.worktree_path.clone()),
                    agent_name: p.agent_name.clone(),
                    agent_kind: p.agent_kind.clone(),
                    agent_status: p.agent_status.clone(),
                    foreground_argv: Vec::new(),
                    shell_pid: Some(1000),
                    foreground_pid: Some(1001),
                    env_probe: PaneFenceProbe::Observed {
                        value: qm_task,
                        pid: Some(1001),
                        process: p.agent_kind.clone().unwrap_or_else(|| "sim".to_string()),
                    },
                    restore_error: None,
                }
            }))
        })
    }

    fn list_agents<'a>(&'a self) -> BoxFuture<'a, Result<Vec<AgentInfo>, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            Ok(g.panes
                .values()
                .filter(|p| !p.closed && p.agent_name.is_some())
                .map(|p| AgentInfo {
                    name: p.agent_name.clone(),
                    agent: p.agent_kind.clone(),
                    agent_status: p.agent_status.clone().unwrap_or_default(),
                    workspace_id: p.workspace_id.clone(),
                    tab_id: p.tab_id.clone(),
                    pane_id: p.pane_id.clone(),
                    cwd: Some(p.worktree_path.clone()),
                    ..Default::default()
                })
                .collect())
        })
    }

    fn get_workspace<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<WorkspaceInfo>, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            let exists = g
                .panes
                .values()
                .any(|p| !p.closed && p.workspace_id == workspace_id);
            Ok(exists.then(|| WorkspaceInfo {
                workspace_id: workspace_id.to_string(),
                label: workspace_id.to_string(),
                ..Default::default()
            }))
        })
    }

    fn list_workspace_panes<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<Vec<PaneInfo>>, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            let panes: Vec<PaneInfo> = g
                .panes
                .values()
                .filter(|p| !p.closed && p.workspace_id == workspace_id)
                .map(|p| PaneInfo {
                    pane_id: p.pane_id.clone(),
                    workspace_id: p.workspace_id.clone(),
                    tab_id: p.tab_id.clone(),
                    cwd: Some(p.worktree_path.clone()),
                    foreground_cwd: Some(p.worktree_path.clone()),
                    agent: p.agent_kind.clone(),
                    agent_status: p.agent_status.clone().unwrap_or_default(),
                    ..Default::default()
                })
                .collect();
            if panes.is_empty() {
                Ok(None)
            } else {
                Ok(Some(panes))
            }
        })
    }

    fn close_workspace<'a>(
        &'a self,
        workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            let mut closed_any = false;
            for p in g.panes.values_mut() {
                if !p.closed && p.workspace_id == workspace_id {
                    p.closed = true;
                    p.agent_status = Some("stopped".to_string());
                    closed_any = true;
                }
            }
            Ok(closed_any)
        })
    }

    fn close_pane<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            if let Some(p) = g.panes.get_mut(pane_id) {
                if !p.closed {
                    p.closed = true;
                    p.agent_status = Some("stopped".to_string());
                    return Ok(true);
                }
            }
            Ok(false)
        })
    }

    fn report_pane_metadata<'a>(
        &'a self,
        pane_id: &'a str,
        metadata: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move {
            let mut g = self.inner.lock().unwrap();
            if let Some(p) = g.panes.get_mut(pane_id) {
                p.metadata = Some(metadata.clone());
            }
            Ok(())
        })
    }

    fn is_pane_scrolled<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move {
            let g = self.inner.lock().unwrap();
            Ok(g.panes.get(pane_id).is_some_and(|p| p.scrolled))
        })
    }
}
