//! Pure zero-I/O hook telemetry & stall/thrash loop detector.
//!
//! Piggybacks on `quartermaster msg hook` (`PostToolUse` / `PreToolUse` /
//! `PreInvocation`) to detect agents stuck in repetitive tool loops,
//! consecutive error spirals, or runaway tool-call budgets while adding zero
//! Postgres traffic on healthy turns.

use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::time::format_system_time_rfc3339;

/// Event kind written to `qm.events` when the hook loop guard detects thrashing.
pub const EVENT_TASK_THRASHING: &str = "task.thrashing";

/// Subdirectory under `$QM_STATE_DIR` storing per-task ring-buffer telemetry JSON.
pub const TELEMETRY_DIR_NAME: &str = "telemetry";

/// Fixed ring-buffer length stored per task in `$QM_STATE_DIR/telemetry/<task_id>.json`.
pub const TELEMETRY_RING_LEN: usize = 16;

/// Default sliding window size examined for identical `(tool, target)` repeats.
pub const DEFAULT_LOOP_GUARD_REPEAT_WINDOW: usize = 10;

/// Default repeat threshold within the sliding window with zero progress.
pub const DEFAULT_LOOP_GUARD_REPEAT_THRESHOLD: usize = 5;

/// Default consecutive tool error threshold before firing the loop guard.
pub const DEFAULT_LOOP_GUARD_CONSECUTIVE_FAILURES: u32 = 6;

/// Default per-task tool-call budget (0 = uncapped).
pub const DEFAULT_LOOP_GUARD_MAX_TOOL_CALLS: u64 = 150;

/// Tunable thresholds for the hook-driven stall/thrash detector.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
pub struct LoopGuardConfig {
    pub repeat_window: usize,
    pub repeat_threshold: usize,
    pub consecutive_failure_threshold: u32,
    pub max_tool_calls: u64,
}

impl Default for LoopGuardConfig {
    fn default() -> Self {
        Self {
            repeat_window: DEFAULT_LOOP_GUARD_REPEAT_WINDOW,
            repeat_threshold: DEFAULT_LOOP_GUARD_REPEAT_THRESHOLD,
            consecutive_failure_threshold: DEFAULT_LOOP_GUARD_CONSECUTIVE_FAILURES,
            max_tool_calls: DEFAULT_LOOP_GUARD_MAX_TOOL_CALLS,
        }
    }
}

/// Normalized observation parsed from a harness hook's stdin JSON payload.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HookToolSample {
    pub tool_name: String,
    pub target: String,
    pub is_error: bool,
    pub cwd: Option<String>,
}

/// One entry in the per-task sliding ring buffer.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ToolCallFingerprint {
    pub hash: u64,
    pub tool: String,
    pub target: String,
    #[serde(default)]
    pub failed: bool,
}

/// Local per-task telemetry persisted atomically in `$QM_STATE_DIR/telemetry/<task_id>.json`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskTelemetryState {
    pub task_id: String,
    #[serde(default)]
    pub tool_calls_total: u64,
    #[serde(default)]
    pub consecutive_failures: u32,
    #[serde(default)]
    pub last_progress_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_git_fingerprint: Option<String>,
    /// Number of tool calls since the last observed git progress change.
    #[serde(default)]
    pub calls_since_progress: u64,
    #[serde(default)]
    pub sliding_window: Vec<ToolCallFingerprint>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thrash_alert_emitted_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thrash_alert_reason: Option<String>,
    #[serde(default)]
    pub updated_at: String,
}

impl TaskTelemetryState {
    pub fn new(task_id: impl Into<String>, now: SystemTime) -> Self {
        let ts = format_system_time_rfc3339(now);
        Self {
            task_id: task_id.into(),
            tool_calls_total: 0,
            consecutive_failures: 0,
            last_progress_at: ts.clone(),
            last_git_fingerprint: None,
            calls_since_progress: 0,
            sliding_window: Vec::new(),
            thrash_alert_emitted_at: None,
            thrash_alert_reason: None,
            updated_at: ts,
        }
    }
}

/// Specific reason the loop guard fired on a tool call.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ThrashReason {
    RepeatedToolCall {
        tool: String,
        target: String,
        count: usize,
        window: usize,
    },
    ConsecutiveFailures {
        count: u32,
        last_tool: String,
    },
    ToolCallBudgetExceeded {
        total: u64,
        max: u64,
    },
}

impl ThrashReason {
    pub fn reason_code(&self) -> &'static str {
        match self {
            Self::RepeatedToolCall { .. } => "repeated_tool_call",
            Self::ConsecutiveFailures { .. } => "consecutive_tool_failures",
            Self::ToolCallBudgetExceeded { .. } => "tool_call_budget_exceeded",
        }
    }

    pub fn summary(&self) -> String {
        match self {
            Self::RepeatedToolCall {
                tool,
                target,
                count,
                window,
            } => {
                if target.is_empty() {
                    format!(
                        "repeated tool {tool} {count} times in last {window} calls with no diff change"
                    )
                } else {
                    format!(
                        "repeated {tool} ({target}) {count} times in last {window} calls with no diff change"
                    )
                }
            }
            Self::ConsecutiveFailures { count, last_tool } => {
                format!("{count} consecutive tool failures (latest: {last_tool})")
            }
            Self::ToolCallBudgetExceeded { total, max } => {
                format!("tool call budget exceeded ({total}/{max} calls)")
            }
        }
    }

    /// Formats the one-paragraph steer warning injected into the harness hook response.
    pub fn format_steer_warning(&self, task_id: &str) -> String {
        match self {
            Self::RepeatedToolCall {
                tool,
                target,
                count,
                ..
            } => {
                let what = if target.is_empty() {
                    tool.clone()
                } else {
                    format!("{tool} ({target})")
                };
                format!(
                    "[QUARTERMASTER LOOP GUARD] You have repeated {what} {count} times with no diff change — stop, reassess, or record a blocker via `quartermaster status {task_id} needs_me`"
                )
            }
            Self::ConsecutiveFailures { count, last_tool } => format!(
                "[QUARTERMASTER LOOP GUARD] {count} consecutive tool calls failed (latest: {last_tool}) — stop, reassess your approach, or record a blocker via `quartermaster status {task_id} needs_me`"
            ),
            Self::ToolCallBudgetExceeded { total, max } => format!(
                "[QUARTERMASTER LOOP GUARD] Tool-call budget reached ({total}/{max}) — wrap up, hand off progress, or record a blocker via `quartermaster status {task_id} needs_me`"
            ),
        }
    }
}

/// Output of evaluating one hook tool sample against [`TaskTelemetryState`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LoopGuardDecision {
    pub triggered: Option<ThrashReason>,
    /// True only on the first detection in a thrash episode (deduplicated until
    /// git progress resumes) so Postgres receives at most one `task.thrashing`
    /// event per episode.
    pub should_emit_event: bool,
    /// Non-empty warning string to inject into the hook response when triggered.
    pub steer_warning: Option<String>,
    /// True if git fingerprint advanced and cleared any prior thrash state.
    pub progress_detected: bool,
}

/// Parses harness hook stdin JSON (Claude Code, Codex, Antigravity) into a
/// normalized [`HookToolSample`]. Returns `None` on empty or unparseable input
/// so hook execution stays strictly fail-open.
pub fn parse_hook_stdin_sample(stdin_raw: &str) -> Option<HookToolSample> {
    let trimmed = stdin_raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let val: Value = serde_json::from_str(trimmed).ok()?;
    let obj = val.as_object()?;

    let tool_name = obj
        .get("tool_name")
        .or_else(|| obj.get("toolName"))
        .or_else(|| obj.get("tool"))
        .or_else(|| obj.get("name"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())?
        .to_string();

    let tool_input = obj
        .get("tool_input")
        .or_else(|| obj.get("toolInput"))
        .or_else(|| obj.get("input"))
        .or_else(|| obj.get("arguments"));
    let target = extract_normalized_target(tool_input);

    let is_error = detect_tool_error(obj);

    let cwd = obj
        .get("cwd")
        .or_else(|| obj.get("working_directory"))
        .or_else(|| obj.get("workingDirectory"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);

    Some(HookToolSample {
        tool_name,
        target,
        is_error,
        cwd,
    })
}

fn extract_normalized_target(input: Option<&Value>) -> String {
    let Some(val) = input else {
        return String::new();
    };
    let raw = match val {
        Value::String(s) => s.as_str(),
        Value::Object(map) => {
            // Check common tool parameter keys across Claude/Codex/Agy.
            const KEYS: &[&str] = &[
                "command",
                "CommandLine",
                "cmd",
                "file_path",
                "path",
                "Path",
                "TargetFile",
                "target",
                "pattern",
                "query",
                "url",
            ];
            let mut found = "";
            for k in KEYS {
                if let Some(s) = map.get(*k).and_then(Value::as_str) {
                    if !s.trim().is_empty() {
                        found = s;
                        break;
                    }
                }
            }
            found
        }
        _ => "",
    };
    normalize_target_summary(raw)
}

fn normalize_target_summary(raw: &str) -> String {
    let collapsed = raw.split_whitespace().collect::<Vec<_>>().join(" ");
    let mut out: String = collapsed.chars().take(120).collect();
    if collapsed.chars().count() > 120 {
        out.push_str("...");
    }
    out
}

fn detect_tool_error(obj: &serde_json::Map<String, Value>) -> bool {
    if obj.get("is_error").and_then(Value::as_bool) == Some(true)
        || obj.get("isError").and_then(Value::as_bool) == Some(true)
        || obj.get("tool_error").and_then(Value::as_bool) == Some(true)
    {
        return true;
    }
    if obj.get("error").is_some_and(|v| {
        !v.is_null() && v != &Value::Bool(false) && v != &Value::String(String::new())
    }) {
        return true;
    }
    if let Some(resp) = obj.get("tool_response").or_else(|| obj.get("toolResponse")) {
        if resp.get("is_error").and_then(Value::as_bool) == Some(true)
            || resp.get("isError").and_then(Value::as_bool) == Some(true)
        {
            return true;
        }
        if let Some(code) = resp
            .get("exit_code")
            .or_else(|| resp.get("exitCode"))
            .and_then(Value::as_i64)
        {
            if code != 0 {
                return true;
            }
        }
    }
    false
}

/// Computes a deterministic 64-bit fingerprint for `(tool, normalized_target)`.
pub fn hash_tool_call(tool: &str, target: &str) -> u64 {
    let mut hasher = DefaultHasher::new();
    tool.trim().to_ascii_lowercase().hash(&mut hasher);
    0xffu8.hash(&mut hasher);
    target.trim().hash(&mut hasher);
    hasher.finish()
}

/// Checks whether the incoming sample already matches enough recent entries in
/// `state.sliding_window` that checking git progress is worthwhile (avoids
/// spawning `git` on ordinary non-repeating tool calls).
pub fn should_probe_git_progress(
    state: &TaskTelemetryState,
    sample: &HookToolSample,
    config: &LoopGuardConfig,
) -> bool {
    if state.thrash_alert_emitted_at.is_some() {
        return true;
    }
    if config.consecutive_failure_threshold > 0
        && sample.is_error
        && state.consecutive_failures + 1 >= config.consecutive_failure_threshold
    {
        return true;
    }
    let h = hash_tool_call(&sample.tool_name, &sample.target);
    let window = config.repeat_window.clamp(1, TELEMETRY_RING_LEN);
    let recent_matches = state
        .sliding_window
        .iter()
        .rev()
        .take(window.saturating_sub(1))
        .filter(|e| e.hash == h)
        .count();
    recent_matches + 1 >= config.repeat_threshold.max(2)
}

/// Pure telemetry transition & thrash evaluation.
pub fn evaluate_hook_telemetry(
    state: &mut TaskTelemetryState,
    sample: &HookToolSample,
    git_fingerprint: Option<&str>,
    config: &LoopGuardConfig,
    now: SystemTime,
) -> LoopGuardDecision {
    let now_str = format_system_time_rfc3339(now);
    state.updated_at = now_str.clone();
    state.tool_calls_total = state.tool_calls_total.saturating_add(1);

    let mut progress_detected = false;
    if let Some(fp) = git_fingerprint.map(str::trim).filter(|s| !s.is_empty()) {
        match state.last_git_fingerprint.as_deref() {
            Some(prev) if prev != fp => {
                progress_detected = true;
                state.last_git_fingerprint = Some(fp.to_string());
                state.last_progress_at = now_str.clone();
                state.calls_since_progress = 0;
                // Progress resumed — clear prior thrash episode & window so fresh work starts clean.
                state.thrash_alert_emitted_at = None;
                state.thrash_alert_reason = None;
                state.sliding_window.clear();
            }
            None => {
                state.last_git_fingerprint = Some(fp.to_string());
            }
            Some(_) => {}
        }
    }

    if !progress_detected {
        state.calls_since_progress = state.calls_since_progress.saturating_add(1);
    }

    if sample.is_error {
        state.consecutive_failures = state.consecutive_failures.saturating_add(1);
    } else {
        state.consecutive_failures = 0;
    }

    let hash = hash_tool_call(&sample.tool_name, &sample.target);
    state.sliding_window.push(ToolCallFingerprint {
        hash,
        tool: sample.tool_name.clone(),
        target: sample.target.clone(),
        failed: sample.is_error,
    });
    if state.sliding_window.len() > TELEMETRY_RING_LEN {
        let excess = state.sliding_window.len() - TELEMETRY_RING_LEN;
        state.sliding_window.drain(0..excess);
    }

    let repeat_window = config.repeat_window.clamp(1, TELEMETRY_RING_LEN);
    let repeat_threshold = config.repeat_threshold.max(2);

    let repeat_count = state
        .sliding_window
        .iter()
        .rev()
        .take(repeat_window)
        .filter(|e| e.hash == hash)
        .count();

    let triggered = if !progress_detected && repeat_count >= repeat_threshold {
        Some(ThrashReason::RepeatedToolCall {
            tool: sample.tool_name.clone(),
            target: sample.target.clone(),
            count: repeat_count,
            window: repeat_window,
        })
    } else if config.consecutive_failure_threshold > 0
        && state.consecutive_failures >= config.consecutive_failure_threshold
    {
        Some(ThrashReason::ConsecutiveFailures {
            count: state.consecutive_failures,
            last_tool: sample.tool_name.clone(),
        })
    } else if config.max_tool_calls > 0 && state.tool_calls_total >= config.max_tool_calls {
        Some(ThrashReason::ToolCallBudgetExceeded {
            total: state.tool_calls_total,
            max: config.max_tool_calls,
        })
    } else {
        None
    };

    let (should_emit_event, steer_warning) = match &triggered {
        Some(reason) => {
            let reason_code = reason.reason_code().to_string();
            let first_for_episode = state.thrash_alert_emitted_at.is_none()
                || state.thrash_alert_reason.as_deref() != Some(reason_code.as_str());
            if first_for_episode {
                state.thrash_alert_emitted_at = Some(now_str);
                state.thrash_alert_reason = Some(reason_code);
            }
            (
                first_for_episode,
                Some(reason.format_steer_warning(&state.task_id)),
            )
        }
        None => (false, None),
    };

    LoopGuardDecision {
        triggered,
        should_emit_event,
        steer_warning,
        progress_detected,
    }
}

/// Active thrashing alert surfaced from `qm.events` (`task.thrashing`) into
/// `catchup` and reconciliation.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskThrashAlert {
    pub task_id: String,
    pub reason_code: String,
    pub summary: String,
    pub tool_calls_total: u64,
    pub consecutive_failures: u32,
    pub event_id: String,
    pub detected_at: String,
}

#[cfg(test)]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use super::*;

    fn sample(tool: &str, target: &str, is_error: bool) -> HookToolSample {
        HookToolSample {
            tool_name: tool.to_string(),
            target: target.to_string(),
            is_error,
            cwd: None,
        }
    }

    #[test]
    fn repeated_tool_calls_without_progress_trigger_loop_guard_and_deduplicate_event() {
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let mut state = TaskTelemetryState::new("t-loop01", t0);
        let cfg = LoopGuardConfig::default();

        for i in 0..4 {
            let d = evaluate_hook_telemetry(
                &mut state,
                &sample("Bash", "cargo test", true),
                Some("abc123:clean"),
                &cfg,
                t0 + Duration::from_secs(i),
            );
            assert!(
                d.triggered.is_none(),
                "call {} should not trigger yet",
                i + 1
            );
            assert!(!d.should_emit_event);
        }

        // 5th repeat triggers loop guard and emits one event.
        let d5 = evaluate_hook_telemetry(
            &mut state,
            &sample("Bash", "cargo test", true),
            Some("abc123:clean"),
            &cfg,
            t0 + Duration::from_secs(5),
        );
        assert!(matches!(
            d5.triggered,
            Some(ThrashReason::RepeatedToolCall { count: 5, .. })
        ));
        assert!(d5.should_emit_event);
        assert!(d5
            .steer_warning
            .as_deref()
            .unwrap()
            .contains("[QUARTERMASTER LOOP GUARD]"));

        // 6th repeat still warns locally, but does NOT spam Postgres with duplicate events.
        let d6 = evaluate_hook_telemetry(
            &mut state,
            &sample("Bash", "cargo test", true),
            Some("abc123:clean"),
            &cfg,
            t0 + Duration::from_secs(6),
        );
        assert!(d6.triggered.is_some());
        assert!(!d6.should_emit_event);

        // Git progress clears the thrash episode and resets repetition window.
        let d7 = evaluate_hook_telemetry(
            &mut state,
            &sample("Bash", "cargo test", false),
            Some("def456:dirty"),
            &cfg,
            t0 + Duration::from_secs(7),
        );
        assert!(d7.progress_detected);
        assert!(d7.triggered.is_none());
        assert!(state.thrash_alert_emitted_at.is_none());
    }

    #[test]
    fn consecutive_failures_and_budget_exceeded_trigger_independently() {
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let mut state = TaskTelemetryState::new("t-fail01", t0);
        let cfg = LoopGuardConfig {
            repeat_window: 10,
            repeat_threshold: 5,
            consecutive_failure_threshold: 3,
            max_tool_calls: 10,
        };

        for i in 0..2 {
            let d = evaluate_hook_telemetry(
                &mut state,
                &sample("Bash", &format!("cmd-{i}"), true),
                None,
                &cfg,
                t0 + Duration::from_secs(i),
            );
            assert!(d.triggered.is_none());
        }
        let d3 = evaluate_hook_telemetry(
            &mut state,
            &sample("Bash", "cmd-2", true),
            None,
            &cfg,
            t0 + Duration::from_secs(3),
        );
        assert!(matches!(
            d3.triggered,
            Some(ThrashReason::ConsecutiveFailures { count: 3, .. })
        ));
        assert!(d3.should_emit_event);

        // Budget exceeded
        let mut state2 = TaskTelemetryState::new("t-budg01", t0);
        let budget_cfg = LoopGuardConfig {
            max_tool_calls: 3,
            ..LoopGuardConfig::default()
        };
        for i in 0..2 {
            let d = evaluate_hook_telemetry(
                &mut state2,
                &sample("Read", &format!("f{i}.rs"), false),
                None,
                &budget_cfg,
                t0 + Duration::from_secs(i),
            );
            assert!(d.triggered.is_none());
        }
        let d_over = evaluate_hook_telemetry(
            &mut state2,
            &sample("Read", "f2.rs", false),
            None,
            &budget_cfg,
            t0 + Duration::from_secs(3),
        );
        assert!(matches!(
            d_over.triggered,
            Some(ThrashReason::ToolCallBudgetExceeded { total: 3, max: 3 })
        ));
    }

    #[test]
    fn parse_hook_stdin_handles_claude_codex_and_agy_shapes() {
        let claude = r#"{"tool_name":"Bash","tool_input":{"command":"cargo test --workspace"},"tool_response":{"exit_code":1},"cwd":"/tmp/repo"}"#;
        let s = parse_hook_stdin_sample(claude).unwrap();
        assert_eq!(s.tool_name, "Bash");
        assert_eq!(s.target, "cargo test --workspace");
        assert!(s.is_error);
        assert_eq!(s.cwd.as_deref(), Some("/tmp/repo"));

        let agy = r#"{"toolName":"edit_file","toolInput":{"Path":"/tmp/a.rs"},"isError":false}"#;
        let s2 = parse_hook_stdin_sample(agy).unwrap();
        assert_eq!(s2.tool_name, "edit_file");
        assert_eq!(s2.target, "/tmp/a.rs");
        assert!(!s2.is_error);

        assert!(parse_hook_stdin_sample("").is_none());
        assert!(parse_hook_stdin_sample("not json").is_none());
    }
}
