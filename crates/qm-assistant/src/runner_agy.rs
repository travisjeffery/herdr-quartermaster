//! Default coordinator runner backed by `agy --print --input-format stream-json --output-format stream-json`.

use std::process::Stdio;
use std::sync::Arc;

use async_trait::async_trait;
use qm_core::{RunnerKind, RunnerProcessFence, DEFAULT_ASSISTANT_MODEL};
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::{Child, Command};
use tokio::sync::{mpsc, Mutex};

use crate::runner::{
    read_proc_start_time_ticks, redact_secrets, AssistantRunner, RunnerError, RunnerEvent,
    RunnerSessionInfo, RunnerToolRecord, RunnerTurnOutcome, RunnerTurnRequest,
};

/// Supervisor-held secret env vars scrubbed from runner child processes.
const SCRUBBED_ENV_VARS: &[&str] = &[
    "MCP_MUX_TOKEN",
    "MCP_MUX_BEARER_TOKEN",
    "QM_SESSION_TOKEN",
    "VAPID_PRIVATE_KEY",
];

/// Configuration for [`AgyStreamRunner`].
#[derive(Debug, Clone)]
pub struct AgyRunnerConfig {
    pub binary: String,
    pub model: String,
    pub extra_args: Vec<String>,
    pub workdir: Option<String>,
}

impl Default for AgyRunnerConfig {
    fn default() -> Self {
        Self {
            binary: "agy".to_string(),
            model: DEFAULT_ASSISTANT_MODEL.to_string(),
            extra_args: Vec::new(),
            workdir: None,
        }
    }
}

#[derive(Default)]
struct AgyState {
    session_id: Option<String>,
    active_fence: Option<RunnerProcessFence>,
    active_pid: Option<u32>,
    aborted: bool,
}

/// [`AssistantRunner`] driving `agy` in `--print --input-format stream-json --output-format stream-json` mode.
///
/// `agy` is the Sprint 1 default runner. It does not support mid-turn steering;
/// concurrent inputs while busy are queued by [`crate::TurnCoordinator`].
pub struct AgyStreamRunner {
    config: AgyRunnerConfig,
    state: Mutex<AgyState>,
}

impl AgyStreamRunner {
    pub fn new(config: AgyRunnerConfig) -> Self {
        Self {
            config,
            state: Mutex::new(AgyState::default()),
        }
    }

    pub fn with_model(model: impl Into<String>) -> Self {
        Self::new(AgyRunnerConfig {
            model: model.into(),
            ..Default::default()
        })
    }

    fn build_command(&self, model: &str, conversation_id: Option<&str>) -> Command {
        let mut cmd = Command::new(&self.config.binary);
        cmd.args([
            "--print",
            "--input-format",
            "stream-json",
            "--output-format",
            "stream-json",
            "--model",
            model,
        ]);
        if let Some(conv) = conversation_id.filter(|s| !s.is_empty()) {
            cmd.args(["--conversation", conv]);
        }
        for arg in &self.config.extra_args {
            // Hard invariant: never pass --dangerously-skip-permissions to agy.
            if arg.trim() == "--dangerously-skip-permissions" {
                continue;
            }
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

    /// Parses one NDJSON line emitted by `agy --output-format stream-json`.
    pub fn parse_stream_line(line: &str) -> Option<ParsedAgyLine> {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            return None;
        }
        let val: Value = serde_json::from_str(trimmed).ok()?;
        let kind = val.get("type").and_then(Value::as_str).unwrap_or("");
        match kind {
            "system" | "init" => {
                let sid = val
                    .get("session_id")
                    .or_else(|| val.get("conversation_id"))
                    .and_then(Value::as_str)
                    .map(ToString::to_string);
                Some(ParsedAgyLine::Session { session_id: sid })
            }
            "assistant_thinking_delta" | "thinking_delta" => {
                let text = extract_text_field(&val)?;
                Some(ParsedAgyLine::ThinkingDelta(text))
            }
            "assistant_text_delta" | "text_delta" | "content_block_delta" => {
                if let Some(delta) = val.get("delta") {
                    if delta.get("type").and_then(Value::as_str) == Some("thinking_delta") {
                        let t = delta
                            .get("thinking")
                            .or_else(|| delta.get("text"))
                            .and_then(Value::as_str)?;
                        return Some(ParsedAgyLine::ThinkingDelta(t.to_string()));
                    }
                    if let Some(t) = delta.get("text").and_then(Value::as_str) {
                        return Some(ParsedAgyLine::TextDelta(t.to_string()));
                    }
                }
                let text = extract_text_field(&val)?;
                Some(ParsedAgyLine::TextDelta(text))
            }
            "assistant" => {
                // Full assistant message chunk; extract text or tool_use blocks.
                let content = val
                    .get("message")
                    .and_then(|m| m.get("content"))
                    .and_then(Value::as_array);
                if let Some(blocks) = content {
                    let mut text_parts = Vec::new();
                    for block in blocks {
                        match block.get("type").and_then(Value::as_str) {
                            Some("text") => {
                                if let Some(t) = block.get("text").and_then(Value::as_str) {
                                    text_parts.push(t.to_string());
                                }
                            }
                            Some("tool_use") => {
                                let name = block
                                    .get("name")
                                    .and_then(Value::as_str)
                                    .unwrap_or("tool")
                                    .to_string();
                                return Some(ParsedAgyLine::ToolStart {
                                    tool_name: name,
                                    summary: block
                                        .get("input")
                                        .map(|v| v.to_string())
                                        .unwrap_or_default(),
                                });
                            }
                            _ => {}
                        }
                    }
                    if !text_parts.is_empty() {
                        return Some(ParsedAgyLine::TextDelta(text_parts.join("")));
                    }
                }
                extract_text_field(&val).map(ParsedAgyLine::TextDelta)
            }
            "tool_start" | "tool_use" => {
                let name = val
                    .get("tool_name")
                    .or_else(|| val.get("name"))
                    .and_then(Value::as_str)
                    .unwrap_or("tool")
                    .to_string();
                let summary = val
                    .get("summary")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                Some(ParsedAgyLine::ToolStart {
                    tool_name: name,
                    summary,
                })
            }
            "tool_end" | "tool_result" => {
                let name = val
                    .get("tool_name")
                    .or_else(|| val.get("name"))
                    .and_then(Value::as_str)
                    .unwrap_or("tool")
                    .to_string();
                let ok = !val
                    .get("is_error")
                    .and_then(Value::as_bool)
                    .unwrap_or(false)
                    && val.get("ok").and_then(Value::as_bool).unwrap_or(true);
                let summary = val
                    .get("summary")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string();
                Some(ParsedAgyLine::ToolEnd {
                    tool_name: name,
                    ok,
                    summary,
                })
            }
            "result" | "turn_end" => {
                let text = val
                    .get("result")
                    .or_else(|| val.get("text"))
                    .and_then(Value::as_str)
                    .map(ToString::to_string);
                let session_id = val
                    .get("session_id")
                    .or_else(|| val.get("conversation_id"))
                    .and_then(Value::as_str)
                    .map(ToString::to_string);
                let usage = val.get("usage");
                let input_tokens = usage
                    .and_then(|u| u.get("input_tokens"))
                    .and_then(Value::as_i64)
                    .unwrap_or(0);
                let output_tokens = usage
                    .and_then(|u| u.get("output_tokens"))
                    .and_then(Value::as_i64)
                    .unwrap_or(0);
                let is_error = val
                    .get("is_error")
                    .and_then(Value::as_bool)
                    .unwrap_or(false);
                if is_error {
                    let msg = text.unwrap_or_else(|| "agy reported error result".to_string());
                    return Some(ParsedAgyLine::Error(msg));
                }
                Some(ParsedAgyLine::Result {
                    text,
                    session_id,
                    input_tokens,
                    output_tokens,
                })
            }
            "error" => {
                let msg = val
                    .get("error")
                    .or_else(|| val.get("message"))
                    .and_then(Value::as_str)
                    .unwrap_or("unknown agy error")
                    .to_string();
                Some(ParsedAgyLine::Error(msg))
            }
            _ => None,
        }
    }
}

fn extract_text_field(val: &Value) -> Option<String> {
    val.get("text")
        .or_else(|| val.get("delta"))
        .or_else(|| val.get("content"))
        .and_then(Value::as_str)
        .map(ToString::to_string)
}

/// Parsed NDJSON frame from `agy --output-format stream-json`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ParsedAgyLine {
    Session {
        session_id: Option<String>,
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
    Result {
        text: Option<String>,
        session_id: Option<String>,
        input_tokens: i64,
        output_tokens: i64,
    },
    Error(String),
}

async fn kill_and_wait_child(child: &mut Child) {
    let _ = child.kill().await;
    let _ = child.wait().await;
}

#[async_trait]
impl AssistantRunner for AgyStreamRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Agy
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        let st = self.state.lock().await;
        RunnerSessionInfo {
            runner_kind: RunnerKind::Agy,
            model: self.config.model.clone(),
            session_id: st.session_id.clone(),
            fence: st.active_fence,
            supports_steering: false,
            alive: st.active_pid.is_some(),
        }
    }

    async fn run_turn(
        &self,
        req: RunnerTurnRequest,
        event_tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        let model = if req.model.trim().is_empty() {
            self.config.model.clone()
        } else {
            req.model.clone()
        };
        let prev_session = {
            let mut st = self.state.lock().await;
            st.aborted = false;
            st.session_id.clone()
        };

        let mut cmd = self.build_command(&model, prev_session.as_deref());
        let mut child = cmd
            .spawn()
            .map_err(|e| RunnerError::Spawn(format!("{}: {e}", self.config.binary)))?;

        let fence = child.id().map(|pid| RunnerProcessFence {
            pid,
            start_time_ticks: read_proc_start_time_ticks(pid).unwrap_or(0),
        });
        {
            let mut st = self.state.lock().await;
            st.active_fence = fence;
            st.active_pid = child.id();
        }

        let _ = event_tx.send(RunnerEvent::SessionStarted {
            session_id: prev_session.clone().unwrap_or_default(),
            model: model.clone(),
            fence,
        });

        // Write NDJSON user prompt on stdin and close stdin so `--print` finishes cleanly.
        let combined_prompt = if req.system_prompt.trim().is_empty() {
            req.user_prompt.clone()
        } else {
            format!("{}\n\n{}", req.system_prompt, req.user_prompt)
        };
        let input_frame = json!({
            "type": "user",
            "message": {
                "role": "user",
                "content": [{ "type": "text", "text": combined_prompt }]
            }
        });
        if let Some(mut stdin) = child.stdin.take() {
            let mut line = serde_json::to_string(&input_frame)
                .map_err(|e| RunnerError::Protocol(e.to_string()))?;
            line.push('\n');
            if let Err(e) = stdin.write_all(line.as_bytes()).await {
                kill_and_wait_child(&mut child).await;
                let mut st = self.state.lock().await;
                st.active_pid = None;
                return Err(RunnerError::Crashed {
                    reason: format!("stdin write failed: {e}"),
                    exited_fence: fence,
                });
            }
            let _ = stdin.shutdown().await;
        }

        let stdout = child
            .stdout
            .take()
            .ok_or_else(|| RunnerError::Io("missing agy stdout".to_string()))?;
        let mut reader = BufReader::new(stdout).lines();

        let mut accumulated = String::new();
        let mut final_text: Option<String> = None;
        let mut session_id = prev_session;
        let mut input_tokens = 0i64;
        let mut output_tokens = 0i64;
        let mut tools = Vec::new();
        let mut stream_err: Option<String> = None;

        while let Ok(Some(line)) = reader.next_line().await {
            if let Some(parsed) = Self::parse_stream_line(&line) {
                match parsed {
                    ParsedAgyLine::Session { session_id: sid } => {
                        if let Some(s) = sid {
                            session_id = Some(s.clone());
                            let _ = event_tx.send(RunnerEvent::SessionStarted {
                                session_id: s,
                                model: model.clone(),
                                fence,
                            });
                        }
                    }
                    ParsedAgyLine::ThinkingDelta(t) => {
                        let safe = redact_secrets(&t);
                        let _ = event_tx.send(RunnerEvent::ThinkingDelta(safe));
                    }
                    ParsedAgyLine::TextDelta(t) => {
                        let safe = redact_secrets(&t);
                        accumulated.push_str(&safe);
                        let _ = event_tx.send(RunnerEvent::TextDelta(safe));
                    }
                    ParsedAgyLine::ToolStart { tool_name, summary } => {
                        let _ = event_tx.send(RunnerEvent::ToolStart {
                            tool_name,
                            summary: redact_secrets(&summary),
                        });
                    }
                    ParsedAgyLine::ToolEnd {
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
                    ParsedAgyLine::Result {
                        text,
                        session_id: sid,
                        input_tokens: it,
                        output_tokens: ot,
                    } => {
                        if let Some(t) = text {
                            final_text = Some(redact_secrets(&t));
                        }
                        if let Some(s) = sid {
                            session_id = Some(s);
                        }
                        input_tokens = it;
                        output_tokens = ot;
                    }
                    ParsedAgyLine::Error(msg) => {
                        stream_err = Some(redact_secrets(&msg));
                    }
                }
            }
        }

        let status = child
            .wait()
            .await
            .map_err(|e| RunnerError::Io(e.to_string()))?;

        let was_aborted = {
            let mut st = self.state.lock().await;
            st.active_pid = None;
            if let Some(s) = &session_id {
                st.session_id = Some(s.clone());
            }
            st.aborted
        };

        if was_aborted {
            return Err(RunnerError::Aborted("turn aborted by operator".to_string()));
        }
        if let Some(msg) = stream_err {
            return Err(RunnerError::Crashed {
                reason: msg,
                exited_fence: fence,
            });
        }
        if !status.success() {
            return Err(RunnerError::Crashed {
                reason: format!("agy exited with status {status}"),
                exited_fence: fence,
            });
        }

        let assistant_text = final_text.unwrap_or(accumulated);
        let _ = event_tx.send(RunnerEvent::TurnFinished {
            assistant_text: assistant_text.clone(),
            input_tokens,
            output_tokens,
            session_id: session_id.clone(),
        });

        Ok(RunnerTurnOutcome {
            assistant_text,
            tools,
            input_tokens,
            output_tokens,
            session_id,
        })
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        let mut st = self.state.lock().await;
        st.aborted = true;
        if let Some(pid) = st.active_pid {
            let _ = Command::new("kill")
                .args(["-TERM", &pid.to_string()])
                .status()
                .await;
        }
        Ok(())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        let mut st = self.state.lock().await;
        let prev = st.active_fence.take();
        st.active_pid = None;
        st.session_id = None;
        st.aborted = false;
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
    fn parses_agy_stream_json_events() {
        assert_eq!(
            AgyStreamRunner::parse_stream_line(r#"{"type":"system","session_id":"conv-1"}"#),
            Some(ParsedAgyLine::Session {
                session_id: Some("conv-1".to_string())
            })
        );
        assert_eq!(
            AgyStreamRunner::parse_stream_line(
                r#"{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi "}}"#
            ),
            Some(ParsedAgyLine::TextDelta("hi ".to_string()))
        );
        assert_eq!(
            AgyStreamRunner::parse_stream_line(
                r#"{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}"#
            ),
            Some(ParsedAgyLine::ThinkingDelta("hmm".to_string()))
        );
        assert_eq!(
            AgyStreamRunner::parse_stream_line(
                r#"{"type":"result","result":"done","session_id":"conv-1","usage":{"input_tokens":10,"output_tokens":5}}"#
            ),
            Some(ParsedAgyLine::Result {
                text: Some("done".to_string()),
                session_id: Some("conv-1".to_string()),
                input_tokens: 10,
                output_tokens: 5
            })
        );
    }

    #[test]
    fn agy_runner_never_passes_dangerously_skip_permissions() {
        let runner = AgyStreamRunner::new(AgyRunnerConfig {
            extra_args: vec![
                "--dangerously-skip-permissions".into(),
                "--effort".into(),
                "high".into(),
            ],
            ..Default::default()
        });
        let cmd = runner.build_command("gemini-4-neon-high", None);
        let args: Vec<String> = cmd
            .as_std()
            .get_args()
            .map(|a| a.to_string_lossy().into_owned())
            .collect();
        assert!(!args.iter().any(|a| a == "--dangerously-skip-permissions"));
        assert!(args.iter().any(|a| a == "--effort"));
    }
}
