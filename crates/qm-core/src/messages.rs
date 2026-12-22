use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::DomainError;
use crate::ids::{clean_posix_path, file_claim_resource, is_valid_message_id};
use crate::models::{LeaseResult, LEASE_PURPOSE_MAX_CHARS};

/// Message kinds stored in `qm.messages` (migration 0002).
pub const MSG_KIND_TELL: &str = "tell";
pub const MSG_KIND_QUESTION: &str = "question";
pub const MSG_KIND_REVIEW_QUESTION: &str = "review_question";
pub const MSG_KIND_BROADCAST: &str = "broadcast";
pub const MSG_KIND_FILE_CLAIM: &str = "file_claim";
pub const MSG_KIND_HANDOFF: &str = "handoff";
pub const MSG_KIND_INTERFACE_PROPOSAL: &str = "interface_proposal";

pub const VALID_MSG_KINDS: &[&str] = &[
    MSG_KIND_TELL,
    MSG_KIND_QUESTION,
    MSG_KIND_REVIEW_QUESTION,
    MSG_KIND_BROADCAST,
    MSG_KIND_FILE_CLAIM,
    MSG_KIND_HANDOFF,
    MSG_KIND_INTERFACE_PROPOSAL,
];

/// Message lifecycle states stored in `qm.messages`.
pub const MSG_STATE_OPEN: &str = "open";
pub const MSG_STATE_ACKNOWLEDGED: &str = "acknowledged";
pub const MSG_STATE_ANSWERED: &str = "answered";
pub const MSG_STATE_DEFAULTED: &str = "defaulted";
pub const MSG_STATE_WITHDRAWN: &str = "withdrawn";
pub const MSG_STATE_GRANTED: &str = "granted";
pub const MSG_STATE_PICKED_UP: &str = "picked_up";
pub const MSG_STATE_EXPIRED: &str = "expired";

/// Canonical `qm.events` kinds written by sibling messaging verbs.
pub const EVENT_MESSAGE_SENT: &str = "message.sent";
pub const EVENT_MESSAGE_ANSWERED: &str = "message.answered";
pub const EVENT_MESSAGE_DEFAULTED: &str = "message.defaulted";
pub const EVENT_MESSAGE_ACKNOWLEDGED: &str = "message.acknowledged";
pub const EVENT_MESSAGE_WITHDRAWN: &str = "message.withdrawn";
pub const EVENT_MESSAGE_PICKED_UP: &str = "message.picked_up";
pub const EVENT_MESSAGE_EXPIRED: &str = "message.expired";

/// Prefix for durable plan-broadcast notes written on the plan task.
pub const BROADCAST_NOTE_PREFIX: &str = "BROADCAST";

/// Bounds and defaults for message lifetimes and text lengths.
pub const QUESTION_DEFAULT_WITHIN_SECS: i64 = 30 * 60;
pub const QUESTION_MIN_WITHIN_SECS: i64 = 60;
pub const QUESTION_MAX_WITHIN_SECS: i64 = 24 * 60 * 60;

pub const REVIEW_QUESTION_DEFAULT_WITHIN_SECS: i64 = 30 * 60;
pub const REVIEW_QUESTION_MAX_WITHIN_SECS: i64 = 2 * 60 * 60;
pub const REVIEW_QUESTION_DEFAULT_ACTION: &str = "I'll flag it as written";

pub const BROADCAST_DEFAULT_TTL_SECS: i64 = 7 * 24 * 60 * 60;
pub const BROADCAST_MIN_TTL_SECS: i64 = 60;
pub const BROADCAST_MAX_TTL_SECS: i64 = 30 * 24 * 60 * 60;

pub const FILE_CLAIM_DEFAULT_TTL_SECS: i64 = 2 * 60 * 60;
pub const HANDOFF_DEFAULT_WITHIN_SECS: i64 = 24 * 60 * 60;
pub const HANDOFF_MAX_WITHIN_SECS: i64 = 7 * 24 * 60 * 60;

pub const MESSAGE_MAX_BODY_CHARS: usize = 16_000;
pub const MESSAGE_MAX_DEFAULT_CHARS: usize = 2_000;
pub const MESSAGE_MAX_ANSWER_CHARS: usize = 8_000;
pub const FILE_CLAIM_MAX_PATH_CHARS: usize = 500;

/// Maximum number of active broadcasts or sibling activity items surfaced in `prime`.
pub const DEFAULT_PRIME_SIBLING_LIMIT: i64 = 12;

pub fn is_valid_message_kind(kind: &str) -> bool {
    VALID_MSG_KINDS.contains(&kind)
}

pub fn require_message_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_message_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "message id {trimmed:?} must match ^msg-[0-9a-f]{{12}}$"
        )));
    }
    Ok(trimmed.to_string())
}

pub fn validate_message_text(
    field: &str,
    raw: &str,
    max_chars: usize,
) -> Result<String, DomainError> {
    if raw.contains('\0') {
        return Err(DomainError::InvalidInput(format!(
            "{field} must not contain NUL bytes"
        )));
    }
    let trimmed = raw.trim();
    if trimmed.is_empty() {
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

pub fn validate_within_bounds(
    field: &str,
    secs: i64,
    min_secs: i64,
    max_secs: i64,
) -> Result<i64, DomainError> {
    if !(min_secs..=max_secs).contains(&secs) {
        return Err(DomainError::InvalidInput(format!(
            "{field} {secs}s is outside {min_secs}s..={max_secs}s"
        )));
    }
    Ok(secs)
}

/// Normalizes a file claim path and rejects blank, root, parent-escaping, or
/// overly long paths.
pub fn normalize_file_claim_path(raw: &str) -> Result<String, DomainError> {
    if raw.contains('\0') || raw.contains('\n') || raw.contains('\r') {
        return Err(DomainError::InvalidInput(
            "file claim path must not contain control characters".to_string(),
        ));
    }
    let trimmed = raw.trim().trim_start_matches("./");
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput(
            "file claim path is required".to_string(),
        ));
    }
    let cleaned = clean_posix_path(trimmed);
    let normalized = cleaned.trim_start_matches('/');
    if normalized.is_empty()
        || normalized == "."
        || normalized == ".."
        || normalized.starts_with("../")
    {
        return Err(DomainError::InvalidInput(format!(
            "invalid file claim path {raw:?}"
        )));
    }
    if normalized.chars().count() > FILE_CLAIM_MAX_PATH_CHARS {
        return Err(DomainError::InvalidInput(format!(
            "file claim path exceeds {FILE_CLAIM_MAX_PATH_CHARS} characters"
        )));
    }
    Ok(normalized.to_string())
}

/// Builds the lease resource key and bounded lease purpose for a file claim.
pub fn file_claim_lease_fields(clean_path: &str, why: &str) -> (String, String) {
    let resource = file_claim_resource(clean_path);
    let raw_purpose = if why.trim().is_empty() {
        format!("file:{clean_path}")
    } else {
        format!("file:{clean_path} — {}", one_line(why))
    };
    let purpose: String = raw_purpose
        .chars()
        .filter(|&c| c != '\0')
        .take(LEASE_PURPOSE_MAX_CHARS)
        .collect();
    (resource, purpose)
}

/// Lazily projects a message's effective state at `now` without mutating the DB,
/// so read-only commands (`prime`, `catchup`, `msg show`, `msg list`) report
/// passed deadlines as settled immediately.
pub fn project_effective_state(
    kind: &str,
    stored_state: &str,
    deadline_at: Option<SystemTime>,
    to_task_closed: bool,
    now: SystemTime,
) -> (String, bool) {
    if stored_state == MSG_STATE_OPEN {
        match kind {
            MSG_KIND_QUESTION | MSG_KIND_REVIEW_QUESTION | MSG_KIND_INTERFACE_PROPOSAL => {
                if to_task_closed || deadline_at.is_some_and(|d| d <= now) {
                    return (MSG_STATE_DEFAULTED.to_string(), true);
                }
            }
            MSG_KIND_BROADCAST | MSG_KIND_HANDOFF if deadline_at.is_some_and(|d| d <= now) => {
                return (MSG_STATE_EXPIRED.to_string(), true);
            }
            _ => {}
        }
    }
    (stored_state.to_string(), false)
}

/// Formats the strictly single-line Herdr doorbell pointer sent via
/// `herdr agent prompt` after a store write.
///
/// The doorbell NEVER carries message payload text — only who sent it, which
/// task it targets, the message ID, and the exact CLI verb to read it from the
/// store. A lost or mistimed doorbell loses nothing.
pub fn format_doorbell_pointer(
    from: &str,
    to_task_id: &str,
    msg_id: &str,
    kind: &str,
    is_answer: bool,
) -> String {
    let who = one_line(from);
    let who = if who.is_empty() { "sibling" } else { &who };
    let task = one_line(to_task_id);
    let id = one_line(msg_id);
    let label = if is_answer {
        match kind {
            MSG_KIND_REVIEW_QUESTION => "review answer",
            MSG_KIND_INTERFACE_PROPOSAL => "interface response",
            _ => "answer",
        }
    } else {
        match kind {
            MSG_KIND_QUESTION => "question",
            MSG_KIND_REVIEW_QUESTION => "review question",
            MSG_KIND_BROADCAST => "broadcast",
            MSG_KIND_HANDOFF => "handoff",
            MSG_KIND_INTERFACE_PROPOSAL => "interface proposal",
            MSG_KIND_FILE_CLAIM => "file claim",
            _ => "message",
        }
    };
    format!(
        "[qm] {label} {id} from {who} for {task} — run: quartermaster-rs msg show {id} (or quartermaster-rs prime {task})"
    )
}

/// Formats the durable `BROADCAST` note appended to a plan task when a plan
/// broadcast is recorded.
pub fn format_broadcast_note(msg_id: &str, actor: &str, expires_at: &str, body: &str) -> String {
    let who = if actor.trim().is_empty() {
        "operator"
    } else {
        actor.trim()
    };
    format!(
        "{BROADCAST_NOTE_PREFIX} {msg_id} (by {who}, expires {expires_at}):\n{}",
        body.trim()
    )
}

/// Durable store-and-forward message row from `qm.messages`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct Message {
    pub id: String,
    pub kind: String,
    /// Stored state in `qm.messages`.
    pub state: String,
    /// Effective state after lazy deadline projection (`defaulted` / `expired`
    /// when a deadline has already passed on a read-only path).
    pub effective_state: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub lazily_settled: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub from_task_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub from_actor: String,
    pub to_task_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reply_to_id: Option<String>,
    pub body: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub default_action: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub answer_body: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub answered_by: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub answered_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub late_answer_body: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub late_answered_by: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub late_answered_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deadline_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub settled_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub picked_up_by_task: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub picked_up_by_actor: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub picked_up_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub lease_resource: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub lease_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub round_key: String,
    #[serde(default)]
    pub metadata: Value,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone)]
pub struct SendTellInput {
    pub to_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub body: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct AskQuestionInput {
    pub to_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub question: String,
    pub default_action: String,
    pub within_seconds: Option<i64>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct InterfaceProposalInput {
    pub to_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub proposal: String,
    pub location: String,
    pub default_action: String,
    pub within_seconds: Option<i64>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct AnswerMessageInput {
    pub message_id: String,
    pub actor: String,
    pub answer: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct BroadcastInput {
    pub plan_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub body: String,
    pub ttl_seconds: Option<i64>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct FileClaimInput {
    pub task_id: String,
    pub path: String,
    pub why: String,
    pub ttl_seconds: Option<i64>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct ReleaseFileClaimInput {
    pub target: String,
    pub task_id: String,
    pub actor: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct FileClaimResult {
    pub message: Message,
    pub lease: LeaseResult,
    pub path: String,
}

#[derive(Debug, Clone)]
pub struct HandoffInput {
    pub to_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub summary: String,
    pub proven: String,
    pub unproven: String,
    pub stopped_at: String,
    pub branch: Option<String>,
    pub head_sha: Option<String>,
    pub worktree_path: Option<String>,
    pub within_seconds: Option<i64>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct PickupHandoffInput {
    pub message_id: String,
    pub task_id: String,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Summary of messages whose deadlines were lazily materialized into `qm.messages`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct SettleMessagesReport {
    pub defaulted_ids: Vec<String>,
    pub expired_ids: Vec<String>,
}

impl SettleMessagesReport {
    pub fn total(&self) -> usize {
        self.defaulted_ids.len() + self.expired_ids.len()
    }
}

/// Active sibling file claim backed by a live `qm.leases` row.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveFileClaim {
    pub message_id: String,
    pub path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub why: String,
    pub holder_task_id: String,
    pub lease_id: String,
    pub resource: String,
    pub fencing: i64,
    pub expires_at: String,
}

/// Folded sibling activity item surfaced in `prime` and `catchup` (replaces the
/// dropped pushed sibling digest).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct SiblingActivityItem {
    pub seq: i64,
    pub event_id: String,
    pub kind: String,
    pub task_id: String,
    pub task_title: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub actor: String,
    pub summary: String,
    pub created_at: String,
}

/// Pending sibling messages, broadcasts, handoffs, file claims, and folded
/// sibling activity surfaced in `prime` (and dispatch briefs).
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct PrimeSiblingInbox {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_tells: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub open_questions: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub question_outcomes: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_broadcasts: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_handoffs: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_file_claims: Vec<ActiveFileClaim>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub sibling_activity: Vec<SiblingActivityItem>,
}

impl PrimeSiblingInbox {
    pub fn is_empty(&self) -> bool {
        self.pending_tells.is_empty()
            && self.open_questions.is_empty()
            && self.question_outcomes.is_empty()
            && self.active_broadcasts.is_empty()
            && self.pending_handoffs.is_empty()
            && self.active_file_claims.is_empty()
            && self.sibling_activity.is_empty()
    }
}

/// Result of attempting the optional one-line Herdr doorbell after a store write.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct DoorbellOutcome {
    pub attempted: bool,
    pub rung: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub target: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pointer: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub skipped_reason: Option<String>,
}

fn is_false(v: &bool) -> bool {
    !*v
}

fn one_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

#[cfg(test)]
mod tests {
    use std::time::{Duration, UNIX_EPOCH};

    use super::*;
    use crate::ids::is_valid_lease_resource;

    #[test]
    fn doorbell_pointer_is_strictly_one_line_without_payload() {
        let ptr = format_doorbell_pointer(
            "worker\nwith\nnewlines",
            "t-def456",
            "msg-0123456789ab",
            MSG_KIND_QUESTION,
            false,
        );
        assert!(!ptr.contains('\n'));
        assert!(!ptr.contains('\r'));
        assert!(ptr.contains("msg-0123456789ab"));
        assert!(ptr.contains("t-def456"));
        assert!(ptr.contains("quartermaster-rs msg show msg-0123456789ab"));
    }

    #[test]
    fn file_claim_path_normalizes_and_maps_to_valid_lease_resource() {
        let p = normalize_file_claim_path("./crates/qm-core//src/lib.rs").unwrap();
        assert_eq!(p, "crates/qm-core/src/lib.rs");
        let (res, purpose) = file_claim_lease_fields(&p, "refactoring exports");
        assert!(res.starts_with("file:"));
        assert!(is_valid_lease_resource(&res));
        assert!(purpose.contains("crates/qm-core/src/lib.rs"));

        assert!(normalize_file_claim_path("").is_err());
        assert!(normalize_file_claim_path("../escape").is_err());
        assert!(normalize_file_claim_path(".").is_err());
    }

    #[test]
    fn lazy_deadline_projection_settles_questions_broadcasts_and_handoffs() {
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let t1 = t0 + Duration::from_secs(60);

        assert_eq!(
            project_effective_state(MSG_KIND_QUESTION, MSG_STATE_OPEN, Some(t0), false, t1),
            (MSG_STATE_DEFAULTED.to_string(), true)
        );
        assert_eq!(
            project_effective_state(MSG_KIND_QUESTION, MSG_STATE_OPEN, Some(t1), false, t0),
            (MSG_STATE_OPEN.to_string(), false)
        );
        assert_eq!(
            project_effective_state(MSG_KIND_REVIEW_QUESTION, MSG_STATE_OPEN, Some(t1), true, t0),
            (MSG_STATE_DEFAULTED.to_string(), true)
        );
        assert_eq!(
            project_effective_state(MSG_KIND_BROADCAST, MSG_STATE_OPEN, Some(t0), false, t1),
            (MSG_STATE_EXPIRED.to_string(), true)
        );
        assert_eq!(
            project_effective_state(MSG_KIND_HANDOFF, MSG_STATE_OPEN, Some(t0), false, t1),
            (MSG_STATE_EXPIRED.to_string(), true)
        );
        assert_eq!(
            project_effective_state(MSG_KIND_TELL, MSG_STATE_OPEN, None, false, t1),
            (MSG_STATE_OPEN.to_string(), false)
        );
    }
}
