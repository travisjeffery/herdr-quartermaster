//! Local atomic ring-buffer telemetry store for the hook-driven stall/thrash
//! loop guard (`$QM_STATE_DIR/telemetry/<task_id>.json`).
//!
//! Designed for zero Postgres traffic and zero subprocess spawns on normal
//! healthy tool calls; git progress is only probed when the sliding window
//! approaches a repeat or consecutive-failure threshold.

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{Duration, SystemTime};

use qm_core::{
    evaluate_hook_telemetry, sha256_hex, should_probe_git_progress, valid_task_id, HookToolSample,
    LoopGuardConfig, LoopGuardDecision, TaskTelemetryState, TELEMETRY_DIR_NAME,
};

/// Returns `<state_dir>/telemetry/<task_id>.json` when `task_id` is valid.
pub fn telemetry_file_path(state_dir: &Path, task_id: &str) -> Option<PathBuf> {
    let trimmed = task_id.trim();
    if !valid_task_id(trimmed) {
        return None;
    }
    Some(
        state_dir
            .join(TELEMETRY_DIR_NAME)
            .join(format!("{trimmed}.json")),
    )
}

/// Loads persisted telemetry state for `task_id`, returning a fresh state if
/// the file does not exist or cannot be parsed (fail-open).
pub fn load_telemetry_state(
    state_dir: &Path,
    task_id: &str,
    now: SystemTime,
) -> TaskTelemetryState {
    let Some(path) = telemetry_file_path(state_dir, task_id) else {
        return TaskTelemetryState::new(task_id, now);
    };
    let Ok(raw) = fs::read_to_string(&path) else {
        return TaskTelemetryState::new(task_id, now);
    };
    serde_json::from_str::<TaskTelemetryState>(&raw)
        .ok()
        .filter(|s| s.task_id == task_id)
        .unwrap_or_else(|| TaskTelemetryState::new(task_id, now))
}

/// Atomically persists `state` under `<state_dir>/telemetry/<task_id>.json`
/// via temp-file + rename. Strictly best-effort so hooks never fail on disk I/O.
pub fn save_telemetry_state_atomic(state_dir: &Path, state: &TaskTelemetryState) {
    let Some(path) = telemetry_file_path(state_dir, &state.task_id) else {
        return;
    };
    let Some(parent) = path.parent() else {
        return;
    };
    if fs::create_dir_all(parent).is_err() {
        return;
    }
    let Ok(bytes) = serde_json::to_vec(state) else {
        return;
    };
    let tmp = parent.join(format!(".{}.{}.tmp", state.task_id, std::process::id()));
    if fs::write(&tmp, bytes).is_ok() {
        let _ = fs::rename(&tmp, &path);
    }
}

/// Removes any local telemetry state file for `task_id` (best-effort).
pub fn clear_telemetry_state(state_dir: &Path, task_id: &str) {
    if let Some(path) = telemetry_file_path(state_dir, task_id) {
        let _ = fs::remove_file(path);
    }
}

/// Computes a compact `<HEAD>:<status_sha256_16>` fingerprint for `cwd` so the
/// loop guard can distinguish real edits/commits from spinning in place.
/// Returns `None` if `cwd` is not a git repository or git fails/times out.
pub fn probe_git_progress_fingerprint(cwd: &Path) -> Option<String> {
    if !cwd.is_dir() {
        return None;
    }
    let head_out = Command::new("git")
        .arg("-C")
        .arg(cwd)
        .args(["rev-parse", "--short=12", "HEAD"])
        .output()
        .ok()?;
    let head = if head_out.status.success() {
        String::from_utf8_lossy(&head_out.stdout).trim().to_string()
    } else {
        "nohead".to_string()
    };

    let status_out = Command::new("git")
        .arg("-C")
        .arg(cwd)
        .args(["status", "--porcelain=v1", "--untracked-files=normal"])
        .output()
        .ok()?;
    if !status_out.status.success() {
        return None;
    }

    let diff_out = Command::new("git")
        .arg("-C")
        .arg(cwd)
        .args(["diff", "--stat"])
        .output()
        .ok()?;

    let mut combined = Vec::with_capacity(status_out.stdout.len() + diff_out.stdout.len() + 4);
    combined.extend_from_slice(&status_out.stdout);
    combined.extend_from_slice(b"\n--\n");
    if diff_out.status.success() {
        combined.extend_from_slice(&diff_out.stdout);
    }
    let digest = sha256_hex(&combined);
    Some(format!("{head}:{}", &digest[..16]))
}

/// Updates `<state_dir>/telemetry/<task_id>.json` with one observed tool call
/// and evaluates the stall/thrash loop guard.
///
/// Only probes git when `should_probe_git_progress` returns true (or when an
/// explicit `git_fingerprint_override` is provided in tests), keeping normal
/// tool calls O(1) with zero subprocess overhead.
pub fn record_hook_tool_telemetry(
    state_dir: &Path,
    task_id: &str,
    sample: &HookToolSample,
    git_fingerprint_override: Option<&str>,
    config: &LoopGuardConfig,
    now: SystemTime,
) -> (TaskTelemetryState, LoopGuardDecision) {
    let mut state = load_telemetry_state(state_dir, task_id, now);
    let owned_fp: Option<String> = match git_fingerprint_override {
        Some(fp) => Some(fp.to_string()),
        None if should_probe_git_progress(&state, sample, config) => {
            let dir = sample
                .cwd
                .as_deref()
                .map(PathBuf::from)
                .or_else(|| std::env::current_dir().ok());
            dir.as_deref().and_then(probe_git_progress_fingerprint)
        }
        None => None,
    };

    let decision = evaluate_hook_telemetry(&mut state, sample, owned_fp.as_deref(), config, now);
    save_telemetry_state_atomic(state_dir, &state);
    (state, decision)
}

/// Helper used by tests or callers that want to verify whether a task's local
/// telemetry has been updated within `window`.
pub fn telemetry_recently_active(
    state_dir: &Path,
    task_id: &str,
    window: Duration,
    now: SystemTime,
) -> bool {
    let Some(path) = telemetry_file_path(state_dir, task_id) else {
        return false;
    };
    let Ok(meta) = fs::metadata(path) else {
        return false;
    };
    let Ok(modified) = meta.modified() else {
        return false;
    };
    now.duration_since(modified)
        .map(|d| d <= window)
        .unwrap_or(true)
}

#[cfg(test)]
mod tests {
    use std::time::UNIX_EPOCH;

    use qm_core::ThrashReason;

    use super::*;

    fn scratch_dir(tag: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir =
            std::env::temp_dir().join(format!("qm-telemetry-{tag}-{}-{nanos}", std::process::id()));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn persists_ring_buffer_and_detects_thrash_across_invocations() {
        let dir = scratch_dir("thrash");
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let cfg = LoopGuardConfig {
            repeat_window: 10,
            repeat_threshold: 4,
            consecutive_failure_threshold: 6,
            max_tool_calls: 50,
        };
        let sample = HookToolSample {
            tool_name: "Bash".to_string(),
            target: "cargo test".to_string(),
            is_error: true,
            cwd: None,
        };

        for i in 0..3 {
            let (_, decision) = record_hook_tool_telemetry(
                &dir,
                "t-hook01",
                &sample,
                Some("abc123:0000"),
                &cfg,
                t0 + Duration::from_secs(i),
            );
            assert!(decision.triggered.is_none());
        }

        let (state4, decision4) = record_hook_tool_telemetry(
            &dir,
            "t-hook01",
            &sample,
            Some("abc123:0000"),
            &cfg,
            t0 + Duration::from_secs(4),
        );
        assert_eq!(state4.tool_calls_total, 4);
        assert!(matches!(
            decision4.triggered,
            Some(ThrashReason::RepeatedToolCall { count: 4, .. })
        ));
        assert!(decision4.should_emit_event);

        // Reloading from disk reflects persisted state.
        let reloaded = load_telemetry_state(&dir, "t-hook01", t0);
        assert_eq!(reloaded.tool_calls_total, 4);
        assert!(reloaded.thrash_alert_emitted_at.is_some());

        clear_telemetry_state(&dir, "t-hook01");
        assert!(!telemetry_file_path(&dir, "t-hook01").unwrap().exists());
        let _ = fs::remove_dir_all(&dir);
    }
}
