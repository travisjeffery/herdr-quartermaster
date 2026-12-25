//! Cryptographic command receipt execution (`quartermaster exec --receipt`, T3.1).
//!
//! Executes an exact `argv` vector directly (no shell interpolation), captures
//! stdout/stderr bytes and SHA-256 digests, resolves the current git `HEAD`
//! commit SHA, and records a tamper-evident [`EvidenceArtifact`] row in
//! `qm.evidence_artifacts` (`kind = command_receipt`) with a canonical
//! `receipt_sha256` digest so `CriterionEvaluation.source` can bind to it.

use std::io::Read;
#[cfg(unix)]
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use qm_herdr::run_git_with_timeout;
use qm_store::{
    sha256_hex, truncate_snippet, DomainError, EvidenceArtifact, EvidenceArtifactKind,
    RecordEvidenceArtifactInput, WriteStore, MAX_ARTIFACT_SNIPPET_BYTES,
};
use serde::Serialize;

use crate::dispatch::OrchestratorError;

/// Default timeout for `quartermaster exec` when `--timeout` is omitted (10m).
pub const DEFAULT_EXEC_TIMEOUT: Duration = Duration::from_secs(600);

#[cfg(unix)]
extern "C" {
    fn kill(pid: i32, sig: i32) -> i32;
}

/// Request parameters for [`execute_command_with_receipt`].
#[derive(Debug, Clone)]
pub struct ExecReceiptRequest {
    pub task_id: Option<String>,
    pub argv: Vec<String>,
    pub cwd: PathBuf,
    pub head_sha: Option<String>,
    pub gate_name: String,
    pub actor: String,
    pub timeout: Duration,
    pub record_receipt: bool,
}

/// Structured result returned by [`execute_command_with_receipt`].
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ExecReceiptOutput {
    pub command: String,
    pub argv: Vec<String>,
    pub cwd: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub head_sha: String,
    pub exit_code: i32,
    pub passed: bool,
    pub duration_ms: i64,
    pub timed_out: bool,
    pub stdout_sha256: String,
    pub stderr_sha256: String,
    #[serde(skip_serializing)]
    pub stdout: Vec<u8>,
    #[serde(skip_serializing)]
    pub stderr: Vec<u8>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub artifact: Option<EvidenceArtifact>,
}

/// Executes `req.argv` inside `req.cwd`, computes cryptographic stdout/stderr
/// SHA-256 digests and git HEAD, and optionally persists a command receipt in
/// `qm.evidence_artifacts`.
pub async fn execute_command_with_receipt(
    writer: Option<&WriteStore>,
    req: &ExecReceiptRequest,
) -> Result<ExecReceiptOutput, OrchestratorError> {
    if req.argv.is_empty() || req.argv[0].trim().is_empty() {
        return Err(
            DomainError::InvalidInput("exec requires a command after `--`".to_string()).into(),
        );
    }
    if req.record_receipt {
        if writer.is_none() {
            return Err(DomainError::InvalidInput(
                "recording a command receipt requires a writable store connection".to_string(),
            )
            .into());
        }
        if req
            .task_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .is_none()
        {
            return Err(DomainError::InvalidInput(
                "exec --receipt requires --task <id> (or $QUARTERMASTER_TASK)".to_string(),
            )
            .into());
        }
    }

    let cwd = req.cwd.clone();
    let argv = req.argv.clone();
    let timeout = req.timeout.max(Duration::from_secs(1));
    let explicit_head = req.head_sha.clone();

    let exec_res = tokio::task::spawn_blocking(move || {
        let head_sha = resolve_head_sha(&cwd, explicit_head.as_deref());
        let raw = run_argv_timed(&cwd, &argv, timeout)?;
        Ok::<_, OrchestratorError>((head_sha, raw))
    })
    .await
    .map_err(|err| {
        OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
            context: "join exec command task".to_string(),
            source: std::io::Error::other(err.to_string()),
        })
    })??;

    let (head_sha, raw) = exec_res;
    let passed = !raw.timed_out && raw.exit_code == 0;
    let stdout_sha256 = sha256_hex(&raw.stdout);
    let stderr_sha256 = sha256_hex(&raw.stderr);
    let command = format_argv_command(&req.argv);
    let cwd_str = req.cwd.to_string_lossy().to_string();

    let artifact = if req.record_receipt {
        let w = writer.expect("checked above");
        let tid = req.task_id.as_deref().expect("checked above");
        let combined = combine_output(&raw.stdout, &raw.stderr);
        let art = w
            .record_evidence_artifact(&RecordEvidenceArtifactInput {
                task_id: tid.to_string(),
                kind: EvidenceArtifactKind::CommandReceipt,
                gate_name: req.gate_name.clone(),
                head_sha: head_sha.clone(),
                command: command.clone(),
                argv: req.argv.clone(),
                exit_code: raw.exit_code,
                passed,
                stdout_sha256: stdout_sha256.clone(),
                stderr_sha256: stderr_sha256.clone(),
                output_snippet: truncate_snippet(&combined, MAX_ARTIFACT_SNIPPET_BYTES),
                duration_ms: raw.duration_ms,
                actor: req.actor.clone(),
                review_round: None,
                cwd: cwd_str.clone(),
                now: None,
            })
            .await?;
        Some(art)
    } else {
        None
    };

    Ok(ExecReceiptOutput {
        command,
        argv: req.argv.clone(),
        cwd: cwd_str,
        head_sha,
        exit_code: raw.exit_code,
        passed,
        duration_ms: raw.duration_ms,
        timed_out: raw.timed_out,
        stdout_sha256,
        stderr_sha256,
        stdout: raw.stdout,
        stderr: raw.stderr,
        artifact,
    })
}

struct RawExecResult {
    exit_code: i32,
    stdout: Vec<u8>,
    stderr: Vec<u8>,
    duration_ms: i64,
    timed_out: bool,
}

fn run_argv_timed(
    workdir: &Path,
    argv: &[String],
    timeout: Duration,
) -> Result<RawExecResult, OrchestratorError> {
    let start = Instant::now();
    let mut cmd = Command::new(&argv[0]);
    if argv.len() > 1 {
        cmd.args(&argv[1..]);
    }
    cmd.current_dir(workdir)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    #[cfg(unix)]
    cmd.process_group(0);

    let mut child = cmd.spawn().map_err(|source| {
        OrchestratorError::Herdr(qm_herdr::HerdrError::Io {
            context: format!("spawn `{}`", argv[0]),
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
                    context: format!("wait `{}`", argv[0]),
                    source,
                }));
            }
        }
    };

    let stdout = stdout_thread.join().unwrap_or_default();
    let mut stderr = stderr_thread.join().unwrap_or_default();
    if timed_out {
        let msg = format!("\ncommand timed out after {}s\n", timeout.as_secs());
        stderr.extend_from_slice(msg.as_bytes());
    }
    let duration_ms = start.elapsed().as_millis().min(i64::MAX as u128) as i64;
    Ok(RawExecResult {
        exit_code,
        stdout,
        stderr,
        duration_ms,
        timed_out,
    })
}

fn resolve_head_sha(cwd: &Path, explicit: Option<&str>) -> String {
    if let Some(sha) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return sha.to_ascii_lowercase();
    }
    run_git_with_timeout(
        cwd,
        &["rev-parse", "--verify", "HEAD^{commit}"],
        Duration::from_secs(5),
    )
    .ok()
    .map(|s| s.trim().to_ascii_lowercase())
    .filter(|s| s.len() == 40)
    .unwrap_or_default()
}

fn format_argv_command(argv: &[String]) -> String {
    argv.iter()
        .map(|arg| {
            if arg.is_empty()
                || arg
                    .bytes()
                    .any(|b| b.is_ascii_whitespace() || matches!(b, b'\'' | b'"' | b'\\'))
            {
                format!("'{}'", arg.replace('\'', "'\\''"))
            } else {
                arg.clone()
            }
        })
        .collect::<Vec<_>>()
        .join(" ")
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
