use std::collections::{BTreeMap, HashSet};
use std::fmt::Write as _;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::envelope::VersionedEnvelope;
use crate::error::DomainError;
use crate::models::{CloseVerdict, TaskNote};
use crate::state::TaskStatus;
use crate::submit::BoundEvidenceArtifact;

/// Derived criterion evaluated when a task has no explicit `acceptance_criteria`.
pub const DERIVED_GOAL_CRITERION: &str = "the task's goal, as its description states it, is met";

pub const VERDICT_KIND_VERIFIED: &str = "verified";
pub const VERDICT_KIND_ATTESTED: &str = "attested";
pub const VERDICT_KIND_OPERATOR: &str = "operator";
pub const VERDICT_KIND_LEGACY_IMPORT: &str = "legacy_import";

pub const VALID_VERDICT_KINDS: &[&str] = &[
    VERDICT_KIND_VERIFIED,
    VERDICT_KIND_ATTESTED,
    VERDICT_KIND_OPERATOR,
    VERDICT_KIND_LEGACY_IMPORT,
];

/// Environment variable marking a caller as a worker on a task.
pub const QM_WORKER_TASK_ENV: &str = "QUARTERMASTER_TASK";

/// Canonical `qm.events` kinds written by the Phase 3 close/verification flow.
pub const EVENT_TASK_CLOSED: &str = "task.closed";
pub const EVENT_VERIFY_FAILED: &str = "task.verify_failed";
pub const EVENT_VERIFY_UNVERIFIABLE: &str = "task.verify_unverifiable";
pub const EVENT_VERIFY_WEAK: &str = "task.verify_weak";

/// Upper bound on structured evaluation or attestation JSON payloads (256 KiB).
pub const MAX_CLOSE_INPUT_BYTES: usize = 256 * 1024;

/// Prefix shared by system-generated verification notes so evidence-pointer
/// scanning ignores verification output and avoids self-invalidating hand-offs.
pub const VERIFY_NOTE_PREFIX: &str = "VERIFY:";

/// Enumerated criteria for a task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CriteriaSet {
    pub criteria: Vec<String>,
    pub derived: bool,
}

/// Evidence pointers extracted from non-verification task notes.
///
/// Any change to these pointers (or to the task's criteria) alters the
/// evaluation context digest and voids a pending attestation hand-off.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct EvidencePointers {
    pub pr_urls: Vec<String>,
    pub run_urls: Vec<String>,
    pub ran_lines: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub artifact_ids: Vec<String>,
}

/// Per-criterion evaluation status.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CriterionStatus {
    Passed,
    Failed,
    Blocked,
}

/// Structured evaluation result for one criterion.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct CriterionEvaluation {
    pub criterion: String,
    pub status: CriterionStatus,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub evidence: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub source: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub blocked_by: String,
}

/// Caller-supplied weak-criteria assessment for a task's criteria set.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct WeakCriteriaInput {
    pub why: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub suggest: Vec<String>,
}

/// Structured evaluation input accepted by `close --eval <file|->`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct EvaluationInput {
    pub criteria: Vec<CriterionEvaluation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub weak: Option<WeakCriteriaInput>,
}

/// Blank per-criterion entry emitted by `prime --verify` for a verifying
/// session to fill in and pass directly to `close --eval`.
///
/// Field names match [`CriterionEvaluation`] 1:1 so filling `status`
/// (`"passed"`, `"failed"`, or `"blocked"`) plus `evidence`/`source` (or
/// `blocked_by`) yields a valid [`EvaluationInput`] JSON payload.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CriterionSkeleton {
    pub criterion: String,
    pub status: String,
    pub evidence: String,
    pub source: String,
    pub blocked_by: String,
}

/// Machine-readable evaluation skeleton emitted by `prime --verify`.
///
/// Contains every enumerated criterion from [`enumerate_criteria`] exactly once,
/// with blank `status`, `evidence`, `source`, and `blocked_by` fields for the
/// verifier to populate before submitting to `close --eval`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct EvaluationSkeleton {
    pub criteria: Vec<CriterionSkeleton>,
}

/// Builds the 1:1 evaluation skeleton for a task's enumerated criteria set.
pub fn build_evaluation_skeleton(criteria: &CriteriaSet) -> EvaluationSkeleton {
    EvaluationSkeleton {
        criteria: criteria
            .criteria
            .iter()
            .map(|c| CriterionSkeleton {
                criterion: c.clone(),
                status: String::new(),
                evidence: String::new(),
                source: String::new(),
                blocked_by: String::new(),
            })
            .collect(),
    }
}

/// One criterion that passed on observed evidence.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PassedCriterion {
    pub criterion: String,
    pub evidence: String,
    pub source: String,
}

/// One criterion contradicted by observed evidence.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct FailedCriterion {
    pub criterion: String,
    pub evidence: String,
    pub source: String,
}

/// One criterion that could not be checked, with the reason it was blocked.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct BlockedCriterion {
    pub criterion: String,
    pub blocked_by: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub evidence: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub source: String,
}

/// One criterion supplied in `close --attest <file|->`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct AttestedCriterionInput {
    pub criterion: String,
    pub evidence: String,
    pub source: String,
}

/// Structured attestation JSON payload accepted by `close --attest <file|->`:
/// `{"criteria":[{"criterion":"<exact text>","evidence":"...","source":"..."}]}`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct AttestationInput {
    pub criteria: Vec<AttestedCriterionInput>,
}

/// Validated attested criterion stored on an `attested` close verdict.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct AttestedCriterion {
    pub criterion: String,
    pub evidence: String,
    pub source: String,
}

/// Outcome of evaluating a task's criteria (before considering close persistence).
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum EvaluationOutcome {
    Passed,
    Failed,
    Unverifiable,
    Weak,
}

/// Validated per-criterion evaluation ready to persist as a closing verdict or event.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ValidatedEvaluation {
    pub outcome: EvaluationOutcome,
    pub derived: bool,
    pub criteria: Vec<CriterionEvaluation>,
    pub passed: Vec<PassedCriterion>,
    pub failed: Vec<FailedCriterion>,
    pub blocked: Vec<BlockedCriterion>,
    pub weak: Option<WeakCriteriaInput>,
}

/// Durable payload recorded in `qm.events` for non-closing evaluations
/// (`task.verify_failed`, `task.verify_unverifiable`, `task.verify_weak`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct EvaluationRecord {
    pub outcome: EvaluationOutcome,
    pub derived: bool,
    pub criteria_digest: String,
    pub context_digest: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub criteria: Vec<CriterionEvaluation>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub passed_criteria: Vec<PassedCriterion>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub failed_criteria: Vec<FailedCriterion>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub blocked_criteria: Vec<BlockedCriterion>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub weak: Option<WeakCriteriaInput>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
    #[serde(default)]
    pub awaiting_attestation: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub blocked_by_failure_event_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub bound_artifacts: Vec<BoundEvidenceArtifact>,
}

/// One historical evaluation event attached to a task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskEvaluationEntry {
    pub seq: i64,
    pub event_id: String,
    pub kind: String,
    pub actor: String,
    pub created_at: String,
    pub record: EvaluationRecord,
}

/// Active unverifiable hand-off waiting for attestation on a task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PendingAttestation {
    pub event_id: String,
    pub recorded_at: String,
    pub context_digest: String,
    pub passed_criteria: Vec<PassedCriterion>,
    pub blocked_criteria: Vec<BlockedCriterion>,
}

/// Complete read-only view of a task's criteria, close verdicts, and evaluation history.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskVerificationState {
    pub task_id: String,
    pub status: TaskStatus,
    pub criteria: CriteriaSet,
    pub context_digest: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub close_verdict: Option<CloseVerdict>,
    pub verdicts: Vec<CloseVerdict>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub latest_evaluation: Option<TaskEvaluationEntry>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pending_attestation: Option<PendingAttestation>,
    pub evaluation_history: Vec<TaskEvaluationEntry>,
}

/// Outcome returned by any close flow method on `WriteStore`.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CloseOutcome {
    Verified,
    Attested,
    Operator,
    Failed,
    Unverifiable,
    Weak,
}

impl CloseOutcome {
    pub fn is_closed(self) -> bool {
        matches!(self, Self::Verified | Self::Attested | Self::Operator)
    }
}

/// Structured result returned by `evaluate_close`, `record_weak_criteria`,
/// `attest_close`, and `close_by_operator`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CloseResult {
    pub task_id: String,
    pub closed: bool,
    pub outcome: CloseOutcome,
    pub status: TaskStatus,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub verdict: Option<CloseVerdict>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub evaluation: Option<EvaluationRecord>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pending_attestation: Option<PendingAttestation>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub event_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub note_seq: Option<i32>,
    /// Dependent tasks newly unblocked by closing this task (computed via `TaskDag`).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub unblocked_task_ids: Vec<String>,
    /// Open child tasks still active under this task when closed.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub open_child_ids: Vec<String>,
}

/// Store input for running a deterministic verification evaluation close attempt.
#[derive(Debug, Clone)]
pub struct EvaluateCloseInput {
    pub task_id: String,
    pub actor: String,
    pub reason: String,
    pub evaluation: EvaluationInput,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Store input for standalone weak-criteria recording (without full per-criterion results).
#[derive(Debug, Clone)]
pub struct WeakCriteriaCloseInput {
    pub task_id: String,
    pub actor: String,
    pub reason: String,
    pub weak: WeakCriteriaInput,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Store input for an attested close against a recorded unverifiable evaluation.
#[derive(Debug, Clone)]
pub struct AttestCloseInput {
    pub task_id: String,
    pub actor: String,
    pub reason: String,
    pub attestation: AttestationInput,
    /// Value of `QUARTERMASTER_TASK` in the caller's environment, if set.
    /// Any non-empty value refuses attestation (a worker environment cannot
    /// attest a close).
    pub caller_worker_task: Option<String>,
    /// Value of `QM_SESSION_TOKEN` in the caller's environment, if set.
    /// Any `worker` or `reviewer` session token refuses attestation even when
    /// `QUARTERMASTER_TASK` is unset.
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Store input for a direct operator close (`kind = "operator"`).
#[derive(Debug, Clone)]
pub struct OperatorCloseInput {
    pub task_id: String,
    pub actor: String,
    pub reason: String,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Enumerates a task's acceptance criteria from its `acceptance_criteria` text.
///
/// Enumeration rules (exact criterion text is preserved for verification and
/// attestation matching):
/// 1. Split `acceptance_criteria` on `\n`, trimming `\r` and outer whitespace.
/// 2. Skip empty lines and bare list markers with no criterion text.
/// 3. Strip at most one leading list prefix from each non-empty line:
///    - Markdown checkboxes: `- [ ] `, `- [x] `, `- [X] `, `* [ ] `, `* [x] `, `* [X] `
///    - Unordered bullets: `- `, `* `, `• `
///    - Ordered markers: 1–3 ASCII digits followed by `. ` or `) ` (e.g. `1. `, `2) `)
///
///    Outer whitespace after stripping the marker is trimmed; interior text is
///    preserved verbatim.
/// 4. Deduplicate exact duplicate lines while preserving first-seen order so
///    every enumerated criterion can be accounted for exactly once.
/// 5. If no explicit criteria remain, return a single derived criterion:
///    [`DERIVED_GOAL_CRITERION`] with `derived = true`.
pub fn enumerate_criteria(acceptance_criteria: &str) -> CriteriaSet {
    let mut out: Vec<String> = Vec::new();
    let mut seen: HashSet<String> = HashSet::new();

    for raw_line in acceptance_criteria.lines() {
        let trimmed = raw_line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let item = strip_list_prefix(trimmed).trim();
        if item.is_empty() {
            continue;
        }
        if seen.insert(item.to_string()) {
            out.push(item.to_string());
        }
    }

    if out.is_empty() {
        CriteriaSet {
            criteria: vec![DERIVED_GOAL_CRITERION.to_string()],
            derived: true,
        }
    } else {
        CriteriaSet {
            criteria: out,
            derived: false,
        }
    }
}

fn strip_list_prefix(line: &str) -> &str {
    // Bare checkbox / bullet lines with nothing after them yield "".
    if matches!(
        line,
        "-" | "*" | "•" | "- [ ]" | "- [x]" | "- [X]" | "* [ ]" | "* [x]" | "* [X]"
    ) {
        return "";
    }
    for prefix in [
        "- [ ] ", "- [x] ", "- [X] ", "* [ ] ", "* [x] ", "* [X] ", "- ", "* ", "• ",
    ] {
        if let Some(rest) = line.strip_prefix(prefix) {
            return rest;
        }
    }
    let bytes = line.as_bytes();
    let mut digits = 0usize;
    while digits < bytes.len() && digits < 3 && bytes[digits].is_ascii_digit() {
        digits += 1;
    }
    if digits > 0
        && digits + 1 < bytes.len()
        && matches!(bytes[digits], b'.' | b')')
        && bytes[digits + 1] == b' '
    {
        return &line[digits + 2..];
    }
    line
}

/// Extracts deterministic evidence pointers (GitHub PR URLs, GitHub Actions run
/// URLs, and `RAN:` lines) from task notes, ignoring system `VERIFY:` notes.
///
/// Expects notes in deterministic chronological (`seq ASC`) order.
pub fn extract_evidence_pointers(notes: &[TaskNote]) -> EvidencePointers {
    let mut pr_urls = Vec::new();
    let mut pr_seen = HashSet::new();
    let mut run_urls = Vec::new();
    let mut run_seen = HashSet::new();
    let mut ran_lines = Vec::new();

    for note in notes {
        if note.body.trim_start().starts_with(VERIFY_NOTE_PREFIX) {
            continue;
        }
        for url in scan_github_urls(&note.body, "/pull/") {
            if pr_seen.insert(url.clone()) {
                pr_urls.push(url);
            }
        }
        for url in scan_github_urls(&note.body, "/actions/runs/") {
            if run_seen.insert(url.clone()) {
                run_urls.push(url);
            }
        }
        for line in note.body.lines() {
            let trimmed = line.trim();
            if trimmed.starts_with("RAN:") {
                ran_lines.push(trimmed.to_string());
            }
        }
    }

    EvidencePointers {
        pr_urls,
        run_urls,
        ran_lines,
        artifact_ids: Vec::new(),
    }
}

fn scan_github_urls(text: &str, marker: &str) -> Vec<String> {
    const PREFIX: &str = "https://github.com/";
    let mut out = Vec::new();
    let mut offset = 0usize;

    while let Some(rel) = text[offset..].find(PREFIX) {
        let start = offset + rel;
        let rest = &text[start + PREFIX.len()..];
        if let Some(len) = match_owner_repo_numeric_tail(rest, marker) {
            let end = start + PREFIX.len() + len;
            out.push(text[start..end].to_string());
            offset = end;
        } else {
            offset = start + PREFIX.len();
        }
    }
    out
}

fn match_owner_repo_numeric_tail(rest: &str, marker: &str) -> Option<usize> {
    let bytes = rest.as_bytes();
    let mut i = 0usize;
    let owner_start = i;
    while i < bytes.len() && is_github_slug_byte(bytes[i]) {
        i += 1;
    }
    if i == owner_start || i >= bytes.len() || bytes[i] != b'/' {
        return None;
    }
    i += 1;
    let repo_start = i;
    while i < bytes.len() && is_github_slug_byte(bytes[i]) {
        i += 1;
    }
    if i == repo_start || !rest[i..].starts_with(marker) {
        return None;
    }
    i += marker.len();
    let num_start = i;
    while i < bytes.len() && bytes[i].is_ascii_digit() {
        i += 1;
    }
    if i == num_start {
        return None;
    }
    Some(i)
}

fn is_github_slug_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'_' | b'.' | b'-')
}

/// Computes a versioned canonical SHA-256 digest of a task's enumerated criteria.
pub fn criteria_digest(criteria: &CriteriaSet) -> Result<String, DomainError> {
    VersionedEnvelope::v1(json!({
        "kind": "criteria",
        "derived": criteria.derived,
        "criteria": criteria.criteria,
    }))
    .canonical_sha256()
}

/// Computes a versioned canonical SHA-256 digest binding an unverifiable
/// evaluation to the task's current criteria and evidence pointers (and to
/// title + description when the single derived goal criterion is used).
pub fn evaluation_context_digest(
    title: &str,
    description: &str,
    criteria: &CriteriaSet,
    pointers: &EvidencePointers,
) -> Result<String, DomainError> {
    let mut payload = if criteria.derived {
        json!({
            "kind": "evaluation_context",
            "derived": true,
            "criteria": criteria.criteria,
            "title": title,
            "description": description,
            "pr_urls": pointers.pr_urls,
            "run_urls": pointers.run_urls,
            "ran_lines": pointers.ran_lines,
        })
    } else {
        json!({
            "kind": "evaluation_context",
            "derived": false,
            "criteria": criteria.criteria,
            "pr_urls": pointers.pr_urls,
            "run_urls": pointers.run_urls,
            "ran_lines": pointers.ran_lines,
        })
    };
    if !pointers.artifact_ids.is_empty() {
        payload["artifact_ids"] = json!(pointers.artifact_ids);
    }
    VersionedEnvelope::v1(payload).canonical_sha256()
}

/// Parses a structured evaluation JSON document strictly (rejecting unknown fields).
pub fn parse_evaluation_json(raw: &str) -> Result<EvaluationInput, DomainError> {
    if raw.len() > MAX_CLOSE_INPUT_BYTES {
        return Err(DomainError::InvalidInput(format!(
            "evaluation input is {} bytes, over the {MAX_CLOSE_INPUT_BYTES}-byte limit",
            raw.len()
        )));
    }
    serde_json::from_str(raw)
        .map_err(|err| DomainError::InvalidInput(format!("invalid evaluation JSON: {err}")))
}

/// Parses a structured attestation JSON document strictly (rejecting unknown fields).
pub fn parse_attestation_json(raw: &str) -> Result<AttestationInput, DomainError> {
    if raw.len() > MAX_CLOSE_INPUT_BYTES {
        return Err(DomainError::InvalidInput(format!(
            "attestation input is {} bytes, over the {MAX_CLOSE_INPUT_BYTES}-byte limit",
            raw.len()
        )));
    }
    serde_json::from_str(raw).map_err(|err| {
        DomainError::InvalidInput(format!(
            "invalid attestation JSON (expected {{\"criteria\":[{{\"criterion\",\"evidence\",\"source\"}}]}}): {err}"
        ))
    })
}

/// Validates a weak-criteria assessment against the task's enumerated criteria.
pub fn validate_weak_criteria(
    criteria_set: &CriteriaSet,
    weak: &WeakCriteriaInput,
) -> Result<WeakCriteriaInput, DomainError> {
    if criteria_set.derived {
        return Err(DomainError::InvalidInput(
            "cannot mark derived goal criterion as weak: task has no explicit acceptance criteria"
                .to_string(),
        ));
    }
    let why = weak.why.trim();
    if why.is_empty() {
        return Err(DomainError::InvalidInput(
            "weak criteria explanation (`why`) is required".to_string(),
        ));
    }
    let mut suggest = Vec::with_capacity(weak.suggest.len());
    for item in &weak.suggest {
        let trimmed = item.trim();
        if trimmed.is_empty() {
            return Err(DomainError::InvalidInput(
                "suggested criteria entries must be non-empty".to_string(),
            ));
        }
        suggest.push(trimmed.to_string());
    }
    Ok(WeakCriteriaInput {
        why: why.to_string(),
        suggest,
    })
}

/// Deterministically validates per-criterion evaluation input against the task's
/// enumerated criteria and computes the #518 outcome precedence:
///
/// 1. Any `failed` criterion -> [`EvaluationOutcome::Failed`] (beats `weak` and `blocked`).
/// 2. Else if `weak` is present -> [`EvaluationOutcome::Weak`] (beats `unverifiable` and `passed`).
/// 3. Else if any `blocked` criterion -> [`EvaluationOutcome::Unverifiable`] (passed criteria credited).
/// 4. Else (every criterion `passed`) -> [`EvaluationOutcome::Passed`].
pub fn evaluate_criteria(
    criteria_set: &CriteriaSet,
    input: &EvaluationInput,
) -> Result<ValidatedEvaluation, DomainError> {
    if input.criteria.is_empty() {
        return Err(DomainError::InvalidInput(
            "evaluation must include per-criterion results".to_string(),
        ));
    }

    let validated_weak = match &input.weak {
        Some(w) => Some(validate_weak_criteria(criteria_set, w)?),
        None => None,
    };

    let expected_index: BTreeMap<&str, usize> = criteria_set
        .criteria
        .iter()
        .enumerate()
        .map(|(i, c)| (c.as_str(), i))
        .collect();

    let mut ordered: Vec<Option<CriterionEvaluation>> = vec![None; criteria_set.criteria.len()];

    for item in &input.criteria {
        if item.criterion.is_empty() {
            return Err(DomainError::InvalidInput(
                "evaluation contains a criterion with empty text".to_string(),
            ));
        }
        let Some(&idx) = expected_index.get(item.criterion.as_str()) else {
            return Err(DomainError::InvalidInput(format!(
                "evaluation names {:?}, which is not one of the task's acceptance criteria (exact text match required)",
                item.criterion
            )));
        };
        if ordered[idx].is_some() {
            return Err(DomainError::InvalidInput(format!(
                "evaluation names criterion {:?} more than once",
                item.criterion
            )));
        }

        let evidence = item.evidence.trim().to_string();
        let source = item.source.trim().to_string();
        let blocked_by = item.blocked_by.trim().to_string();

        match item.status {
            CriterionStatus::Passed | CriterionStatus::Failed => {
                if evidence.is_empty() || source.is_empty() {
                    return Err(DomainError::InvalidInput(format!(
                        "criterion {:?} ({:?}) requires non-empty evidence and source",
                        item.criterion, item.status
                    )));
                }
                if !blocked_by.is_empty() {
                    return Err(DomainError::InvalidInput(format!(
                        "criterion {:?} ({:?}) must not set blocked_by",
                        item.criterion, item.status
                    )));
                }
            }
            CriterionStatus::Blocked => {
                if blocked_by.is_empty() {
                    return Err(DomainError::InvalidInput(format!(
                        "blocked criterion {:?} requires non-empty blocked_by",
                        item.criterion
                    )));
                }
            }
        }

        ordered[idx] = Some(CriterionEvaluation {
            criterion: item.criterion.clone(),
            status: item.status,
            evidence,
            source,
            blocked_by,
        });
    }

    let mut missing = Vec::new();
    let mut criteria = Vec::with_capacity(criteria_set.criteria.len());
    for (idx, slot) in ordered.into_iter().enumerate() {
        match slot {
            Some(ev) => criteria.push(ev),
            None => missing.push(format!("{:?}", criteria_set.criteria[idx])),
        }
    }
    if !missing.is_empty() {
        return Err(DomainError::InvalidInput(format!(
            "evaluation is missing task criteria: {}",
            missing.join(", ")
        )));
    }

    let mut passed = Vec::new();
    let mut failed = Vec::new();
    let mut blocked = Vec::new();
    for item in &criteria {
        match item.status {
            CriterionStatus::Passed => passed.push(PassedCriterion {
                criterion: item.criterion.clone(),
                evidence: item.evidence.clone(),
                source: item.source.clone(),
            }),
            CriterionStatus::Failed => failed.push(FailedCriterion {
                criterion: item.criterion.clone(),
                evidence: item.evidence.clone(),
                source: item.source.clone(),
            }),
            CriterionStatus::Blocked => blocked.push(BlockedCriterion {
                criterion: item.criterion.clone(),
                blocked_by: item.blocked_by.clone(),
                evidence: item.evidence.clone(),
                source: item.source.clone(),
            }),
        }
    }

    let outcome = if !failed.is_empty() {
        EvaluationOutcome::Failed
    } else if validated_weak.is_some() {
        EvaluationOutcome::Weak
    } else if !blocked.is_empty() {
        EvaluationOutcome::Unverifiable
    } else {
        EvaluationOutcome::Passed
    };

    Ok(ValidatedEvaluation {
        outcome,
        derived: criteria_set.derived,
        criteria,
        passed,
        failed,
        blocked,
        weak: validated_weak,
    })
}

/// Checks the worker-context attestation fence: refuses attestation whenever the
/// caller's environment carries a non-empty `QUARTERMASTER_TASK` value.
pub fn validate_attest_caller_context(
    task_id: &str,
    worker_task_env: Option<&str>,
) -> Result<(), String> {
    if let Some(worker) = worker_task_env.map(str::trim).filter(|s| !s.is_empty()) {
        if worker == task_id {
            return Err(format!(
                "worker environment ({QM_WORKER_TASK_ENV}={worker}) cannot attest its own task close"
            ));
        }
        return Err(format!(
            "worker environment ({QM_WORKER_TASK_ENV}={worker}) cannot attest a close"
        ));
    }
    Ok(())
}

/// Validates an attestation against the exact blocked criteria from a pending
/// unverifiable evaluation, returning the attested criteria in blocked order.
pub fn validate_attestation(
    input: &AttestationInput,
    passed_criteria: &[PassedCriterion],
    blocked_criteria: &[BlockedCriterion],
) -> Result<Vec<AttestedCriterion>, DomainError> {
    if blocked_criteria.is_empty() {
        return Err(DomainError::InvalidInput(
            "unverifiable evaluation has no blocked criteria to attest".to_string(),
        ));
    }
    if input.criteria.is_empty() {
        return Err(DomainError::InvalidInput(
            "attestation must name every blocked criterion".to_string(),
        ));
    }

    let passed_set: HashSet<&str> = passed_criteria
        .iter()
        .map(|c| c.criterion.as_str())
        .collect();
    let blocked_index: BTreeMap<&str, usize> = blocked_criteria
        .iter()
        .enumerate()
        .map(|(i, c)| (c.criterion.as_str(), i))
        .collect();

    let mut ordered: Vec<Option<AttestedCriterion>> = vec![None; blocked_criteria.len()];

    for item in &input.criteria {
        if item.criterion.is_empty() {
            return Err(DomainError::InvalidInput(
                "attestation contains a criterion with empty text".to_string(),
            ));
        }
        if passed_set.contains(item.criterion.as_str()) {
            return Err(DomainError::InvalidInput(format!(
                "attestation names {:?}, which was already verified-passed and must not be re-attested",
                item.criterion
            )));
        }
        let Some(&idx) = blocked_index.get(item.criterion.as_str()) else {
            return Err(DomainError::InvalidInput(format!(
                "attestation names {:?}, which was not left blocked by the unverifiable evaluation",
                item.criterion
            )));
        };
        if ordered[idx].is_some() {
            return Err(DomainError::InvalidInput(format!(
                "attestation names criterion {:?} more than once",
                item.criterion
            )));
        }
        let evidence = item.evidence.trim().to_string();
        let source = item.source.trim().to_string();
        if evidence.is_empty() || source.is_empty() {
            return Err(DomainError::InvalidInput(format!(
                "attested criterion {:?} requires non-empty evidence and source",
                item.criterion
            )));
        }
        ordered[idx] = Some(AttestedCriterion {
            criterion: item.criterion.clone(),
            evidence,
            source,
        });
    }

    let mut missing = Vec::new();
    let mut out = Vec::with_capacity(blocked_criteria.len());
    for (idx, slot) in ordered.into_iter().enumerate() {
        match slot {
            Some(attested) => out.push(attested),
            None => missing.push(format!("{:?}", blocked_criteria[idx].criterion)),
        }
    }
    if !missing.is_empty() {
        return Err(DomainError::InvalidInput(format!(
            "attestation leaves out blocked criteria: {}",
            missing.join(", ")
        )));
    }
    Ok(out)
}

/// Formats the `VERIFY:` task note for a passing verification close.
pub fn format_verified_note(actor: &str, passed: &[PassedCriterion], reason: &str) -> String {
    let mut out = format!("VERIFY: pass [{}]", one_line_or(actor, "verifier"));
    for c in passed {
        let _ = write!(
            out,
            "\n✓ {} — {} [{}]",
            one_line(&c.criterion),
            one_line(&c.evidence),
            one_line(&c.source)
        );
    }
    if !reason.trim().is_empty() {
        let _ = write!(out, "\nReason: {}", one_line(reason));
    }
    out
}

/// Formats the `VERIFY:` task note for a failed verification evaluation.
pub fn format_failed_note(actor: &str, eval: &ValidatedEvaluation, reason: &str) -> String {
    let mut out = format!("VERIFY: fail [{}]", one_line_or(actor, "verifier"));
    for c in &eval.criteria {
        match c.status {
            CriterionStatus::Failed => {
                let _ = write!(
                    out,
                    "\n✗ {} — {} [{}]",
                    one_line(&c.criterion),
                    one_line(&c.evidence),
                    one_line(&c.source)
                );
            }
            CriterionStatus::Passed => {
                let _ = write!(
                    out,
                    "\n✓ {} — {} [{}]",
                    one_line(&c.criterion),
                    one_line(&c.evidence),
                    one_line(&c.source)
                );
            }
            CriterionStatus::Blocked => {
                let _ = write!(
                    out,
                    "\n? {} [blocked: {}]",
                    one_line(&c.criterion),
                    one_line(&c.blocked_by)
                );
            }
        }
    }
    if let Some(weak) = &eval.weak {
        let _ = write!(out, "\nWeak criteria: {}", one_line(&weak.why));
        if !weak.suggest.is_empty() {
            out.push_str("\nSuggested criteria:");
            for s in &weak.suggest {
                let _ = write!(out, "\n- {}", one_line(s));
            }
        }
    }
    if !reason.trim().is_empty() {
        let _ = write!(out, "\nReason: {}", one_line(reason));
    }
    out
}

/// Formats the `VERIFY:` task note for an unverifiable evaluation.
pub fn format_unverifiable_note(
    actor: &str,
    passed: &[PassedCriterion],
    blocked: &[BlockedCriterion],
    awaiting_attestation: bool,
    standing_failure_event_id: Option<&str>,
    reason: &str,
) -> String {
    let mut out = if awaiting_attestation {
        format!(
            "VERIFY: unverifiable [{}], awaiting attestation",
            one_line_or(actor, "verifier")
        )
    } else {
        format!(
            "VERIFY: unverifiable [{}], standing failure holds (attestation not armed)",
            one_line_or(actor, "verifier")
        )
    };
    if let Some(fail_id) = standing_failure_event_id {
        let _ = write!(
            out,
            "\nStanding failed verdict {fail_id} still holds for this criteria/evidence context."
        );
    }
    if !passed.is_empty() {
        out.push_str("\nPassed (credited):");
        for c in passed {
            let _ = write!(
                out,
                "\n✓ {} — {} [{}]",
                one_line(&c.criterion),
                one_line(&c.evidence),
                one_line(&c.source)
            );
        }
    }
    out.push_str("\nBlocked:");
    for c in blocked {
        let _ = write!(
            out,
            "\n? {} [blocked: {}]",
            one_line(&c.criterion),
            one_line(&c.blocked_by)
        );
    }
    if !reason.trim().is_empty() {
        let _ = write!(out, "\nReason: {}", one_line(reason));
    }
    out
}

/// Formats the `VERIFY:` task note for weak criteria.
pub fn format_weak_note(actor: &str, weak: &WeakCriteriaInput, reason: &str) -> String {
    let mut out = format!(
        "VERIFY: weak criteria [{}]: {}",
        one_line_or(actor, "verifier"),
        one_line(&weak.why)
    );
    if !weak.suggest.is_empty() {
        out.push_str("\nSuggested criteria:");
        for s in &weak.suggest {
            let _ = write!(out, "\n- {}", one_line(s));
        }
    }
    if !reason.trim().is_empty() {
        let _ = write!(out, "\nReason: {}", one_line(reason));
    }
    out
}

/// Formats the `VERIFY:` task note for an accepted attested close
/// (one line per attested criterion).
pub fn format_attested_note(
    actor: &str,
    attested: &[AttestedCriterion],
    passed: &[PassedCriterion],
    blocked: &[BlockedCriterion],
    reason: &str,
) -> String {
    let mut out = format!("VERIFY: attested [{}]", one_line_or(actor, "coordinator"));
    for c in attested {
        let _ = write!(
            out,
            "\n✓ (attested) {} — {} [{}]",
            one_line(&c.criterion),
            one_line(&c.evidence),
            one_line(&c.source)
        );
    }
    if !passed.is_empty() {
        let _ = write!(out, "\nPreviously verified-passed: {}", passed.len());
    }
    if !blocked.is_empty() {
        let blockers: Vec<String> = blocked
            .iter()
            .map(|b| format!("{}: {}", one_line(&b.criterion), one_line(&b.blocked_by)))
            .collect();
        let _ = write!(out, "\nOriginal blockers: {}", blockers.join("; "));
    }
    if !reason.trim().is_empty() {
        let _ = write!(out, "\nReason: {}", one_line(reason));
    }
    out
}

fn one_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn one_line_or(s: &str, fallback: &str) -> String {
    let collapsed = one_line(s);
    if collapsed.is_empty() {
        fallback.to_string()
    } else {
        collapsed
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_note(seq: i32, body: &str) -> TaskNote {
        TaskNote {
            id: i64::from(seq),
            seq,
            actor: "worker".to_string(),
            body: body.to_string(),
            created_at: "2026-12-22T00:00:00Z".to_string(),
        }
    }

    #[test]
    fn enumerates_bullets_checkboxes_numbered_plain_and_derived() {
        let derived = enumerate_criteria("  \n - \n * [ ] \n");
        assert!(derived.derived);
        assert_eq!(derived.criteria, vec![DERIVED_GOAL_CRITERION]);

        let explicit = enumerate_criteria(
            "\n- First criterion\n* [ ] Second criterion\n- [x] Third criterion\n1. Fourth criterion\n2) Fifth criterion\n• Sixth criterion\nPlain line criterion\n- First criterion\n",
        );
        assert!(!explicit.derived);
        assert_eq!(
            explicit.criteria,
            vec![
                "First criterion",
                "Second criterion",
                "Third criterion",
                "Fourth criterion",
                "Fifth criterion",
                "Sixth criterion",
                "Plain line criterion",
            ]
        );
    }

    #[test]
    fn extracts_evidence_pointers_and_ignores_verify_notes() {
        let notes = vec![
            sample_note(
                1,
                "Opened https://github.com/org/repo/pull/42 and run https://github.com/org/repo/actions/runs/9001.",
            ),
            sample_note(2, "RAN: cargo test --workspace -> ok\nother prose"),
            sample_note(
                3,
                "VERIFY: unverifiable [verifier], awaiting attestation\n✓ a — saw https://github.com/org/repo/pull/999\nRAN: injected",
            ),
            sample_note(4, "Duplicate https://github.com/org/repo/pull/42"),
        ];
        let ptrs = extract_evidence_pointers(&notes);
        assert_eq!(ptrs.pr_urls, vec!["https://github.com/org/repo/pull/42"]);
        assert_eq!(
            ptrs.run_urls,
            vec!["https://github.com/org/repo/actions/runs/9001"]
        );
        assert_eq!(ptrs.ran_lines, vec!["RAN: cargo test --workspace -> ok"]);
    }

    #[test]
    fn context_digest_sensitive_to_criteria_and_pointers_and_derived_goal() {
        let explicit = enumerate_criteria("- C1\n- C2");
        let p0 = EvidencePointers::default();
        let p1 = EvidencePointers {
            pr_urls: vec!["https://github.com/a/b/pull/1".to_string()],
            ..Default::default()
        };
        let d0 = evaluation_context_digest("Title", "Desc A", &explicit, &p0).unwrap();
        let d_desc_only = evaluation_context_digest("Title", "Desc B", &explicit, &p0).unwrap();
        let d_ptr = evaluation_context_digest("Title", "Desc A", &explicit, &p1).unwrap();
        assert_eq!(d0, d_desc_only);
        assert_ne!(d0, d_ptr);

        let derived = enumerate_criteria("");
        let g0 = evaluation_context_digest("Title", "Goal A", &derived, &p0).unwrap();
        let g1 = evaluation_context_digest("Title", "Goal B", &derived, &p0).unwrap();
        assert_ne!(g0, g1);
    }

    #[test]
    fn evaluate_criteria_enforces_coverage_fields_and_precedence() {
        let set = enumerate_criteria("- C1\n- C2");

        // All passed -> Passed
        let ok = evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "C2".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "saw C2".to_string(),
                        source: "cmd2".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "C1".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "saw C1".to_string(),
                        source: "cmd1".to_string(),
                        blocked_by: String::new(),
                    },
                ],
                weak: None,
            },
        )
        .unwrap();
        assert_eq!(ok.outcome, EvaluationOutcome::Passed);
        // Output canonicalized to task criteria order.
        assert_eq!(ok.criteria[0].criterion, "C1");
        assert_eq!(ok.criteria[1].criterion, "C2");

        // Fail beats weak and blocked.
        let fail_beats_weak = evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "C1".to_string(),
                        status: CriterionStatus::Failed,
                        evidence: "500".to_string(),
                        source: "curl".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "C2".to_string(),
                        status: CriterionStatus::Blocked,
                        evidence: String::new(),
                        source: String::new(),
                        blocked_by: "no kube".to_string(),
                    },
                ],
                weak: Some(WeakCriteriaInput {
                    why: "too vague".to_string(),
                    suggest: vec!["be specific".to_string()],
                }),
            },
        )
        .unwrap();
        assert_eq!(fail_beats_weak.outcome, EvaluationOutcome::Failed);
        assert!(fail_beats_weak.weak.is_some());

        // Weak beats unverifiable and pass.
        let weak_beats_blocked = evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "C1".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "ok".to_string(),
                        source: "test".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "C2".to_string(),
                        status: CriterionStatus::Blocked,
                        evidence: String::new(),
                        source: String::new(),
                        blocked_by: "policy".to_string(),
                    },
                ],
                weak: Some(WeakCriteriaInput {
                    why: "self-attesting".to_string(),
                    suggest: vec!["observe real output".to_string()],
                }),
            },
        )
        .unwrap();
        assert_eq!(weak_beats_blocked.outcome, EvaluationOutcome::Weak);

        // Missing criterion refused.
        assert!(evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "C1".to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "ok".to_string(),
                    source: "cmd".to_string(),
                    blocked_by: String::new(),
                }],
                weak: None,
            }
        )
        .is_err());

        // Empty evidence or source on passed/failed refused.
        assert!(evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "C1".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "   ".to_string(),
                        source: "cmd".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "C2".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "ok".to_string(),
                        source: "cmd".to_string(),
                        blocked_by: String::new(),
                    },
                ],
                weak: None,
            }
        )
        .is_err());

        // Empty blocked_by on blocked refused.
        assert!(evaluate_criteria(
            &set,
            &EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "C1".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "ok".to_string(),
                        source: "cmd".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "C2".to_string(),
                        status: CriterionStatus::Blocked,
                        evidence: "tried".to_string(),
                        source: "cmd".to_string(),
                        blocked_by: "".to_string(),
                    },
                ],
                weak: None,
            }
        )
        .is_err());
    }

    #[test]
    fn attestation_validation_and_worker_fence() {
        let passed = vec![PassedCriterion {
            criterion: "C1".to_string(),
            evidence: "ok".to_string(),
            source: "cargo test".to_string(),
        }];
        let blocked = vec![
            BlockedCriterion {
                criterion: "C2".to_string(),
                blocked_by: "no cluster".to_string(),
                evidence: String::new(),
                source: String::new(),
            },
            BlockedCriterion {
                criterion: "C3".to_string(),
                blocked_by: "no aws".to_string(),
                evidence: String::new(),
                source: String::new(),
            },
        ];

        // Exact match succeeds in blocked order.
        let ok = validate_attestation(
            &AttestationInput {
                criteria: vec![
                    AttestedCriterionInput {
                        criterion: "C3".to_string(),
                        evidence: "checked aws".to_string(),
                        source: "aws describe".to_string(),
                    },
                    AttestedCriterionInput {
                        criterion: "C2".to_string(),
                        evidence: "checked pod".to_string(),
                        source: "kubectl get".to_string(),
                    },
                ],
            },
            &passed,
            &blocked,
        )
        .unwrap();
        assert_eq!(ok[0].criterion, "C2");
        assert_eq!(ok[1].criterion, "C3");

        // Naming a passed criterion is refused.
        let err = validate_attestation(
            &AttestationInput {
                criteria: vec![
                    AttestedCriterionInput {
                        criterion: "C1".to_string(),
                        evidence: "ok".to_string(),
                        source: "s".to_string(),
                    },
                    AttestedCriterionInput {
                        criterion: "C2".to_string(),
                        evidence: "ok".to_string(),
                        source: "s".to_string(),
                    },
                    AttestedCriterionInput {
                        criterion: "C3".to_string(),
                        evidence: "ok".to_string(),
                        source: "s".to_string(),
                    },
                ],
            },
            &passed,
            &blocked,
        )
        .unwrap_err();
        assert!(err.to_string().contains("already verified-passed"));

        // Worker fence refuses own task and any other worker task.
        assert!(validate_attest_caller_context("t-111111", None).is_ok());
        assert!(validate_attest_caller_context("t-111111", Some("  ")).is_ok());
        assert!(validate_attest_caller_context("t-111111", Some("t-111111")).is_err());
        assert!(validate_attest_caller_context("t-111111", Some("t-222222")).is_err());
    }

    #[test]
    fn evaluation_skeleton_round_trips_into_close_eval() {
        let set = enumerate_criteria("- Tests pass\n- Binary builds\n- Tests pass\n");
        let mut skeleton = build_evaluation_skeleton(&set);
        assert_eq!(skeleton.criteria.len(), 2);
        assert_eq!(skeleton.criteria[0].criterion, "Tests pass");
        assert_eq!(skeleton.criteria[1].criterion, "Binary builds");
        for item in &skeleton.criteria {
            assert!(item.status.is_empty());
            assert!(item.evidence.is_empty());
            assert!(item.source.is_empty());
            assert!(item.blocked_by.is_empty());
        }

        // Unfilled skeleton must fail closed in parse_evaluation_json.
        let unfilled_json = serde_json::to_string(&skeleton).unwrap();
        assert!(parse_evaluation_json(&unfilled_json).is_err());

        // Filling status/evidence/source maps 1:1 onto EvaluationInput.
        for item in &mut skeleton.criteria {
            item.status = "passed".to_string();
            item.evidence = "verified ok".to_string();
            item.source = "cargo test".to_string();
        }
        let filled_json = serde_json::to_string(&skeleton).unwrap();
        let parsed = parse_evaluation_json(&filled_json).unwrap();
        let validated = evaluate_criteria(&set, &parsed).unwrap();
        assert_eq!(validated.outcome, EvaluationOutcome::Passed);
        assert_eq!(validated.passed.len(), 2);
    }
}
