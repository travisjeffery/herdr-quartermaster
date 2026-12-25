use std::fmt::Write as _;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::close::{CloseResult, EvaluationInput, PendingAttestation, WeakCriteriaInput};
use crate::error::DomainError;
use crate::messages::Message;
use crate::state::{
    EscalationReason, ReviewLoopState, ReviewLoopStatus, ReviewVerdict, TaskStatus,
};

/// Review loop states stored in `qm.review_loops.state`.
pub const REVIEW_STATE_PENDING: &str = "pending";
pub const REVIEW_STATE_CAN_MERGE: &str = "can_merge";
pub const REVIEW_STATE_CHANGES_REQUESTED: &str = "changes_requested";
pub const REVIEW_STATE_ESCALATED: &str = "escalated";

/// Review round verdicts stored in `qm.review_rounds.verdict`.
pub const REVIEW_VERDICT_CAN_MERGE: &str = "can_merge";
pub const REVIEW_VERDICT_CANNOT_MERGE: &str = "cannot_merge";

/// Canonical `qm.events` kinds written by the Phase 5 review loop.
pub const EVENT_REVIEW_REQUESTED: &str = "review.requested";
pub const EVENT_REVIEW_VERDICT: &str = "review.verdict";
pub const EVENT_REVIEW_ESCALATED: &str = "review.escalated";

/// Route results stored on `qm.review_rounds.route_result`.
pub const ROUTE_RESULT_VERIFIED_CLOSED: &str = "verified_closed";
pub const ROUTE_RESULT_ATTESTED_CLOSED: &str = "attested_closed";
pub const ROUTE_RESULT_CHANGES_REQUESTED: &str = "changes_requested";
pub const ROUTE_RESULT_AWAITING_ATTESTATION: &str = "awaiting_operator_attestation";
pub const ROUTE_RESULT_STANDING_FAILURE: &str = "standing_failure_holds";
pub const ROUTE_RESULT_WEAK_CRITERIA: &str = "weak_criteria";
pub const ROUTE_RESULT_ESCALATED_MAX_ROUNDS: &str = "escalated_max_rounds";
pub const ROUTE_RESULT_GATE_FAILED: &str = "gate_failed";

/// Escalation reason recorded when a reviewer marks criteria unverifiable.
pub const ESCALATION_AWAITING_ATTESTATION: &str = "awaiting operator attestation";

/// Default role recorded on fresh review rounds.
pub const DEFAULT_REVIEWER_ROLE: &str = "reviewer";

/// Default maximum review rounds before escalating to operator (`0` = uncapped).
pub const DEFAULT_REVIEW_MAX_ROUNDS: i32 = 3;

/// Prefix for review loop notes written on tasks.
pub const REVIEW_REQUEST_NOTE_PREFIX: &str = "REVIEW REQUEST:";
pub const REVIEW_VERDICT_NOTE_PREFIX: &str = "REVIEW VERDICT:";
pub const REVIEW_QUESTION_NOTE_PREFIX: &str = "REVIEW QUESTION";
pub const REVIEW_ESCALATED_NOTE_PREFIX: &str = "REVIEW ESCALATED:";

/// Refuses self-review: checks that `reviewer_actor` is non-empty and does not
/// match the task's claim holder (`claimed_by`) or the latest work-mode
/// dispatch actor (`work_dispatch_actor`).
///
/// Actor identity is caller-asserted in Quartermaster; comparing against both
/// `claimed_by` and the recorded work dispatch actor prevents a worker session
/// from reviewing or verifying its own task under the same actor identity.
pub fn validate_distinct_reviewer_actor(
    reviewer_actor: &str,
    claimed_by: &str,
    work_dispatch_actor: Option<&str>,
) -> Result<String, String> {
    let reviewer = reviewer_actor.trim();
    if reviewer.is_empty() {
        return Err(
            "reviewer actor is required (must be distinct from the task worker)".to_string(),
        );
    }
    let claimed = claimed_by.trim();
    if !claimed.is_empty() && reviewer.eq_ignore_ascii_case(claimed) {
        return Err(format!(
            "self-review refused: reviewer actor {reviewer:?} matches the task's claim holder ({claimed:?}); a fresh reviewer with a distinct actor identity is required"
        ));
    }
    if let Some(work_actor) = work_dispatch_actor.map(str::trim).filter(|s| !s.is_empty()) {
        if reviewer.eq_ignore_ascii_case(work_actor) {
            return Err(format!(
                "self-review refused: reviewer actor {reviewer:?} matches the task's worker dispatch actor ({work_actor:?}); a fresh reviewer with a distinct actor identity is required"
            ));
        }
    }
    Ok(reviewer.to_string())
}

/// Deterministic key tying one `review_question` message to one review round
/// (survives resets even if round numbers or head SHAs repeat across resets).
pub fn review_round_key(
    task_id: &str,
    round: i32,
    head_sha: &str,
    requested_at_rfc3339: &str,
) -> String {
    format!(
        "{}/{}/{}/{}",
        task_id.trim(),
        round,
        head_sha.trim().to_ascii_lowercase(),
        requested_at_rfc3339.trim()
    )
}

/// Normalizes and validates a 40-character lowercase hexadecimal head SHA.
pub fn require_head_sha(raw: &str) -> Result<String, DomainError> {
    let lower = raw.trim().to_ascii_lowercase();
    if !crate::ids::is_valid_head_sha(&lower) {
        return Err(DomainError::InvalidInput(format!(
            "head SHA {raw:?} must be a 40-character hexadecimal SHA"
        )));
    }
    Ok(lower)
}

/// One concrete blocking finding recorded on a `review_rounds.findings_json` row.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewFinding {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub file: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub line: Option<i32>,
    pub summary: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub consequence: String,
}

impl ReviewFinding {
    pub fn format_line(&self) -> String {
        let mut out = String::new();
        if !self.file.trim().is_empty() {
            out.push_str(self.file.trim());
            if let Some(l) = self.line.filter(|&n| n > 0) {
                let _ = write!(out, ":{l}");
            }
            out.push_str(": ");
        }
        out.push_str(&one_line(&self.summary));
        if !self.consequence.trim().is_empty() {
            out.push_str(" — ");
            out.push_str(&one_line(&self.consequence));
        }
        out
    }
}

/// One review round row from `qm.review_rounds`, enriched with any Part 3
/// `review_question` exchange recorded during that round.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewRound {
    pub id: i64,
    pub task_id: String,
    pub round: i32,
    pub head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub pr_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_task_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_role: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub matched_security_paths: Vec<String>,
    pub requested_at: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub requested_by: String,
    #[serde(default, skip_serializing_if = "ReviewVerdict::is_empty")]
    pub verdict: ReviewVerdict,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub summary: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub findings: Vec<ReviewFinding>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub later_items: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub verdict_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub verdict_by: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub routed_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub route_result: String,
    /// Optional reviewer-asks-before-flagging exchange from `qm.messages`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub question: Option<Message>,
}

/// Complete review loop record from `qm.review_loops` plus its rounds.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewLoop {
    pub task_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_task_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_role: String,
    pub reviewer_spawned: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub spawned_reviewers: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_resolve_tasks: Vec<String>,
    pub max_rounds: i32,
    pub state: ReviewLoopStatus,
    pub current_round: i32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub last_head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub passed_head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub notified_head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub skipped_head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub skipped_gate: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub escalated_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub escalation_reason: Option<EscalationReason>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub escalated_why: String,
    pub updated_at: String,
    pub rounds: Vec<ReviewRound>,
}

impl ReviewLoop {
    /// Returns the algebraic [`ReviewLoopState`] for exhaustive pattern matching.
    pub fn typed_state(&self) -> ReviewLoopState {
        ReviewLoopState::from_parts(
            self.state,
            self.current_round,
            self.escalation_reason,
            &self.escalated_why,
        )
    }

    /// Returns the currently pending round when the loop is awaiting a verdict.
    pub fn pending_round(&self) -> Option<&ReviewRound> {
        if self.state != ReviewLoopStatus::Pending {
            return None;
        }
        self.rounds
            .iter()
            .rev()
            .find(|r| r.verdict.is_empty() && r.head_sha == self.last_head_sha)
    }
}

/// Compact summary row for listing review loops and surfacing them in `catchup`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewLoopSummary {
    pub task_id: String,
    pub task_title: String,
    pub task_status: TaskStatus,
    pub state: ReviewLoopStatus,
    pub current_round: i32,
    pub max_rounds: i32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub last_head_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_role: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub escalation_reason: Option<EscalationReason>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub escalated_why: String,
    pub awaiting_attestation: bool,
    pub updated_at: String,
}

/// Task whose latest verification evaluation is unverifiable and awaits
/// operator-only attestation (`close --attest`, surfaced in `catchup`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct AwaitingAttestationTask {
    pub task_id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub claimed_by: String,
    pub pending: PendingAttestation,
}

/// Input to open (or reuse) a review round on a task.
#[derive(Debug, Clone)]
pub struct RequestReviewInput {
    pub task_id: String,
    pub head_sha: String,
    pub pr_url: String,
    pub reviewer_role: String,
    pub reviewer_actor: String,
    pub requested_by: String,
    pub max_rounds: Option<i32>,
    pub reset: bool,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

/// Outcome of `WriteStore::request_review_round`.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RequestReviewOutcome {
    Created,
    ReusedPending,
    AlreadyPassed,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RequestReviewResult {
    pub outcome: RequestReviewOutcome,
    pub loop_state: ReviewLoop,
    pub round: ReviewRound,
}

/// Input for a reviewer asking the task worker one question before flagging
/// inside an active pending review round.
#[derive(Debug, Clone)]
pub struct ReviewAskInput {
    pub task_id: String,
    pub reviewer_actor: String,
    pub question: String,
    pub flagging: String,
    pub default_action: Option<String>,
    pub within_seconds: Option<i64>,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewAskResult {
    pub message: Message,
    pub round: i32,
    pub head_sha: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_seq: Option<i32>,
}

/// Input for submitting a reviewer's Phase 3 evaluation (`EvaluationInput`)
/// through the review loop.
#[derive(Debug, Clone)]
pub struct ReviewVerdictInput {
    pub task_id: String,
    pub actor: String,
    pub head_sha: Option<String>,
    pub summary: String,
    pub later_items: Vec<String>,
    pub reason: String,
    pub evaluation: EvaluationInput,
    pub weak_override: Option<WeakCriteriaInput>,
    pub session_token: Option<String>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReviewVerdictResult {
    pub close: CloseResult,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub loop_state: Option<ReviewLoop>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub round: Option<ReviewRound>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub question: Option<Message>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub feedback_message: Option<Message>,
    pub routed_to_operator: bool,
}

/// Formats a `REVIEW REQUEST:` note (intentionally omits PR/RUN URLs and `RAN:`
/// lines so recording a review request never alters `evaluation_context_digest`).
pub fn format_review_request_note(
    round: i32,
    max_rounds: i32,
    head_sha: &str,
    reviewer_actor: &str,
    reviewer_role: &str,
    requested_by: &str,
) -> String {
    let round_str = format_round_progress(round, max_rounds);
    format!(
        "{REVIEW_REQUEST_NOTE_PREFIX} round {round_str} head={head_sha} role={} reviewer={} requested_by={}",
        one_line(reviewer_role),
        one_line(reviewer_actor),
        one_line(requested_by)
    )
}

/// Formats a `REVIEW QUESTION <id>:` note (without PR/RUN URLs or `RAN:` lines).
pub fn format_review_question_note(
    msg_id: &str,
    round: i32,
    reviewer_actor: &str,
    deadline_rfc3339: &str,
    default_action: &str,
    flagging: &str,
    question: &str,
) -> String {
    format!(
        "{REVIEW_QUESTION_NOTE_PREFIX} {msg_id}: round {round}, {} asked before flagging (due {deadline_rfc3339}, default: {})\n| about to flag: {}\n| question: {}",
        one_line(reviewer_actor),
        one_line(default_action),
        one_line(flagging),
        one_line(question)
    )
}

/// Fields used to render a `REVIEW VERDICT:` task note.
#[derive(Debug, Clone, Copy)]
pub struct ReviewVerdictNote<'a> {
    pub round: i32,
    pub max_rounds: i32,
    pub head_sha: &'a str,
    pub verdict_label: &'a str,
    pub actor: &'a str,
    pub route_result: &'a str,
    pub summary: &'a str,
    pub question: Option<&'a Message>,
}

/// Formats a `REVIEW VERDICT:` note citing any review question exchange beside
/// the verdict (without injecting `RAN:` lines or PR URLs).
pub fn format_review_verdict_note(note: ReviewVerdictNote<'_>) -> String {
    let round_str = format_round_progress(note.round, note.max_rounds);
    let mut out = format!(
        "{REVIEW_VERDICT_NOTE_PREFIX} round {round_str} head={} outcome={} route={} by={}",
        note.head_sha,
        note.verdict_label,
        note.route_result,
        one_line(note.actor)
    );
    if !note.summary.trim().is_empty() {
        let _ = write!(out, "\n| summary: {}", one_line(note.summary));
    }
    if let Some(q) = note.question {
        let answer_part = if !q.answer_body.trim().is_empty() {
            format!("answered: {}", one_line(&q.answer_body))
        } else if q.effective_state == "defaulted" {
            let mut s = format!("defaulted: {}", one_line(&q.default_action));
            if !q.late_answer_body.trim().is_empty() {
                let _ = write!(s, " (late answer: {})", one_line(&q.late_answer_body));
            }
            s
        } else {
            format!(
                "state={} (default: {})",
                q.effective_state,
                one_line(&q.default_action)
            )
        };
        let _ = write!(
            out,
            "\n| question {}: {} -> {answer_part}",
            q.id,
            one_line(&q.body)
        );
    }
    out
}

pub fn format_round_progress(round: i32, max_rounds: i32) -> String {
    if max_rounds > 0 {
        format!("{round}/{max_rounds}")
    } else {
        round.to_string()
    }
}

fn one_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::close::extract_evidence_pointers;
    use crate::models::TaskNote;

    #[test]
    fn self_review_refused_against_claim_and_work_dispatch_actor() {
        assert!(validate_distinct_reviewer_actor("claude", "claude", None).is_err());
        assert!(validate_distinct_reviewer_actor("CLAUDE", "claude", None).is_err());
        assert!(validate_distinct_reviewer_actor("codex", "", Some("codex")).is_err());
        assert!(validate_distinct_reviewer_actor("", "claude", None).is_err());
        assert_eq!(
            validate_distinct_reviewer_actor("reviewer:claude:r1", "claude", Some("claude"))
                .unwrap(),
            "reviewer:claude:r1"
        );
    }

    #[test]
    fn review_notes_do_not_introduce_evidence_pointers() {
        let sha = "a".repeat(40);
        let req = format_review_request_note(1, 3, &sha, "reviewer:claude:r1", "reviewer", "tj");
        let q = format_review_question_note(
            "msg-0123456789ab",
            1,
            "reviewer:claude:r1",
            "2026-12-22T19:00:00Z",
            "I'll flag it as written",
            "retry cap is 3",
            "Was retry cap 3 deliberate?",
        );
        let v = format_review_verdict_note(ReviewVerdictNote {
            round: 1,
            max_rounds: 3,
            head_sha: &sha,
            verdict_label: "unverifiable",
            actor: "reviewer:claude:r1",
            route_result: ROUTE_RESULT_AWAITING_ATTESTATION,
            summary: "one criterion blocked by missing prod credentials",
            question: None,
        });
        let notes: Vec<TaskNote> = [req, q, v]
            .into_iter()
            .enumerate()
            .map(|(i, body)| TaskNote {
                id: (i + 1) as i64,
                seq: (i + 1) as i32,
                actor: "reviewer".to_string(),
                body,
                created_at: "2026-12-22T18:00:00Z".to_string(),
            })
            .collect();
        let ptrs = extract_evidence_pointers(&notes);
        assert!(ptrs.pr_urls.is_empty());
        assert!(ptrs.run_urls.is_empty());
        assert!(ptrs.ran_lines.is_empty());
    }
}
