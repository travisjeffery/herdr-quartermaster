//! Pure zero-I/O domain types and validation for operator decisions (`qm.decisions`).
//!
//! Supports inspecting open/resolved decisions and resolving them via
//! `decision answer` and `decision withdraw` so imported or newly opened
//! decisions never remain permanently stuck in `catchup`.

use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::error::DomainError;
use crate::ids::is_valid_decision_id;
use crate::state::{DecisionState, TaskStatus};

/// Canonical `qm.events` kinds written by decision verbs.
pub const EVENT_DECISION_ANSWERED: &str = "decision.answered";
pub const EVENT_DECISION_WITHDRAWN: &str = "decision.withdrawn";

pub const DECISION_MAX_ANSWER_CHARS: usize = 2000;
pub const DECISION_MAX_ACTOR_CHARS: usize = 128;
pub const DECISION_MAX_VIA_CHARS: usize = 256;

/// Validates and trims a decision identifier (`^dec-[0-9a-f]{12}$`).
pub fn require_decision_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput(
            "decision id is required".to_string(),
        ));
    }
    if !is_valid_decision_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "invalid decision id {trimmed:?} (expected dec-<12 lowercase hex>)"
        )));
    }
    Ok(trimmed.to_string())
}

/// Validates a non-empty bounded text field on `qm.decisions`.
pub fn validate_decision_text(
    field: &str,
    raw: &str,
    max_chars: usize,
    allow_empty: bool,
) -> Result<String, DomainError> {
    if raw.contains('\0') {
        return Err(DomainError::InvalidInput(format!(
            "{field} must not contain NUL bytes"
        )));
    }
    let trimmed = raw.trim();
    if !allow_empty && trimmed.is_empty() {
        return Err(DomainError::InvalidInput(format!("{field} is required")));
    }
    let count = trimmed.chars().count();
    if count > max_chars {
        return Err(DomainError::InvalidInput(format!(
            "{field} is {count} characters; the maximum is {max_chars}"
        )));
    }
    Ok(trimmed.to_string())
}

/// Full operator decision row from `qm.decisions`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct Decision {
    pub id: String,
    pub kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_status: Option<TaskStatus>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub subject: String,
    pub class: i32,
    pub state: DecisionState,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub question: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub answer: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub answered_by: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub via: String,
    pub opened_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub resolved_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deadline_fired_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub deadline_outcome: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deadline_canceled_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub deadline_canceled_by: String,
}

/// Input to answer an open decision (`quartermaster decision answer`).
#[derive(Debug, Clone, Default)]
pub struct AnswerDecisionInput {
    pub decision_id: String,
    pub answer: String,
    pub actor: String,
    pub via: String,
    pub now: Option<SystemTime>,
}

/// Input to withdraw an open decision (`quartermaster decision withdraw`).
#[derive(Debug, Clone, Default)]
pub struct WithdrawDecisionInput {
    pub decision_id: String,
    pub reason: String,
    pub actor: String,
    pub via: String,
    pub now: Option<SystemTime>,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decision_id_and_text_validation() {
        assert_eq!(
            require_decision_id(" dec-0123456789ab ").unwrap(),
            "dec-0123456789ab"
        );
        assert!(require_decision_id("dec-0123456789AB").is_err());
        assert!(require_decision_id("msg-0123456789ab").is_err());
        assert!(require_decision_id("").is_err());

        assert_eq!(
            validate_decision_text("answer", "  go ahead  ", DECISION_MAX_ANSWER_CHARS, false)
                .unwrap(),
            "go ahead"
        );
        assert!(validate_decision_text("answer", "   ", DECISION_MAX_ANSWER_CHARS, false).is_err());
        assert_eq!(
            validate_decision_text("reason", "", DECISION_MAX_ANSWER_CHARS, true).unwrap(),
            ""
        );
        assert!(validate_decision_text(
            "answer",
            &"a".repeat(DECISION_MAX_ANSWER_CHARS + 1),
            DECISION_MAX_ANSWER_CHARS,
            false
        )
        .is_err());
    }
}
