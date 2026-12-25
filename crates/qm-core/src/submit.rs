//! First-class typed task submissions (`quartermaster submit`) and structured
//! evidence artifacts (`qm.evidence_artifacts`) produced by deterministic
//! pre-review conformance gates.

use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::error::DomainError;
use crate::time::parse_rfc3339_utc;

/// Canonical `qm.events` kind recorded when a worker submits work for review.
pub const EVENT_TASK_SUBMITTED: &str = "task.submitted";

/// Canonical `qm.events` kinds recorded by deterministic pre-review conformance gates.
pub const EVENT_REVIEW_GATE_PASSED: &str = "review.gate_passed";
pub const EVENT_REVIEW_GATE_FAILED: &str = "review.gate_failed";

/// Maximum size in bytes stored in `qm.evidence_artifacts.output_snippet`.
pub const MAX_ARTIFACT_SNIPPET_BYTES: usize = 4096;

/// Kind of structured evidence artifact recorded in `qm.evidence_artifacts`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EvidenceArtifactKind {
    ReviewGate,
    CommandReceipt,
}

impl EvidenceArtifactKind {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::ReviewGate => "review_gate",
            Self::CommandReceipt => "command_receipt",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "review_gate" => Ok(Self::ReviewGate),
            "command_receipt" => Ok(Self::CommandReceipt),
            other => Err(DomainError::InvalidInput(format!(
                "invalid evidence artifact kind {other:?}"
            ))),
        }
    }
}

/// Validates a submission ID (`^sub-[0-9a-f]{12}$`).
pub fn is_valid_submission_id(id: &str) -> bool {
    is_prefixed_hex12(id, "sub-")
}

/// Validates an evidence artifact ID (`^art-[0-9a-f]{12}$`).
pub fn is_valid_artifact_id(id: &str) -> bool {
    is_prefixed_hex12(id, "art-")
}

fn is_prefixed_hex12(id: &str, prefix: &str) -> bool {
    let Some(hex_part) = id.strip_prefix(prefix) else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Store input for `quartermaster submit <id> --head <sha> --summary "..."`.
#[derive(Debug, Clone)]
pub struct SubmitTaskInput {
    pub task_id: String,
    pub actor: String,
    pub head_sha: String,
    pub summary: String,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Durable typed submission row stored in `qm.task_submissions`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskSubmission {
    pub submission_id: String,
    pub task_id: String,
    pub submitted_by: String,
    pub head_sha: String,
    pub summary: String,
    pub criteria_digest: String,
    pub context_digest: String,
    pub claim_fencing: i64,
    pub event_id: String,
    pub submitted_at: String,
}

/// Store input for recording one deterministic gate or command receipt artifact.
#[derive(Debug, Clone)]
pub struct RecordEvidenceArtifactInput {
    pub task_id: String,
    pub kind: EvidenceArtifactKind,
    pub gate_name: String,
    pub head_sha: String,
    pub command: String,
    pub argv: Vec<String>,
    pub exit_code: i32,
    pub passed: bool,
    pub stdout_sha256: String,
    pub stderr_sha256: String,
    pub output_snippet: String,
    pub duration_ms: i64,
    pub actor: String,
    pub review_round: Option<i32>,
    pub now: Option<SystemTime>,
}

/// Durable evidence artifact row stored in `qm.evidence_artifacts`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct EvidenceArtifact {
    pub artifact_id: String,
    pub task_id: String,
    pub kind: EvidenceArtifactKind,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub gate_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub head_sha: String,
    pub command: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub argv: Vec<String>,
    pub exit_code: i32,
    pub passed: bool,
    pub stdout_sha256: String,
    pub stderr_sha256: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub output_snippet: String,
    pub duration_ms: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub actor: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_round: Option<i32>,
    pub event_id: String,
    pub recorded_at: String,
}

/// Summary of executing the deterministic pre-review conformance gate suite.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct GateSuiteReport {
    pub passed: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub artifacts: Vec<EvidenceArtifact>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub failed_gates: Vec<String>,
}

/// Reports whether `submission` represents a fresh current-round typed
/// submission strictly after `max(latest_work_dispatch_at, latest_verdict_at)`.
pub fn has_current_round_submission(
    submission: Option<&TaskSubmission>,
    latest_work_dispatch_at: Option<SystemTime>,
    latest_verdict_at: Option<SystemTime>,
) -> bool {
    let Some(sub) = submission else {
        return false;
    };
    let cutoff = match (latest_work_dispatch_at, latest_verdict_at) {
        (Some(a), Some(b)) => Some(a.max(b)),
        (Some(a), None) => Some(a),
        (None, Some(b)) => Some(b),
        (None, None) => None,
    };
    let Some(boundary) = cutoff else {
        return true;
    };
    let Ok(sub_ts) = parse_rfc3339_utc(&sub.submitted_at) else {
        return false;
    };
    sub_ts > boundary
}

/// Truncates `raw` safely at a UTF-8 char boundary to at most `max_bytes`.
pub fn truncate_snippet(raw: &str, max_bytes: usize) -> String {
    if raw.len() <= max_bytes {
        return raw.to_string();
    }
    let mut end = max_bytes;
    while end > 0 && !raw.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}...[truncated]", &raw[..end])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn submission_id_and_artifact_id_validators() {
        assert!(is_valid_submission_id("sub-0123456789ab"));
        assert!(!is_valid_submission_id("sub-0123456789AB"));
        assert!(!is_valid_submission_id("art-0123456789ab"));
        assert!(is_valid_artifact_id("art-abcdef012345"));
        assert!(!is_valid_artifact_id("sub-abcdef012345"));
    }

    #[test]
    fn current_round_submission_respects_dispatch_and_verdict_cutoffs() {
        let dispatch_ts = parse_rfc3339_utc("2026-12-25T10:00:00Z").unwrap();
        let verdict_ts = parse_rfc3339_utc("2026-12-25T11:00:00Z").unwrap();
        let make = |ts: &str| TaskSubmission {
            submission_id: "sub-0123456789ab".to_string(),
            task_id: "t-abc123".to_string(),
            submitted_by: "claude".to_string(),
            head_sha: "a".repeat(40),
            summary: "tests pass".to_string(),
            criteria_digest: "b".repeat(64),
            context_digest: "c".repeat(64),
            claim_fencing: 1,
            event_id: "evt-0123456789ab".to_string(),
            submitted_at: ts.to_string(),
        };

        assert!(!has_current_round_submission(
            Some(&make("2026-12-25T10:30:00Z")),
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        assert!(has_current_round_submission(
            Some(&make("2026-12-25T11:00:01Z")),
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        assert!(has_current_round_submission(
            Some(&make("2026-12-25T10:00:01Z")),
            Some(dispatch_ts),
            None,
        ));
    }
}
