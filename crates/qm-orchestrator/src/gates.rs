//! Deterministic pre-review conformance gates (T2.4).
//!
//! Runs configured repo/default conformance gates (`require_clean_worktree`,
//! `git_diff_check`, and custom shell commands with per-gate timeouts) against
//! the isolated checkout at `head_sha` *before* spending tokens on an LLM
//! reviewer pane. Every gate execution is recorded as a structured
//! `qm.evidence_artifacts` row (command, argv, exit code, git HEAD,
//! stdout/stderr SHA-256, duration, bounded snippet) and a canonical
//! `review.gate_passed` / `review.gate_failed` event.

use std::io::Read;
#[cfg(unix)]
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use qm_herdr::{inspect_worktree_for_cleanup, BoxFuture, WorktreeInspection};
use qm_store::{
    sha256_hex, truncate_snippet, EvidenceArtifactKind, GateSuiteReport,
    RecordEvidenceArtifactInput, ReviewGateSection, WriteStore, MAX_ARTIFACT_SNIPPET_BYTES,
};

use crate::dispatch::OrchestratorError;

#[cfg(unix)]
extern "C" {
    fn kill(pid: i32, sig: i32) -> i32;
}

/// Raw execution result of one deterministic gate command.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GateCommandOutput {
    pub exit_code: i32,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
    pub duration_ms: i64,
    pub timed_out: bool,
}

/// Injectable execution seam for running deterministic pre-review gate commands
/// (swappable in tests and `qm-sim` DST worlds).
pub trait GateRunner: Send + Sync {
    fn run_command<'a>(
        &'a self,
        workdir: &'a Path,
        cmd: &'a str,
        timeout: Duration,
    ) -> BoxFuture<'a, Result<GateCommandOutput, OrchestratorError>>;
}

/// Default [`GateRunner`] invoking `/bin/sh -c <cmd>` inside `workdir` with
/// process-group kill-on-timeout so hung build/test commands never stall a
/// review or reconciler pass.
#[derive(Debug, Default, Clone, Copy)]
pub struct CommandGateRunner;

impl GateRunner for CommandGateRunner {
    fn run_command<'a>(
        &'a self,
        workdir: &'a Path,
        cmd: &'a str,
        timeout: Duration,
    ) -> BoxFuture<'a, Result<GateCommandOutput, OrchestratorError>> {
        let dir = workdir.to_path_buf();
        let command_str = cmd.to_string();
        Box::pin(async move {
            tokio::task::spawn_blocking(move || {
                run_shell_command_timed(&dir, &command_str, timeout)
            })
            .await
            .map_err(|err| {
                OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
                    context: "join gate command task".to_string(),
                    source: std::io::Error::other(err.to_string()),
                })
            })?
        })
    }
}

fn run_shell_command_timed(
    workdir: &Path,
    cmd_str: &str,
    timeout: Duration,
) -> Result<GateCommandOutput, OrchestratorError> {
    let start = Instant::now();
    let mut cmd = Command::new("sh");
    cmd.arg("-c")
        .arg(cmd_str)
        .current_dir(workdir)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    #[cfg(unix)]
    cmd.process_group(0);

    let mut child = cmd.spawn().map_err(|source| {
        OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
            context: format!("spawn gate command `{cmd_str}`"),
            source,
        })
    })?;
    let child_pid = child.id();

    let mut stdout_pipe = child.stdout.take();
    let mut stderr_pipe = child.stderr.take();

    let stdout_thread = std::thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stdout_pipe {
            let _ = pipe.read_to_end(&mut buf);
        }
        buf
    });
    let stderr_thread = std::thread::spawn(move || {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stderr_pipe {
            let _ = pipe.read_to_end(&mut buf);
        }
        buf
    });

    let kill_tree = |child: &mut std::process::Child| {
        #[cfg(unix)]
        if let Ok(pgid) = i32::try_from(child_pid) {
            if pgid > 0 {
                unsafe {
                    kill(-pgid, 9);
                }
            }
        }
        let _ = child.kill();
        let _ = child.wait();
    };

    let deadline = start + timeout;
    let mut sleep_ms = 2u64;
    let mut timed_out = false;
    let exit_code = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status.code().unwrap_or(-1),
            Ok(None) => {
                let now = Instant::now();
                if now >= deadline {
                    kill_tree(&mut child);
                    timed_out = true;
                    break 124;
                }
                let rem = deadline.saturating_duration_since(now);
                std::thread::sleep(Duration::from_millis(sleep_ms).min(rem));
                sleep_ms = (sleep_ms * 2).min(25);
            }
            Err(source) => {
                kill_tree(&mut child);
                let _ = stdout_thread.join();
                let _ = stderr_thread.join();
                return Err(OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
                    context: format!("wait gate command `{cmd_str}`"),
                    source,
                }));
            }
        }
    };

    let stdout = stdout_thread.join().unwrap_or_default();
    let mut stderr = stderr_thread.join().unwrap_or_default();
    if timed_out {
        let msg = format!("\ngate timed out after {}s\n", timeout.as_secs());
        stderr.extend_from_slice(msg.as_bytes());
    }
    let duration_ms = start.elapsed().as_millis().min(i64::MAX as u128) as i64;
    Ok(GateCommandOutput {
        exit_code,
        stdout,
        stderr,
        duration_ms,
        timed_out,
    })
}

/// Request context for [`run_pre_review_gates`].
pub struct PreReviewGateRequest<'a> {
    pub task_id: &'a str,
    pub head_sha: &'a str,
    pub review_round: Option<i32>,
    pub actor: &'a str,
    /// Isolated review workdir (detached read-only checkout at `head_sha`) where
    /// commands run.
    pub review_workdir: &'a Path,
    /// Optional worker worktree path checked when `require_clean_worktree` is enabled.
    pub worker_worktree: Option<&'a Path>,
    /// Optional parent repository root hint for dirty check.
    pub repo_root: Option<&'a Path>,
    pub base_branch: &'a str,
    pub gates: &'a ReviewGateSection,
}

/// Executes all configured deterministic pre-review conformance gates in order,
/// persisting every gate execution as a structured `qm.evidence_artifacts` row
/// + event before returning the aggregate [`GateSuiteReport`].
pub async fn run_pre_review_gates(
    writer: &WriteStore,
    runner: &dyn GateRunner,
    req: &PreReviewGateRequest<'_>,
) -> Result<GateSuiteReport, OrchestratorError> {
    if req.gates.is_empty() {
        return Ok(GateSuiteReport {
            passed: true,
            artifacts: Vec::new(),
            failed_gates: Vec::new(),
        });
    }

    let mut report = GateSuiteReport {
        passed: true,
        artifacts: Vec::new(),
        failed_gates: Vec::new(),
    };

    // 1. Optional clean worker worktree check.
    if req.gates.require_clean_worktree {
        if let Some(wt) = req.worker_worktree.filter(|p| p.is_dir()) {
            let start = Instant::now();
            let wt_buf = wt.to_path_buf();
            let repo_buf = req.repo_root.map(Path::to_path_buf);
            let base = req.base_branch.to_string();
            let insp = tokio::task::spawn_blocking(move || {
                inspect_worktree_for_cleanup(&wt_buf, repo_buf.as_deref(), &base)
            })
            .await
            .map_err(|err| {
                OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
                    context: "join clean worktree gate check".to_string(),
                    source: std::io::Error::other(err.to_string()),
                })
            })??;
            let duration_ms = start.elapsed().as_millis().min(i64::MAX as u128) as i64;
            let (passed, detail) = match insp {
                WorktreeInspection::Preserve {
                    dirty: true,
                    detail,
                    ..
                } => (false, format!("worker worktree is dirty: {detail}")),
                _ => (
                    true,
                    "worker worktree has no uncommitted changes".to_string(),
                ),
            };
            let stdout_bytes = if passed { detail.as_bytes() } else { b"" };
            let stderr_bytes = if passed { b"" } else { detail.as_bytes() };
            let artifact = writer
                .record_evidence_artifact(&RecordEvidenceArtifactInput {
                    task_id: req.task_id.to_string(),
                    kind: EvidenceArtifactKind::ReviewGate,
                    gate_name: "clean-worktree".to_string(),
                    head_sha: req.head_sha.to_string(),
                    command: format!("git -C {} status --porcelain", wt.display()),
                    argv: vec![
                        "git".to_string(),
                        "-C".to_string(),
                        wt.to_string_lossy().to_string(),
                        "status".to_string(),
                        "--porcelain".to_string(),
                    ],
                    exit_code: if passed { 0 } else { 1 },
                    passed,
                    stdout_sha256: sha256_hex(stdout_bytes),
                    stderr_sha256: sha256_hex(stderr_bytes),
                    output_snippet: truncate_snippet(&detail, MAX_ARTIFACT_SNIPPET_BYTES),
                    duration_ms,
                    actor: req.actor.to_string(),
                    review_round: req.review_round,
                    cwd: wt.to_string_lossy().to_string(),
                    now: None,
                })
                .await?;
            if !passed {
                report.passed = false;
                report
                    .failed_gates
                    .push(format!("clean-worktree: {detail}"));
            }
            report.artifacts.push(artifact);
        }
    }

    // 2. Optional `git show --check <head_sha>` / `git diff --check` gate.
    if req.gates.git_diff_check {
        let cmd = format!("git show --check --format= {}", req.head_sha);
        let timeout = Duration::from_secs(req.gates.default_timeout_secs());
        let out = runner
            .run_command(req.review_workdir, &cmd, timeout)
            .await?;
        let passed = !out.timed_out && out.exit_code == 0;
        let combined = combine_output(&out.stdout, &out.stderr);
        let artifact = writer
            .record_evidence_artifact(&RecordEvidenceArtifactInput {
                task_id: req.task_id.to_string(),
                kind: EvidenceArtifactKind::ReviewGate,
                gate_name: "git-diff-check".to_string(),
                head_sha: req.head_sha.to_string(),
                command: cmd.clone(),
                argv: vec!["sh".to_string(), "-c".to_string(), cmd],
                exit_code: out.exit_code,
                passed,
                stdout_sha256: sha256_hex(&out.stdout),
                stderr_sha256: sha256_hex(&out.stderr),
                output_snippet: truncate_snippet(&combined, MAX_ARTIFACT_SNIPPET_BYTES),
                duration_ms: out.duration_ms,
                actor: req.actor.to_string(),
                review_round: req.review_round,
                cwd: req.review_workdir.to_string_lossy().to_string(),
                now: None,
            })
            .await?;
        if !passed {
            report.passed = false;
            report.failed_gates.push(format!(
                "git-diff-check (exit {}): {}",
                out.exit_code,
                first_line_or(&combined, "whitespace or conflict markers detected")
            ));
        }
        report.artifacts.push(artifact);
    }

    // 3. Configured command gates in order.
    for gate in &req.gates.commands {
        let cmd = gate.cmd.trim();
        if cmd.is_empty() {
            continue;
        }
        let name = if gate.name.trim().is_empty() {
            cmd.to_string()
        } else {
            gate.name.trim().to_string()
        };
        let timeout_secs = gate
            .timeout_seconds
            .unwrap_or_else(|| req.gates.default_timeout_secs())
            .max(1);
        let out = runner
            .run_command(req.review_workdir, cmd, Duration::from_secs(timeout_secs))
            .await?;
        let passed = !out.timed_out && out.exit_code == 0;
        let combined = combine_output(&out.stdout, &out.stderr);
        let artifact = writer
            .record_evidence_artifact(&RecordEvidenceArtifactInput {
                task_id: req.task_id.to_string(),
                kind: EvidenceArtifactKind::ReviewGate,
                gate_name: name.clone(),
                head_sha: req.head_sha.to_string(),
                command: cmd.to_string(),
                argv: vec!["sh".to_string(), "-c".to_string(), cmd.to_string()],
                exit_code: out.exit_code,
                passed,
                stdout_sha256: sha256_hex(&out.stdout),
                stderr_sha256: sha256_hex(&out.stderr),
                output_snippet: truncate_snippet(&combined, MAX_ARTIFACT_SNIPPET_BYTES),
                duration_ms: out.duration_ms,
                actor: req.actor.to_string(),
                review_round: req.review_round,
                cwd: req.review_workdir.to_string_lossy().to_string(),
                now: None,
            })
            .await?;
        if !passed {
            report.passed = false;
            let suffix = if out.timed_out {
                format!("timed out after {timeout_secs}s")
            } else {
                format!("exit {}", out.exit_code)
            };
            report.failed_gates.push(format!(
                "{name} ({suffix}): {}",
                first_line_or(&combined, "command failed")
            ));
        }
        report.artifacts.push(artifact);
    }

    Ok(report)
}

fn combine_output(stdout: &[u8], stderr: &[u8]) -> String {
    let out = String::from_utf8_lossy(stdout);
    let err = String::from_utf8_lossy(stderr);
    match (out.trim().is_empty(), err.trim().is_empty()) {
        (true, true) => String::new(),
        (false, true) => out.into_owned(),
        (true, false) => err.into_owned(),
        (false, false) => format!("{out}\n--- stderr ---\n{err}"),
    }
}

fn first_line_or<'a>(raw: &'a str, fallback: &'a str) -> String {
    raw.lines()
        .map(str::trim)
        .find(|l| !l.is_empty())
        .unwrap_or(fallback)
        .chars()
        .take(160)
        .collect()
}
