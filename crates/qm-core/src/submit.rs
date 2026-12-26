//! First-class typed task submissions (`quartermaster submit`) and structured
//! evidence artifacts (`qm.evidence_artifacts`) produced by deterministic
//! pre-review conformance gates.

use std::collections::{BTreeMap, HashSet};
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::close::{CriterionEvaluation, CriterionStatus};
use crate::envelope::VersionedEnvelope;
use crate::error::DomainError;
use crate::time::parse_rfc3339_utc;

/// Canonical `qm.events` kind recorded when a worker submits work for review.
pub const EVENT_TASK_SUBMITTED: &str = "task.submitted";

/// Canonical `qm.events` kinds recorded by deterministic pre-review conformance gates
/// and cryptographic command receipts.
pub const EVENT_REVIEW_GATE_PASSED: &str = "review.gate_passed";
pub const EVENT_REVIEW_GATE_FAILED: &str = "review.gate_failed";
pub const EVENT_COMMAND_RECEIPT: &str = "task.command_receipt";
pub const EVENT_EXTERNAL_DELIVERY: &str = "draft.external_delivery";
pub const EVENT_WATCH_PROBE: &str = "watch.probe_receipt";

/// Maximum size in bytes stored in `qm.evidence_artifacts.output_snippet`.
pub const MAX_ARTIFACT_SNIPPET_BYTES: usize = 4096;

/// Kind of structured evidence artifact recorded in `qm.evidence_artifacts`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EvidenceArtifactKind {
    ReviewGate,
    CommandReceipt,
    ExternalDelivery,
    WatchProbe,
}

impl EvidenceArtifactKind {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::ReviewGate => "review_gate",
            Self::CommandReceipt => "command_receipt",
            Self::ExternalDelivery => "external_delivery",
            Self::WatchProbe => "watch_probe",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "review_gate" => Ok(Self::ReviewGate),
            "command_receipt" => Ok(Self::CommandReceipt),
            "external_delivery" => Ok(Self::ExternalDelivery),
            "watch_probe" => Ok(Self::WatchProbe),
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
    pub cwd: String,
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
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub cwd: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub receipt_sha256: String,
    pub event_id: String,
    pub recorded_at: String,
}

/// Verified summary of a `qm.evidence_artifacts` row bound to a
/// `CriterionEvaluation.source` inside a close verdict or evaluation record.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct BoundEvidenceArtifact {
    pub artifact_id: String,
    pub kind: EvidenceArtifactKind,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub gate_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub head_sha: String,
    pub command: String,
    pub exit_code: i32,
    pub passed: bool,
    pub stdout_sha256: String,
    pub stderr_sha256: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub receipt_sha256: String,
    pub recorded_at: String,
}

impl From<&EvidenceArtifact> for BoundEvidenceArtifact {
    fn from(a: &EvidenceArtifact) -> Self {
        Self {
            artifact_id: a.artifact_id.clone(),
            kind: a.kind,
            gate_name: a.gate_name.clone(),
            head_sha: a.head_sha.clone(),
            command: a.command.clone(),
            exit_code: a.exit_code,
            passed: a.passed,
            stdout_sha256: a.stdout_sha256.clone(),
            stderr_sha256: a.stderr_sha256.clone(),
            receipt_sha256: a.receipt_sha256.clone(),
            recorded_at: a.recorded_at.clone(),
        }
    }
}

/// Computes the canonical versioned SHA-256 cryptographic digest for a command
/// receipt or gate evidence artifact so tampering with stored fields is detectable.
#[allow(clippy::too_many_arguments)]
pub fn compute_evidence_receipt_sha256(
    artifact_id: &str,
    task_id: &str,
    kind: EvidenceArtifactKind,
    head_sha: &str,
    command: &str,
    argv: &[String],
    exit_code: i32,
    passed: bool,
    stdout_sha256: &str,
    stderr_sha256: &str,
) -> Result<String, DomainError> {
    VersionedEnvelope::v1(json!({
        "kind": "evidence_receipt",
        "artifact_id": artifact_id,
        "task_id": task_id,
        "artifact_kind": kind.as_str(),
        "head_sha": head_sha,
        "command": command,
        "argv": argv,
        "exit_code": exit_code,
        "passed": passed,
        "stdout_sha256": stdout_sha256,
        "stderr_sha256": stderr_sha256,
    }))
    .canonical_sha256()
}

/// Verifies an [`EvidenceArtifact`]'s stored `receipt_sha256` against its
/// recomputed canonical digest. Legacy rows written prior to migration 0006
/// (empty `receipt_sha256`) return `Ok(true)`.
pub fn verify_evidence_artifact_receipt(artifact: &EvidenceArtifact) -> Result<bool, DomainError> {
    if artifact.receipt_sha256.is_empty() {
        return Ok(true);
    }
    let expected = compute_evidence_receipt_sha256(
        &artifact.artifact_id,
        &artifact.task_id,
        artifact.kind,
        &artifact.head_sha,
        &artifact.command,
        &artifact.argv,
        artifact.exit_code,
        artifact.passed,
        &artifact.stdout_sha256,
        &artifact.stderr_sha256,
    )?;
    Ok(expected == artifact.receipt_sha256)
}

/// Extracts an `art-<12 hex>` evidence artifact ID referenced by a
/// `CriterionEvaluation.source` string (supports exact `"art-..."`,
/// `"artifact:art-..."`, `"receipt:art-..."`, or embedded `art-<12 hex>` tokens).
pub fn extract_artifact_id_ref(source: &str) -> Option<String> {
    let trimmed = source.trim();
    if is_valid_artifact_id(trimmed) {
        return Some(trimmed.to_string());
    }
    for prefix in ["artifact:", "receipt:", "evidence:"] {
        if let Some(rest) = trimmed.strip_prefix(prefix) {
            let candidate = rest.trim();
            if is_valid_artifact_id(candidate) {
                return Some(candidate.to_string());
            }
        }
    }
    // Scan for an embedded `art-<12 lowercase hex>` token bounded by non-alnum chars.
    let bytes = trimmed.as_bytes();
    let mut offset = 0usize;
    while let Some(rel) = trimmed[offset..].find("art-") {
        let start = offset + rel;
        let end = start + 16;
        if end <= bytes.len() {
            let prev_ok = start == 0 || !bytes[start - 1].is_ascii_alphanumeric();
            let next_ok = end == bytes.len() || !bytes[end].is_ascii_alphanumeric();
            let candidate = &trimmed[start..end];
            if prev_ok && next_ok && is_valid_artifact_id(candidate) {
                return Some(candidate.to_string());
            }
        }
        offset = start + 4;
    }
    None
}

/// Validates every `art-<12 hex>` reference in `criteria[*].source` against
/// `artifacts` recorded for the same task:
///
/// 1. Any `art-...` reference MUST exist in `artifacts` for this task (prevents
///    hallucinated or cross-task artifact IDs).
/// 2. Its cryptographic `receipt_sha256` MUST verify cleanly.
/// 3. A `passed` criterion CANNOT cite a failing (`passed == false`) artifact.
/// 4. When `require_artifact_sources` is true, every `passed` criterion MUST
///    bind to a verified passing `art-...` artifact.
pub fn validate_criterion_artifact_bindings(
    criteria: &[CriterionEvaluation],
    artifacts: &[EvidenceArtifact],
    require_artifact_sources: bool,
) -> Result<Vec<BoundEvidenceArtifact>, DomainError> {
    let by_id: BTreeMap<&str, &EvidenceArtifact> = artifacts
        .iter()
        .map(|a| (a.artifact_id.as_str(), a))
        .collect();
    let mut bound = Vec::new();
    let mut seen = HashSet::new();

    for item in criteria {
        let art_ref = extract_artifact_id_ref(&item.source);
        match art_ref {
            Some(art_id) => {
                let Some(art) = by_id.get(art_id.as_str()) else {
                    return Err(DomainError::InvalidInput(format!(
                        "criterion {:?} source references unknown evidence artifact {art_id} (not recorded for this task)",
                        item.criterion
                    )));
                };
                if !verify_evidence_artifact_receipt(art)? {
                    return Err(DomainError::InvalidInput(format!(
                        "evidence artifact {art_id} failed cryptographic receipt integrity verification"
                    )));
                }
                if item.status == CriterionStatus::Passed && !art.passed {
                    return Err(DomainError::InvalidInput(format!(
                        "criterion {:?} (passed) cannot cite failing evidence artifact {art_id} (exit {})",
                        item.criterion, art.exit_code
                    )));
                }
                if seen.insert(art_id) {
                    bound.push(BoundEvidenceArtifact::from(*art));
                }
            }
            None if require_artifact_sources && item.status == CriterionStatus::Passed => {
                return Err(DomainError::InvalidInput(format!(
                    "criterion {:?} (passed) requires a verified evidence artifact ID (art-...) in source when --require-receipts is enabled",
                    item.criterion
                )));
            }
            None => {}
        }
    }

    Ok(bound)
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

    #[test]
    fn command_receipt_sha256_and_criterion_source_binding_validation() {
        let receipt_hash = compute_evidence_receipt_sha256(
            "art-0123456789ab",
            "t-abc123",
            EvidenceArtifactKind::CommandReceipt,
            &"a".repeat(40),
            "cargo test",
            &["cargo".to_string(), "test".to_string()],
            0,
            true,
            &"1".repeat(64),
            &"2".repeat(64),
        )
        .unwrap();
        assert_eq!(receipt_hash.len(), 64);

        let passing = EvidenceArtifact {
            artifact_id: "art-0123456789ab".to_string(),
            task_id: "t-abc123".to_string(),
            kind: EvidenceArtifactKind::CommandReceipt,
            gate_name: String::new(),
            head_sha: "a".repeat(40),
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 0,
            passed: true,
            stdout_sha256: "1".repeat(64),
            stderr_sha256: "2".repeat(64),
            output_snippet: "ok".to_string(),
            duration_ms: 100,
            actor: "claude".to_string(),
            review_round: None,
            cwd: "/tmp/wt".to_string(),
            receipt_sha256: receipt_hash,
            event_id: "evt-0123456789ab".to_string(),
            recorded_at: "2026-12-25T10:00:00Z".to_string(),
        };
        assert!(verify_evidence_artifact_receipt(&passing).unwrap());

        // Tampering with exit_code invalidates cryptographic receipt verification.
        let mut tampered = passing.clone();
        tampered.exit_code = 1;
        assert!(!verify_evidence_artifact_receipt(&tampered).unwrap());

        // Extract artifact IDs from bare, prefixed, and embedded sources.
        assert_eq!(
            extract_artifact_id_ref("art-0123456789ab").as_deref(),
            Some("art-0123456789ab")
        );
        assert_eq!(
            extract_artifact_id_ref("receipt:art-0123456789ab").as_deref(),
            Some("art-0123456789ab")
        );
        assert_eq!(
            extract_artifact_id_ref("cargo test (art-0123456789ab)").as_deref(),
            Some("art-0123456789ab")
        );
        assert_eq!(
            extract_artifact_id_ref("https://github.com/o/r/pull/1"),
            None
        );

        let eval_ok = vec![CriterionEvaluation {
            criterion: "tests pass".to_string(),
            status: CriterionStatus::Passed,
            evidence: "cargo test exited 0".to_string(),
            source: "receipt:art-0123456789ab".to_string(),
            blocked_by: String::new(),
        }];
        let bound =
            validate_criterion_artifact_bindings(&eval_ok, std::slice::from_ref(&passing), true)
                .unwrap();
        assert_eq!(bound.len(), 1);
        assert_eq!(bound[0].artifact_id, "art-0123456789ab");

        // Unknown artifact ID is rejected even without --require-receipts.
        let eval_unknown = vec![CriterionEvaluation {
            criterion: "tests pass".to_string(),
            status: CriterionStatus::Passed,
            evidence: "hallucinated".to_string(),
            source: "art-deadbeef0000".to_string(),
            blocked_by: String::new(),
        }];
        assert!(validate_criterion_artifact_bindings(
            &eval_unknown,
            std::slice::from_ref(&passing),
            false
        )
        .is_err());

        // Failing artifact cannot be cited for a Passed criterion, but CAN be cited for Failed.
        let mut failing = passing.clone();
        failing.artifact_id = "art-fedcba987654".to_string();
        failing.exit_code = 1;
        failing.passed = false;
        failing.receipt_sha256 = compute_evidence_receipt_sha256(
            &failing.artifact_id,
            &failing.task_id,
            failing.kind,
            &failing.head_sha,
            &failing.command,
            &failing.argv,
            failing.exit_code,
            failing.passed,
            &failing.stdout_sha256,
            &failing.stderr_sha256,
        )
        .unwrap();
        let eval_cite_fail_as_pass = vec![CriterionEvaluation {
            criterion: "tests pass".to_string(),
            status: CriterionStatus::Passed,
            evidence: "claimed pass".to_string(),
            source: "art-fedcba987654".to_string(),
            blocked_by: String::new(),
        }];
        assert!(validate_criterion_artifact_bindings(
            &eval_cite_fail_as_pass,
            std::slice::from_ref(&failing),
            false
        )
        .is_err());

        let eval_cite_fail_as_fail = vec![CriterionEvaluation {
            criterion: "tests pass".to_string(),
            status: CriterionStatus::Failed,
            evidence: "exited 1".to_string(),
            source: "art-fedcba987654".to_string(),
            blocked_by: String::new(),
        }];
        let bound_fail = validate_criterion_artifact_bindings(
            &eval_cite_fail_as_fail,
            std::slice::from_ref(&failing),
            false,
        )
        .unwrap();
        assert_eq!(bound_fail.len(), 1);
        assert!(!bound_fail[0].passed);

        // Require-receipts mode rejects plain prose source on Passed criteria.
        let eval_prose = vec![CriterionEvaluation {
            criterion: "tests pass".to_string(),
            status: CriterionStatus::Passed,
            evidence: "ran it".to_string(),
            source: "terminal".to_string(),
            blocked_by: String::new(),
        }];
        assert!(validate_criterion_artifact_bindings(
            &eval_prose,
            std::slice::from_ref(&passing),
            true
        )
        .is_err());
    }
}
