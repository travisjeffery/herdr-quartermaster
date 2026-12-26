//! Coordinator runner backed by `pi --mode rpc`, with PID/start-time fencing,
//! native mid-turn steering, `get_state`, and `clear_queue`.

use std::collections::VecDeque;
use std::process::Stdio;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use qm_core::{RunnerKind, RunnerProcessFence};
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::{Child, ChildStdin, ChildStdout, Command};
use tokio::sync::{mpsc, Mutex};

use crate::runner::{
    read_proc_start_time_ticks, redact_secrets, AssistantRunner, RunnerError, RunnerEvent,
    RunnerSessionInfo, RunnerStateSnapshot, RunnerToolRecord, RunnerTurnOutcome, RunnerTurnRequest,
};

/// Supervisor-held secret env vars scrubbed from runner child processes so
/// model runners cannot directly read supervisor credentials.
const SCRUBBED_ENV_VARS: &[&str] = &[
    "MCP_MUX_TOKEN",
    "MCP_MUX_BEARER_TOKEN",
    "QM_SESSION_TOKEN",
    "VAPID_PRIVATE_KEY",
];

/// Default `--exclude-tools` denylist passed to `pi --mode rpc` so the
/// coordinator runner cannot directly invoke `admitter` or mutating external
/// MCP send tools (external writes must go through `quartermaster-draft`
/// proposals intercepted by the host policy gate).
pub const DEFAULT_PI_EXCLUDED_TOOLS: &[&str] = &[
    "mcp__admitter__*",
    "mcp__slack__conversations_add_message",
    "mcp__slack__reactions_*",
    "mcp__slack__conversations_join",
    "mcp__slack__conversations_leave",
    "mcp__slack__usergroups_*",
    "mcp__linear__Create*",
    "mcp__linear__Update*",
    "mcp__linear__Delete*",
    "mcp__linear__Post*",
    "mcp__linear__Merge*",
    "mcp__linear__Edit*",
    "mcp__linear__Submit*",
    "mcp__linear__Enable*",
    "mcp__linear__Retire*",
    "mcp__linear__Restore*",
    "mcp__notion__notion-create-*",
    "mcp__notion__notion-update-*",
    "mcp__notion__notion-delete-*",
    "mcp__notion__notion-move-*",
    "mcp__notion__notion-duplicate-*",
    "mcp__notion__notion-calendar-create-*",
    "mcp__notion__notion-calendar-update-*",
    "mcp__notion__notion-calendar-cancel-*",
    "mcp__deployer__applyProvision",
    "mcp__deployer__provision",
];

/// Configuration for [`PiRpcRunner`].
#[derive(Debug, Clone)]
pub struct PiRunnerConfig {
    pub binary: String,
    pub model: String,
    pub tools: Vec<String>,
    pub exclude_tools: Vec<String>,
    pub extra_args: Vec<String>,
    pub workdir: Option<String>,
}

impl Default for PiRunnerConfig {
    fn default() -> Self {
        Self {
            binary: "pi".to_string(),
            model: String::new(),
            tools: Vec::new(),
            exclude_tools: DEFAULT_PI_EXCLUDED_TOOLS
                .iter()
                .map(|s| (*s).to_string())
                .collect(),
            extra_args: Vec::new(),
            workdir: None,
        }
    }
}

struct PiChildHandle {
    child: Child,
    stdin: ChildStdin,
    stdout: BufReader<ChildStdout>,
    fence: Option<RunnerProcessFence>,
    session_id: Option<String>,
}

/// [`AssistantRunner`] driving `pi --mode rpc` with persistent stdio JSON-RPC,
/// PID/start-time fencing, steering, `get_state`, and `clear_queue`.
pub struct PiRpcRunner {
    config: PiRunnerConfig,
    rpc_seq: AtomicU64,
    proc: Mutex<Option<PiChildHandle>>,
    steered_queue: Mutex<VecDeque<String>>,
    busy: Mutex<bool>,
}

impl PiRpcRunner {
    pub fn new(config: PiRunnerConfig) -> Self {
        Self {
            config,
            rpc_seq: AtomicU64::new(1),
            proc: Mutex::new(None),
            steered_queue: Mutex::new(VecDeque::new()),
            busy: Mutex::new(false),
        }
    }

    fn next_rpc_id(&self) -> String {
        let n = self.rpc_seq.fetch_add(1, Ordering::Relaxed);
        format!("rpc-{n}")
    }

    fn build_command(&self, model: &str) -> Command {
        let mut cmd = Command::new(&self.config.binary);
        cmd.args(["--mode", "rpc", "--no-session"]);
        let effective_model = if !model.trim().is_empty() {
            model.trim()
        } else {
            self.config.model.trim()
        };
        if !effective_model.is_empty() {
            cmd.args(["--model", effective_model]);
        }
        if !self.config.tools.is_empty() {
            cmd.args(["--tools", &self.config.tools.join(",")]);
        }
        if !self.config.exclude_tools.is_empty() {
            cmd.args(["--exclude-tools", &self.config.exclude_tools.join(",")]);
        }
        for arg in &self.config.extra_args {
            cmd.arg(arg);
        }
        if let Some(dir) = &self.config.workdir {
            cmd.current_dir(dir);
        }
        for var in SCRUBBED_ENV_VARS {
            cmd.env_remove(var);
        }
        cmd.stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .kill_on_drop(true);
        cmd
    }

    fn spawn_child(&self, model: &str) -> Result<PiChildHandle, RunnerError> {
        let mut cmd = self.build_command(model);

        let mut child = cmd
            .spawn()
            .map_err(|e| RunnerError::Spawn(format!("{}: {e}", self.config.binary)))?;
        let fence = child.id().map(|pid| RunnerProcessFence {
            pid,
            start_time_ticks: read_proc_start_time_ticks(pid).unwrap_or(0),
        });
        let stdin = child
            .stdin
            .take()
            .ok_or_else(|| RunnerError::Io("missing pi stdin".to_string()))?;
        let stdout = child
            .stdout
            .take()
            .ok_or_else(|| RunnerError::Io("missing pi stdout".to_string()))?;

        Ok(PiChildHandle {
            child,
            stdin,
            stdout: BufReader::new(stdout),
            fence,
            session_id: None,
        })
    }

    /// Parses one JSON-RPC / event line emitted by `pi --mode rpc`.
    pub fn parse_rpc_line(line: &str) -> Option<ParsedPiLine> {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            return None;
        }
        let val: Value = serde_json::from_str(trimmed).ok()?;
        let kind = val.get("type").and_then(Value::as_str).unwrap_or("");
        match kind {
            "response" => {
                let id = val
                    .get("id")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                let command = val
                    .get("command")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                let success = val.get("success").and_then(Value::as_bool).unwrap_or(true);
                let data = val.get("data").cloned().unwrap_or(Value::Null);
                let error = val
                    .get("error")
                    .and_then(Value::as_str)
                    .map(ToString::to_string);
                Some(ParsedPiLine::Response {
                    id,
                    command,
                    success,
                    data,
                    error,
                })
            }
            "message_update" => {
                let sub = val.get("assistantMessageEvent")?;
                let sub_type = sub.get("type").and_then(Value::as_str).unwrap_or("");
                match sub_type {
                    "text_delta" => sub
                        .get("delta")
                        .and_then(Value::as_str)
                        .map(|s| ParsedPiLine::TextDelta(s.to_string())),
                    "thinking_delta" => sub
                        .get("delta")
                        .and_then(Value::as_str)
                        .map(|s| ParsedPiLine::ThinkingDelta(s.to_string())),
                    _ => None,
                }
            }
            "tool_execution_start" => {
                let name = val
                    .get("toolName")
                    .or_else(|| val.get("tool_name"))
                    .and_then(Value::as_str)
                    .unwrap_or("tool")
                    .to_string();
                let summary = val.get("args").map(|v| v.to_string()).unwrap_or_default();
                Some(ParsedPiLine::ToolStart {
                    tool_name: name,
                    summary,
                })
            }
            "tool_execution_end" => {
                let name = val
                    .get("toolName")
                    .or_else(|| val.get("tool_name"))
                    .and_then(Value::as_str)
                    .unwrap_or("tool")
                    .to_string();
                let is_error = val
                    .get("isError")
                    .or_else(|| val.get("is_error"))
                    .and_then(Value::as_bool)
                    .unwrap_or(false);
                Some(ParsedPiLine::ToolEnd {
                    tool_name: name,
                    ok: !is_error,
                    summary: String::new(),
                })
            }
            "queue_update" => {
                let queued: Vec<String> = val
                    .get("steering")
                    .or_else(|| val.get("queued"))
                    .and_then(Value::as_array)
                    .map(|arr| {
                        arr.iter()
                            .filter_map(|v| v.as_str().map(ToString::to_string))
                            .collect()
                    })
                    .unwrap_or_default();
                Some(ParsedPiLine::QueueUpdate { queued })
            }
            "agent_end" | "turn_end" => {
                let usage = val.get("usage");
                let input_tokens = usage
                    .and_then(|u| u.get("input"))
                    .or_else(|| usage.and_then(|u| u.get("input_tokens")))
                    .and_then(Value::as_i64)
                    .unwrap_or(0);
                let output_tokens = usage
                    .and_then(|u| u.get("output"))
                    .or_else(|| usage.and_then(|u| u.get("output_tokens")))
                    .and_then(Value::as_i64)
                    .unwrap_or(0);
                Some(ParsedPiLine::TurnEnd {
                    input_tokens,
                    output_tokens,
                })
            }
            _ => None,
        }
    }

    async fn send_rpc_frame(
        handle: &mut PiChildHandle,
        payload: &Value,
    ) -> Result<(), RunnerError> {
        let mut line =
            serde_json::to_string(payload).map_err(|e| RunnerError::Protocol(e.to_string()))?;
        line.push('\n');
        handle
            .stdin
            .write_all(line.as_bytes())
            .await
            .map_err(|e| RunnerError::Io(e.to_string()))?;
        handle
            .stdin
            .flush()
            .await
            .map_err(|e| RunnerError::Io(e.to_string()))
    }
}

/// Parsed NDJSON frame from `pi --mode rpc`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ParsedPiLine {
    Response {
        id: String,
        command: String,
        success: bool,
        data: Value,
        error: Option<String>,
    },
    ThinkingDelta(String),
    TextDelta(String),
    ToolStart {
        tool_name: String,
        summary: String,
    },
    ToolEnd {
        tool_name: String,
        ok: bool,
        summary: String,
    },
    QueueUpdate {
        queued: Vec<String>,
    },
    TurnEnd {
        input_tokens: i64,
        output_tokens: i64,
    },
}

#[async_trait]
impl AssistantRunner for PiRpcRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Pi
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        let guard = self.proc.lock().await;
        match guard.as_ref() {
            Some(h) => RunnerSessionInfo {
                runner_kind: RunnerKind::Pi,
                model: self.config.model.clone(),
                session_id: h.session_id.clone(),
                fence: h.fence,
                supports_steering: true,
                alive: true,
            },
            None => RunnerSessionInfo {
                runner_kind: RunnerKind::Pi,
                model: self.config.model.clone(),
                session_id: None,
                fence: None,
                supports_steering: true,
                alive: false,
            },
        }
    }

    async fn run_turn(
        &self,
        req: RunnerTurnRequest,
        event_tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        {
            let mut b = self.busy.lock().await;
            *b = true;
        }
        let mut guard = self.proc.lock().await;
        if guard.is_none() {
            *guard = Some(self.spawn_child(&req.model)?);
        }
        let handle = guard.as_mut().unwrap();
        let fence = handle.fence;
        let _ = event_tx.send(RunnerEvent::SessionStarted {
            session_id: handle.session_id.clone().unwrap_or_default(),
            model: if req.model.is_empty() {
                self.config.model.clone()
            } else {
                req.model.clone()
            },
            fence,
        });

        let message = if req.system_prompt.trim().is_empty() {
            req.user_prompt.clone()
        } else {
            format!("{}\n\n{}", req.system_prompt, req.user_prompt)
        };
        let rpc_id = self.next_rpc_id();
        let prompt_frame = json!({
            "id": rpc_id,
            "type": "prompt",
            "message": message,
        });
        if let Err(err) = Self::send_rpc_frame(handle, &prompt_frame).await {
            let mut dropped = guard.take().unwrap();
            let _ = dropped.child.kill().await;
            let _ = dropped.child.wait().await;
            *self.busy.lock().await = false;
            return Err(RunnerError::Crashed {
                reason: err.to_string(),
                exited_fence: fence,
            });
        }

        let mut accumulated = String::new();
        let mut tools = Vec::new();
        let input_tokens: i64;
        let output_tokens: i64;
        let mut line_buf = String::new();

        loop {
            line_buf.clear();
            match handle.stdout.read_line(&mut line_buf).await {
                Ok(0) => {
                    // EOF mid-turn -> runner crashed! Confirm child exit and return fence.
                    let mut dropped = guard.take().unwrap();
                    let _ = dropped.child.kill().await;
                    let _ = dropped.child.wait().await;
                    *self.busy.lock().await = false;
                    return Err(RunnerError::Crashed {
                        reason: "pi rpc process exited unexpectedly mid-turn".to_string(),
                        exited_fence: fence,
                    });
                }
                Ok(_) => {
                    if let Some(parsed) = Self::parse_rpc_line(&line_buf) {
                        match parsed {
                            ParsedPiLine::ThinkingDelta(t) => {
                                let _ =
                                    event_tx.send(RunnerEvent::ThinkingDelta(redact_secrets(&t)));
                            }
                            ParsedPiLine::TextDelta(t) => {
                                let safe = redact_secrets(&t);
                                accumulated.push_str(&safe);
                                let _ = event_tx.send(RunnerEvent::TextDelta(safe));
                            }
                            ParsedPiLine::ToolStart { tool_name, summary } => {
                                let _ = event_tx.send(RunnerEvent::ToolStart {
                                    tool_name,
                                    summary: redact_secrets(&summary),
                                });
                            }
                            ParsedPiLine::ToolEnd {
                                tool_name,
                                ok,
                                summary,
                            } => {
                                let safe = redact_secrets(&summary);
                                tools.push(RunnerToolRecord {
                                    tool_name: tool_name.clone(),
                                    ok,
                                    summary: safe.clone(),
                                });
                                let _ = event_tx.send(RunnerEvent::ToolEnd {
                                    tool_name,
                                    ok,
                                    summary: safe,
                                });
                            }
                            ParsedPiLine::QueueUpdate { queued } => {
                                let mut sq = self.steered_queue.lock().await;
                                *sq = queued.into_iter().collect();
                            }
                            ParsedPiLine::Response {
                                success: false,
                                error,
                                ..
                            } => {
                                *self.busy.lock().await = false;
                                return Err(RunnerError::Protocol(
                                    error.unwrap_or_else(|| "pi rpc error".to_string()),
                                ));
                            }
                            ParsedPiLine::TurnEnd {
                                input_tokens: it,
                                output_tokens: ot,
                            } => {
                                input_tokens = it;
                                output_tokens = ot;
                                break;
                            }
                            ParsedPiLine::Response { .. } => {}
                        }
                    }
                }
                Err(e) => {
                    let mut dropped = guard.take().unwrap();
                    let _ = dropped.child.kill().await;
                    let _ = dropped.child.wait().await;
                    *self.busy.lock().await = false;
                    return Err(RunnerError::Crashed {
                        reason: format!("pi rpc read failed: {e}"),
                        exited_fence: fence,
                    });
                }
            }
        }

        let session_id = handle.session_id.clone();
        *self.busy.lock().await = false;
        let _ = event_tx.send(RunnerEvent::TurnFinished {
            assistant_text: accumulated.clone(),
            input_tokens,
            output_tokens,
            session_id: session_id.clone(),
        });

        Ok(RunnerTurnOutcome {
            assistant_text: accumulated,
            tools,
            input_tokens,
            output_tokens,
            session_id,
        })
    }

    async fn steer(&self, text: &str) -> Result<bool, RunnerError> {
        let mut sq = self.steered_queue.lock().await;
        sq.push_back(text.to_string());
        if let Ok(mut guard) = self.proc.try_lock() {
            if let Some(handle) = guard.as_mut() {
                let frame = json!({
                    "id": self.next_rpc_id(),
                    "type": "steer",
                    "message": text,
                });
                Self::send_rpc_frame(handle, &frame).await?;
                return Ok(true);
            }
        }
        Ok(true)
    }

    async fn get_state(&self) -> Result<RunnerStateSnapshot, RunnerError> {
        let busy = *self.busy.lock().await;
        let queued_count = self.steered_queue.lock().await.len();
        let session_id = self
            .proc
            .try_lock()
            .ok()
            .and_then(|g| g.as_ref().and_then(|h| h.session_id.clone()));
        Ok(RunnerStateSnapshot {
            busy,
            queued_count,
            session_id,
        })
    }

    async fn clear_queue(&self) -> Result<Vec<String>, RunnerError> {
        if let Ok(mut guard) = self.proc.try_lock() {
            if let Some(handle) = guard.as_mut() {
                let frame = json!({
                    "id": self.next_rpc_id(),
                    "type": "clear_queue",
                });
                let _ = Self::send_rpc_frame(handle, &frame).await;
            }
        }
        let mut sq = self.steered_queue.lock().await;
        Ok(sq.drain(..).collect())
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        if let Ok(mut guard) = self.proc.try_lock() {
            if let Some(handle) = guard.as_mut() {
                let frame = json!({
                    "id": self.next_rpc_id(),
                    "type": "abort",
                });
                let _ = Self::send_rpc_frame(handle, &frame).await;
            }
        }
        Ok(())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        let mut guard = self.proc.lock().await;
        let prev = if let Some(mut handle) = guard.take() {
            let fence = handle.fence;
            let _ = handle.child.kill().await;
            let _ = handle.child.wait().await;
            fence
        } else {
            None
        };
        self.steered_queue.lock().await.clear();
        *self.busy.lock().await = false;
        Ok(prev)
    }

    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError> {
        Ok(Arc::new(Self::new(self.config.clone())))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_pi_rpc_events_and_queue_updates() {
        assert_eq!(
            PiRpcRunner::parse_rpc_line(
                r#"{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello"}}"#
            ),
            Some(ParsedPiLine::TextDelta("hello".to_string()))
        );
        assert_eq!(
            PiRpcRunner::parse_rpc_line(
                r#"{"type":"tool_execution_start","toolName":"read","args":{"path":"a.rs"}}"#
            ),
            Some(ParsedPiLine::ToolStart {
                tool_name: "read".to_string(),
                summary: r#"{"path":"a.rs"}"#.to_string(),
            })
        );
        assert_eq!(
            PiRpcRunner::parse_rpc_line(r#"{"type":"queue_update","steering":["follow up"]}"#),
            Some(ParsedPiLine::QueueUpdate {
                queued: vec!["follow up".to_string()]
            })
        );
        assert_eq!(
            PiRpcRunner::parse_rpc_line(
                r#"{"type":"turn_end","usage":{"input_tokens":100,"output_tokens":42}}"#
            ),
            Some(ParsedPiLine::TurnEnd {
                input_tokens: 100,
                output_tokens: 42
            })
        );
    }

    #[test]
    fn pi_runner_default_command_excludes_admitter_and_direct_external_writes() {
        let runner = PiRpcRunner::new(PiRunnerConfig::default());
        let cmd = runner.build_command("test-model");
        let args: Vec<String> = cmd
            .as_std()
            .get_args()
            .map(|a| a.to_string_lossy().into_owned())
            .collect();
        let idx = args
            .iter()
            .position(|a| a == "--exclude-tools")
            .expect("must pass --exclude-tools");
        let excluded = &args[idx + 1];
        assert!(excluded.contains("mcp__admitter__*"));
        assert!(excluded.contains("mcp__slack__conversations_add_message"));
        assert!(excluded.contains("mcp__linear__Create*"));
        assert!(excluded.contains("mcp__notion__notion-create-*"));
    }
}
