//! Hashed per-dispatch session capability tokens (`QM_SESSION_TOKEN`).
//!
//! Each dispatched pane receives an opaque random token (`qm_sess_<64 hex>`) in
//! its environment while Postgres stores ONLY its SHA-256 hex digest on
//! `qm.task_dispatches`. Even if a worker unsets `QUARTERMASTER_TASK` or passes
//! `--actor reviewer:fake`, presenting its session token binds it to its
//! dispatch role (`worker` or `reviewer`), task ID, and review round.

use serde::{Deserialize, Serialize};

use crate::close::validate_attest_caller_context;
use crate::envelope::sha256_hex;
use crate::error::DomainError;
use crate::review::validate_distinct_reviewer_actor;

/// Environment variable carrying the per-dispatch opaque session token inside
/// Herdr worker and reviewer panes. Never print or log its value.
pub const QM_SESSION_TOKEN_ENV: &str = "QM_SESSION_TOKEN";

/// Prefix on minted per-dispatch session tokens.
pub const SESSION_TOKEN_PREFIX: &str = "qm_sess_";

/// Number of random bytes encoded in a minted session token (256 bits).
pub const SESSION_TOKEN_BYTES: usize = 32;

/// Role bound to a per-dispatch session token.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SessionRole {
    Worker,
    Reviewer,
    Operator,
    AssistantCoordinator,
}

impl SessionRole {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Worker => "worker",
            Self::Reviewer => "reviewer",
            Self::Operator => "operator",
            Self::AssistantCoordinator => "assistant_coordinator",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "worker" => Ok(Self::Worker),
            "reviewer" => Ok(Self::Reviewer),
            "operator" => Ok(Self::Operator),
            "assistant_coordinator" => Ok(Self::AssistantCoordinator),
            other => Err(DomainError::InvalidInput(format!(
                "invalid session_role {other:?}; must be one of worker, reviewer, operator, assistant_coordinator"
            ))),
        }
    }
}

/// Verified dispatch session resolved from a presented `QM_SESSION_TOKEN`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DispatchSession {
    pub dispatch_event_id: String,
    pub task_id: String,
    pub role: SessionRole,
    pub actor: String,
    pub claim_fencing: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_round: Option<i32>,
    pub state: String,
}

impl DispatchSession {
    pub fn is_live(&self) -> bool {
        matches!(self.state.as_str(), "launching" | "active")
    }
}

/// Mints a cryptographically random opaque session token (`qm_sess_<64 hex>`).
pub fn mint_session_token() -> Result<String, DomainError> {
    mint_session_token_with_rng(|buf| {
        getrandom::fill(buf)
            .map_err(|e| DomainError::InvalidInput(format!("randomness failed: {e}")))
    })
}

/// Mints a session token using a caller-supplied byte generator (for DST).
pub fn mint_session_token_with_rng<F>(mut fill: F) -> Result<String, DomainError>
where
    F: FnMut(&mut [u8]) -> Result<(), DomainError>,
{
    let mut buf = [0u8; SESSION_TOKEN_BYTES];
    fill(&mut buf)?;
    Ok(format!("{SESSION_TOKEN_PREFIX}{}", hex::encode(buf)))
}

/// Computes the canonical SHA-256 hex digest stored in `qm.task_dispatches.session_token_hash`.
pub fn hash_session_token(raw_token: &str) -> String {
    sha256_hex(raw_token.trim().as_bytes())
}

/// Reports whether `raw_token` has the expected `qm_sess_<64 lowercase hex>` shape.
pub fn is_valid_session_token_format(raw_token: &str) -> bool {
    let Some(hex_part) = raw_token.trim().strip_prefix(SESSION_TOKEN_PREFIX) else {
        return false;
    };
    hex_part.len() == SESSION_TOKEN_BYTES * 2
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates that a caller may attest a close (`close --attest`).
///
/// Enforces BOTH the `QUARTERMASTER_TASK` env-var fence and the verified
/// per-dispatch session token: any `Worker` or `Reviewer` session token is
/// unconditionally refused even if `QUARTERMASTER_TASK` was unset.
pub fn authorize_attest_with_session(
    task_id: &str,
    caller_worker_task: Option<&str>,
    session: Option<&DispatchSession>,
) -> Result<(), DomainError> {
    validate_attest_caller_context(task_id, caller_worker_task)
        .map_err(DomainError::InvalidInput)?;
    if let Some(sess) = session {
        match sess.role {
            SessionRole::Worker | SessionRole::Reviewer | SessionRole::AssistantCoordinator => {
                return Err(DomainError::InvalidInput(format!(
                    "attestation refused: {} session token (dispatch {} on task {}) cannot attest task {task_id}; attestation is operator-only",
                    sess.role.as_str(),
                    sess.dispatch_event_id,
                    sess.task_id
                )));
            }
            SessionRole::Operator => {}
        }
    }
    Ok(())
}

/// Validates that a caller may perform an operator-only close (`close --by-operator`).
///
/// Any dispatched `Worker` or `Reviewer` session token is refused.
pub fn authorize_operator_close_with_session(
    task_id: &str,
    session: Option<&DispatchSession>,
) -> Result<(), DomainError> {
    if let Some(sess) = session {
        match sess.role {
            SessionRole::Worker | SessionRole::Reviewer | SessionRole::AssistantCoordinator => {
                return Err(DomainError::InvalidInput(format!(
                    "operator close refused: {} session token (dispatch {} on task {}) cannot run operator close on {task_id}",
                    sess.role.as_str(),
                    sess.dispatch_event_id,
                    sess.task_id
                )));
            }
            SessionRole::Operator => {}
        }
    }
    Ok(())
}

/// Validates that a caller may submit a reviewer verdict or ask a review
/// question on `(task_id, round)`.
///
/// - A `Worker` session token is ALWAYS refused even if `--actor reviewer:fake`
///   is passed on the command line (closes the caller-asserted actor bypass).
/// - A `Reviewer` session token must match `task_id` (and `round` when bound),
///   and its bound dispatch actor is also checked against `claimed_by` /
///   `work_dispatch_actor`.
pub fn authorize_review_action_with_session(
    task_id: &str,
    round: Option<i32>,
    requested_actor: &str,
    claimed_by: &str,
    work_dispatch_actor: Option<&str>,
    session: Option<&DispatchSession>,
) -> Result<String, DomainError> {
    let effective_actor = if let Some(sess) = session {
        match sess.role {
            SessionRole::Worker | SessionRole::AssistantCoordinator => {
                return Err(DomainError::InvalidInput(format!(
                    "self-review refused: {} session token (dispatch {} on task {}) cannot perform review actions on {task_id}",
                    sess.role.as_str(),
                    sess.dispatch_event_id,
                    sess.task_id
                )));
            }
            SessionRole::Reviewer => {
                if sess.task_id != task_id {
                    return Err(DomainError::InvalidInput(format!(
                        "reviewer session token is bound to task {}, not {task_id}",
                        sess.task_id
                    )));
                }
                if let (Some(bound_round), Some(target_round)) = (sess.review_round, round) {
                    if bound_round != target_round {
                        return Err(DomainError::InvalidInput(format!(
                            "reviewer session token is bound to review round {bound_round}, not round {target_round}"
                        )));
                    }
                }
                if !sess.actor.trim().is_empty() {
                    sess.actor.as_str()
                } else {
                    requested_actor
                }
            }
            SessionRole::Operator => requested_actor,
        }
    } else {
        requested_actor
    };

    validate_distinct_reviewer_actor(effective_actor, claimed_by, work_dispatch_actor)
        .map_err(DomainError::InvalidInput)
}

/// Validates that a caller may submit work for verification (`quartermaster submit`).
///
/// - A `Reviewer` session token cannot submit work on behalf of a worker.
/// - A `Worker` session token must be bound to `task_id`.
pub fn authorize_submit_with_session(
    task_id: &str,
    session: Option<&DispatchSession>,
) -> Result<(), DomainError> {
    if let Some(sess) = session {
        match sess.role {
            SessionRole::Reviewer | SessionRole::AssistantCoordinator => {
                return Err(DomainError::InvalidInput(format!(
                    "submit refused: {} session token (dispatch {} on task {}) cannot submit work for {task_id}",
                    sess.role.as_str(),
                    sess.dispatch_event_id,
                    sess.task_id
                )));
            }
            SessionRole::Worker => {
                if sess.task_id != task_id {
                    return Err(DomainError::InvalidInput(format!(
                        "submit refused: worker session token is bound to task {}, not {task_id}",
                        sess.task_id
                    )));
                }
            }
            SessionRole::Operator => {}
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn worker_sess(task_id: &str) -> DispatchSession {
        DispatchSession {
            dispatch_event_id: "evt-0123456789ab".to_string(),
            task_id: task_id.to_string(),
            role: SessionRole::Worker,
            actor: "claude".to_string(),
            claim_fencing: 1,
            review_round: None,
            state: "active".to_string(),
        }
    }

    fn reviewer_sess(task_id: &str, round: i32) -> DispatchSession {
        DispatchSession {
            dispatch_event_id: "evt-abcdef012345".to_string(),
            task_id: task_id.to_string(),
            role: SessionRole::Reviewer,
            actor: format!("reviewer:codex:r{round}"),
            claim_fencing: 1,
            review_round: Some(round),
            state: "active".to_string(),
        }
    }

    #[test]
    fn mint_and_hash_session_token_is_deterministic_with_rng() {
        let tok = mint_session_token_with_rng(|buf| {
            buf.fill(0xab);
            Ok(())
        })
        .unwrap();
        assert!(is_valid_session_token_format(&tok));
        assert_eq!(tok, format!("qm_sess_{}", "ab".repeat(32)));
        let h1 = hash_session_token(&tok);
        let h2 = hash_session_token(&format!("  {tok}\n"));
        assert_eq!(h1, h2);
        assert_eq!(h1.len(), 64);
    }

    #[test]
    fn worker_session_token_blocks_attest_and_spoofed_self_review() {
        let ws = worker_sess("t-abc123");
        // Even with QUARTERMASTER_TASK unset, worker session token refuses attestation.
        assert!(authorize_attest_with_session("t-abc123", None, Some(&ws)).is_err());
        assert!(authorize_operator_close_with_session("t-abc123", Some(&ws)).is_err());
        // Even with spoofed --actor reviewer:fake, worker session token refuses review verdict.
        assert!(authorize_review_action_with_session(
            "t-abc123",
            Some(1),
            "reviewer:fake",
            "claude",
            Some("claude"),
            Some(&ws),
        )
        .is_err());
        // Worker token CAN submit for its own task, NOT another task.
        assert!(authorize_submit_with_session("t-abc123", Some(&ws)).is_ok());
        assert!(authorize_submit_with_session("t-other1", Some(&ws)).is_err());
    }

    #[test]
    fn reviewer_session_token_scoped_to_task_and_round_and_blocks_attest_and_submit() {
        let rs = reviewer_sess("t-abc123", 2);
        assert!(authorize_attest_with_session("t-abc123", None, Some(&rs)).is_err());
        assert!(authorize_submit_with_session("t-abc123", Some(&rs)).is_err());
        assert!(authorize_review_action_with_session(
            "t-abc123",
            Some(2),
            "ignored-spoof",
            "claude",
            Some("claude"),
            Some(&rs),
        )
        .is_ok());
        // Wrong round rejected.
        assert!(authorize_review_action_with_session(
            "t-abc123",
            Some(3),
            "reviewer:codex:r3",
            "claude",
            Some("claude"),
            Some(&rs),
        )
        .is_err());
        // Wrong task rejected.
        assert!(authorize_review_action_with_session(
            "t-other1",
            Some(2),
            "reviewer:codex:r2",
            "claude",
            Some("claude"),
            Some(&rs),
        )
        .is_err());
    }
}
