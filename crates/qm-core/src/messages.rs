use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::DomainError;
use crate::ids::{clean_posix_path, file_claim_resource, is_valid_message_id};
use crate::models::{LeaseResult, LEASE_PURPOSE_MAX_CHARS};
use crate::state::{MessageKind, MessagePayload, MessageState, QuestionOutcome};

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
pub const EVENT_MESSAGE_HOOK_DELIVERED: &str = "message.hook_delivered";

/// Metadata keys stored in `qm.messages.metadata` for hook-driven mid-turn steering.
pub const MSG_META_URGENT: &str = "urgent";
pub const MSG_META_ANSWER_URGENT: &str = "answer_urgent";
pub const MSG_META_HOOK_DELIVERED_BY_TASK: &str = "hook_delivered_by_task";
pub const MSG_META_ANSWER_HOOK_DELIVERED_BY_TASK: &str = "answer_hook_delivered_by_task";

/// Relative directory under `$QM_STATE_DIR` holding per-task inbox dirty-flag files.
pub const INBOX_DIRTY_DIR_NAME: &str = "inbox-dirty";
pub const INBOX_DIRTY_NORMAL: &str = "normal";
pub const INBOX_DIRTY_URGENT: &str = "urgent";

/// Character bounds for mid-turn hook steering payloads.
pub const STEER_MAX_ITEM_BODY_CHARS: usize = 2_000;
pub const STEER_MAX_TOTAL_CHARS: usize = 6_000;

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

/// Maximum raw WIP patch size (64 KiB) captured in a rich handoff artifact.
pub const HANDOFF_MAX_WIP_PATCH_BYTES: usize = 64 * 1024;
/// Maximum diffstat size (8 KiB) captured in a rich handoff artifact.
pub const HANDOFF_MAX_DIFFSTAT_BYTES: usize = 8 * 1024;
/// Maximum number of untracked files or failing test names captured in a handoff.
pub const HANDOFF_MAX_LIST_ITEMS: usize = 100;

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
    kind: MessageKind,
    stored_state: MessageState,
    deadline_at: Option<SystemTime>,
    to_task_closed: bool,
    now: SystemTime,
) -> (MessageState, bool) {
    if stored_state == MessageState::Open {
        match kind {
            MessageKind::Question
            | MessageKind::ReviewQuestion
            | MessageKind::InterfaceProposal => {
                if to_task_closed || deadline_at.is_some_and(|d| d <= now) {
                    return (MessageState::Defaulted, true);
                }
            }
            MessageKind::Broadcast | MessageKind::Handoff
                if deadline_at.is_some_and(|d| d <= now) =>
            {
                return (MessageState::Expired, true);
            }
            MessageKind::Tell
            | MessageKind::FileClaim
            | MessageKind::Broadcast
            | MessageKind::Handoff => {}
        }
    }
    (stored_state, false)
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
    pub kind: MessageKind,
    /// Stored state in `qm.messages`.
    pub state: MessageState,
    /// Effective state after lazy deadline projection (`defaulted` / `expired`
    /// when a deadline has already passed on a read-only path).
    pub effective_state: MessageState,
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
    #[serde(default, skip_serializing_if = "is_false")]
    pub urgent: bool,
    #[serde(default)]
    pub metadata: Value,
    pub created_at: String,
    pub updated_at: String,
}

impl Message {
    /// Projects this message row into a tagged [`MessagePayload`] enum for
    /// exhaustive matching by message kind.
    pub fn payload(&self) -> MessagePayload {
        let question_outcome = || match self.effective_state {
            MessageState::Answered => QuestionOutcome::Answered {
                answer_body: self.answer_body.clone(),
                answered_by: self.answered_by.clone(),
                answered_at: self.answered_at.clone(),
            },
            MessageState::Defaulted => QuestionOutcome::Defaulted {
                late_answer_body: self.late_answer_body.clone(),
                late_answered_by: self.late_answered_by.clone(),
                late_answered_at: self.late_answered_at.clone(),
            },
            MessageState::Withdrawn => QuestionOutcome::Withdrawn,
            _ => QuestionOutcome::Open,
        };

        match self.kind {
            MessageKind::Tell => MessagePayload::Tell {
                body: self.body.clone(),
            },
            MessageKind::Question => MessagePayload::Question {
                body: self.body.clone(),
                default_action: self.default_action.clone(),
                deadline_at: self.deadline_at.clone(),
                outcome: question_outcome(),
            },
            MessageKind::ReviewQuestion => MessagePayload::ReviewQuestion {
                body: self.body.clone(),
                round_key: self.round_key.clone(),
                default_action: self.default_action.clone(),
                deadline_at: self.deadline_at.clone(),
                outcome: question_outcome(),
            },
            MessageKind::InterfaceProposal => MessagePayload::InterfaceProposal {
                body: self.body.clone(),
                default_action: self.default_action.clone(),
                deadline_at: self.deadline_at.clone(),
                outcome: question_outcome(),
            },
            MessageKind::Broadcast => MessagePayload::Broadcast {
                body: self.body.clone(),
                expires_at: self.deadline_at.clone(),
            },
            MessageKind::FileClaim => MessagePayload::FileClaim {
                body: self.body.clone(),
                lease_resource: self.lease_resource.clone(),
                lease_id: self.lease_id.clone(),
            },
            MessageKind::Handoff => MessagePayload::Handoff {
                body: self.body.clone(),
                picked_up_by_task: self.picked_up_by_task.clone(),
                picked_up_by_actor: self.picked_up_by_actor.clone(),
                picked_up_at: self.picked_up_at.clone(),
            },
        }
    }
}

#[derive(Debug, Clone)]
pub struct SendTellInput {
    pub to_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub body: String,
    pub urgent: bool,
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
    pub urgent: bool,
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
    pub urgent: bool,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct AnswerMessageInput {
    pub message_id: String,
    pub actor: String,
    pub answer: String,
    pub urgent: bool,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone)]
pub struct BroadcastInput {
    pub plan_task_id: String,
    pub from_task_id: Option<String>,
    pub from_actor: String,
    pub body: String,
    pub ttl_seconds: Option<i64>,
    pub urgent: bool,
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

/// Rich checkpoint state optionally captured into a `handoff` message's
/// metadata (T3.4) so `dispatch --from-handoff <msg-id>` can bootstrap a
/// continuation pane directly from the exact stopping point.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct HandoffCheckpoint {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub head_sha: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worktree_path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diffstat: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub untracked_files: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wip_patch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wip_patch_sha256: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub wip_patch_truncated: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub failing_tests: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub receipt_ids: Vec<String>,
}

impl HandoffCheckpoint {
    pub fn is_empty(&self) -> bool {
        self.branch.is_none()
            && self.head_sha.is_none()
            && self.worktree_path.is_none()
            && self.diffstat.is_none()
            && self.untracked_files.is_empty()
            && self.wip_patch.is_none()
            && self.failing_tests.is_empty()
            && self.receipt_ids.is_empty()
    }

    /// Extracts rich checkpoint metadata from a `handoff` [`Message`].
    pub fn from_message(msg: &Message) -> Option<Self> {
        if msg.kind != MessageKind::Handoff {
            return None;
        }
        let meta = msg.metadata.as_object()?;
        let opt_str = |key: &str| {
            meta.get(key)
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
        };
        let str_list = |key: &str| -> Vec<String> {
            meta.get(key)
                .and_then(Value::as_array)
                .map(|arr| {
                    arr.iter()
                        .filter_map(Value::as_str)
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                        .map(ToString::to_string)
                        .collect()
                })
                .unwrap_or_default()
        };
        Some(Self {
            branch: opt_str("branch"),
            head_sha: opt_str("head_sha"),
            worktree_path: opt_str("worktree_path"),
            diffstat: meta
                .get("diffstat")
                .and_then(Value::as_str)
                .filter(|s| !s.trim().is_empty())
                .map(ToString::to_string),
            untracked_files: str_list("untracked_files"),
            wip_patch: meta
                .get("wip_patch")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string),
            wip_patch_sha256: opt_str("wip_patch_sha256"),
            wip_patch_truncated: meta
                .get("wip_patch_truncated")
                .and_then(Value::as_bool)
                .unwrap_or(false),
            failing_tests: str_list("failing_tests"),
            receipt_ids: str_list("receipt_ids"),
        })
    }
}

/// Summary of how a handoff checkpoint was applied to a continuation worktree
/// during `dispatch --from-handoff <msg-id>`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct HandoffResumeStatus {
    pub handoff_message_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_branch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_head_sha: Option<String>,
    pub wip_patch_applied: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub wip_patch_note: String,
    pub picked_up: bool,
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
    pub checkpoint: Option<HandoffCheckpoint>,
    pub within_seconds: Option<i64>,
    pub urgent: bool,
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

/// Harness client identifier for `quartermaster msg hook`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum HookClient {
    Claude,
    Codex,
    Agy,
}

impl HookClient {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Claude => "claude",
            Self::Codex => "codex",
            Self::Agy => "agy",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "claude" | "claude-code" => Ok(Self::Claude),
            "codex" => Ok(Self::Codex),
            "agy" | "antigravity" => Ok(Self::Agy),
            other => Err(DomainError::InvalidInput(format!(
                "unsupported hook client {other:?}; expected claude, codex, or agy"
            ))),
        }
    }
}

/// Harness lifecycle hook event for `quartermaster msg hook`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum HookEvent {
    PreToolUse,
    PostToolUse,
    PreInvocation,
}

impl HookEvent {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::PreToolUse => "pre-tool-use",
            Self::PostToolUse => "post-tool-use",
            Self::PreInvocation => "pre-invocation",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "pre-tool-use" | "pretooluse" => Ok(Self::PreToolUse),
            "post-tool-use" | "posttooluse" => Ok(Self::PostToolUse),
            "pre-invocation" | "preinvocation" => Ok(Self::PreInvocation),
            other => Err(DomainError::InvalidInput(format!(
                "unsupported hook event {other:?}; expected pre-tool-use, post-tool-use, or pre-invocation"
            ))),
        }
    }

    /// `PreToolUse` only intercepts urgent messages (to deny the tool call);
    /// `PostToolUse` and `PreInvocation` drain both normal and urgent messages.
    pub fn is_urgent_only(&self) -> bool {
        matches!(self, Self::PreToolUse)
    }
}

/// Reports whether a Herdr agent kind supports hook-driven mid-turn steering,
/// so `working` panes can skip terminal-paste doorbells and rely on hooks.
pub fn is_hook_steerable_agent_kind(agent: &str) -> bool {
    matches!(
        agent.trim().to_ascii_lowercase().as_str(),
        "claude" | "codex" | "agy"
    )
}

/// Urgency level encoded inside `<state_dir>/inbox-dirty/<task_id>`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum InboxDirtyLevel {
    Normal,
    Urgent,
}

impl InboxDirtyLevel {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Normal => INBOX_DIRTY_NORMAL,
            Self::Urgent => INBOX_DIRTY_URGENT,
        }
    }

    pub fn parse(raw: &str) -> Option<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            INBOX_DIRTY_URGENT => Some(Self::Urgent),
            INBOX_DIRTY_NORMAL | "" => Some(Self::Normal),
            _ => Some(Self::Normal),
        }
    }

    /// Upgrades an existing dirty level with an incoming message's urgency.
    pub fn merge(existing: Option<Self>, incoming: Self) -> Self {
        match (existing, incoming) {
            (Some(Self::Urgent), _) | (_, Self::Urgent) => Self::Urgent,
            _ => Self::Normal,
        }
    }
}

/// Single message or question-answer item drained by a mid-turn hook.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct SteerItem {
    pub message_id: String,
    pub kind: MessageKind,
    #[serde(default, skip_serializing_if = "is_false")]
    pub is_answer: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub urgent: bool,
    pub from_label: String,
    pub to_task_id: String,
    pub body: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub default_action: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deadline_at: Option<String>,
    pub created_at: String,
}

/// Result of atomically draining undelivered hook messages for a task.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct SteerDrainResult {
    pub task_id: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub items: Vec<SteerItem>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub has_urgent: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub remaining_pending: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub remaining_has_urgent: bool,
}

/// Wire output emitted to stdout by `quartermaster msg hook`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HookRenderOutput {
    pub stdout: Option<String>,
    pub denied: bool,
    pub injected: bool,
}

/// Returns the fail-open no-op stdout payload for `(client, event)`.
pub fn render_hook_noop(client: HookClient, event: HookEvent) -> HookRenderOutput {
    let stdout = match (client, event) {
        (HookClient::Agy, HookEvent::PreToolUse) => Some("{\"decision\":\"allow\"}".to_string()),
        (HookClient::Agy, HookEvent::PreInvocation | HookEvent::PostToolUse) => {
            Some("{}".to_string())
        }
        (HookClient::Claude | HookClient::Codex, _) => None,
    };
    HookRenderOutput {
        stdout,
        denied: false,
        injected: false,
    }
}

/// Formats drained mid-turn messages into a concise, bounded steering block.
pub fn render_steer_context(items: &[SteerItem]) -> String {
    if items.is_empty() {
        return String::new();
    }
    let any_urgent = items.iter().any(|i| i.urgent);
    let mut out = String::new();
    if any_urgent {
        out.push_str("[QUARTERMASTER URGENT STEER — STOP AND READ BEFORE CONTINUING]\n");
    } else {
        out.push_str("[QUARTERMASTER MID-TURN MESSAGE]\n");
    }

    for item in items {
        let label = if item.is_answer {
            match item.kind {
                MessageKind::ReviewQuestion => "review answer",
                MessageKind::InterfaceProposal => "interface response",
                _ => "answer",
            }
        } else {
            match item.kind {
                MessageKind::Question => "question",
                MessageKind::ReviewQuestion => "review question",
                MessageKind::Broadcast => "broadcast",
                MessageKind::Handoff => "handoff",
                MessageKind::InterfaceProposal => "interface proposal",
                MessageKind::Tell | MessageKind::FileClaim => "message",
            }
        };
        let urgency_tag = if item.urgent { "[URGENT] " } else { "" };
        let body_chars = item.body.chars().count();
        let (body, truncated) = if body_chars > STEER_MAX_ITEM_BODY_CHARS {
            (
                item.body
                    .chars()
                    .take(STEER_MAX_ITEM_BODY_CHARS)
                    .collect::<String>(),
                true,
            )
        } else {
            (item.body.clone(), false)
        };

        let mut entry = format!(
            "- {urgency_tag}{label} {} from {}:\n  {}\n",
            item.message_id, item.from_label, body
        );
        if truncated {
            entry.push_str(&format!(
                "  (truncated; run `quartermaster msg show {}` for full text)\n",
                item.message_id
            ));
        }
        if !item.is_answer
            && matches!(
                item.kind,
                MessageKind::Question
                    | MessageKind::ReviewQuestion
                    | MessageKind::InterfaceProposal
            )
        {
            if let Some(ref deadline) = item.deadline_at {
                entry.push_str(&format!(
                    "  Default if unanswered by {deadline}: {}\n",
                    item.default_action
                ));
            }
            entry.push_str(&format!(
                "  Reply with: quartermaster msg answer {} \"<your answer>\"\n",
                item.message_id
            ));
        } else if !item.is_answer && item.kind == MessageKind::Tell {
            entry.push_str(&format!(
                "  Acknowledge with: quartermaster msg ack {}\n",
                item.message_id
            ));
        }

        if out.chars().count() + entry.chars().count() > STEER_MAX_TOTAL_CHARS {
            out.push_str(
                "- (additional pending messages omitted; run `quartermaster msg list` or `quartermaster prime`)\n",
            );
            break;
        }
        out.push_str(&entry);
    }

    out.trim_end().to_string()
}

/// Renders the exact harness-specific JSON stdout payload for `(client, event)`.
pub fn render_hook_output(
    client: HookClient,
    event: HookEvent,
    result: &SteerDrainResult,
) -> HookRenderOutput {
    render_hook_output_with_warning(client, event, result, None)
}

/// Renders the harness-specific JSON stdout payload for `(client, event)`,
/// optionally combining a local loop-guard warning (`[QUARTERMASTER LOOP GUARD]`)
/// with any drained sibling messages.
pub fn render_hook_output_with_warning(
    client: HookClient,
    event: HookEvent,
    result: &SteerDrainResult,
    loop_guard_warning: Option<&str>,
) -> HookRenderOutput {
    let warning = loop_guard_warning.map(str::trim).filter(|s| !s.is_empty());

    if result.items.is_empty() && warning.is_none() {
        return render_hook_noop(client, event);
    }

    match (client, event) {
        (HookClient::Agy, HookEvent::PreToolUse) => {
            let urgent: Vec<SteerItem> =
                result.items.iter().filter(|i| i.urgent).cloned().collect();
            if urgent.is_empty() {
                if let Some(warn) = warning {
                    let payload = serde_json::json!({
                        "decision": "deny",
                        "reason": warn,
                    });
                    return HookRenderOutput {
                        stdout: Some(payload.to_string()),
                        denied: true,
                        injected: true,
                    };
                }
                return render_hook_noop(client, event);
            }
            let mut text = render_steer_context(&urgent);
            if let Some(warn) = warning {
                text.push_str("\n\n");
                text.push_str(warn);
            }
            let payload = serde_json::json!({
                "decision": "deny",
                "reason": text,
            });
            HookRenderOutput {
                stdout: Some(payload.to_string()),
                denied: true,
                injected: true,
            }
        }
        (HookClient::Claude | HookClient::Codex, HookEvent::PreToolUse) => {
            let urgent: Vec<SteerItem> =
                result.items.iter().filter(|i| i.urgent).cloned().collect();
            if urgent.is_empty() {
                return render_hook_noop(client, event);
            }
            let mut text = render_steer_context(&urgent);
            if let Some(warn) = warning {
                text.push_str("\n\n");
                text.push_str(warn);
            }
            let payload = serde_json::json!({
                "hookSpecificOutput": {
                    "hookEventName": "PreToolUse",
                    "permissionDecision": "deny",
                    "permissionDecisionReason": text,
                }
            });
            HookRenderOutput {
                stdout: Some(payload.to_string()),
                denied: true,
                injected: true,
            }
        }
        (HookClient::Claude | HookClient::Codex, HookEvent::PostToolUse) => {
            let mut text = render_steer_context(&result.items);
            if let Some(warn) = warning {
                if !text.is_empty() {
                    text.push_str("\n\n");
                }
                text.push_str(warn);
            }
            if text.is_empty() {
                return render_hook_noop(client, event);
            }
            let payload = serde_json::json!({
                "hookSpecificOutput": {
                    "hookEventName": "PostToolUse",
                    "additionalContext": text,
                }
            });
            HookRenderOutput {
                stdout: Some(payload.to_string()),
                denied: false,
                injected: true,
            }
        }
        (HookClient::Agy, HookEvent::PreInvocation) => {
            let mut text = render_steer_context(&result.items);
            if let Some(warn) = warning {
                if !text.is_empty() {
                    text.push_str("\n\n");
                }
                text.push_str(warn);
            }
            if text.is_empty() {
                return render_hook_noop(client, event);
            }
            let payload = serde_json::json!({
                "injectSteps": [
                    {
                        "systemMessage": {
                            "systemMessage": text,
                        }
                    }
                ]
            });
            HookRenderOutput {
                stdout: Some(payload.to_string()),
                denied: false,
                injected: true,
            }
        }
        // Unsupported (client, event) combinations fail open cleanly.
        (HookClient::Agy, HookEvent::PostToolUse)
        | (HookClient::Claude | HookClient::Codex, HookEvent::PreInvocation) => {
            render_hook_noop(client, event)
        }
    }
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
            project_effective_state(
                MessageKind::Question,
                MessageState::Open,
                Some(t0),
                false,
                t1
            ),
            (MessageState::Defaulted, true)
        );
        assert_eq!(
            project_effective_state(
                MessageKind::Question,
                MessageState::Open,
                Some(t1),
                false,
                t0
            ),
            (MessageState::Open, false)
        );
        assert_eq!(
            project_effective_state(
                MessageKind::ReviewQuestion,
                MessageState::Open,
                Some(t1),
                true,
                t0
            ),
            (MessageState::Defaulted, true)
        );
        assert_eq!(
            project_effective_state(
                MessageKind::Broadcast,
                MessageState::Open,
                Some(t0),
                false,
                t1
            ),
            (MessageState::Expired, true)
        );
        assert_eq!(
            project_effective_state(
                MessageKind::Handoff,
                MessageState::Open,
                Some(t0),
                false,
                t1
            ),
            (MessageState::Expired, true)
        );
        assert_eq!(
            project_effective_state(MessageKind::Tell, MessageState::Open, None, false, t1),
            (MessageState::Open, false)
        );
    }

    fn sample_steer_item(urgent: bool) -> SteerItem {
        SteerItem {
            message_id: "msg-0123456789ab".to_string(),
            kind: MessageKind::Tell,
            is_answer: false,
            urgent,
            from_label: "tj".to_string(),
            to_task_id: "t-abc123".to_string(),
            body: "Stop and switch to staging first".to_string(),
            default_action: String::new(),
            deadline_at: None,
            created_at: "2026-12-23T23:30:00Z".to_string(),
        }
    }

    #[test]
    fn hook_noop_outputs_match_harness_contracts() {
        let agy_pre = render_hook_noop(HookClient::Agy, HookEvent::PreToolUse);
        let parsed: Value = serde_json::from_str(agy_pre.stdout.as_deref().unwrap()).unwrap();
        assert_eq!(parsed["decision"], "allow");
        assert!(!agy_pre.denied && !agy_pre.injected);

        let agy_inv = render_hook_noop(HookClient::Agy, HookEvent::PreInvocation);
        let parsed: Value = serde_json::from_str(agy_inv.stdout.as_deref().unwrap()).unwrap();
        assert_eq!(parsed, serde_json::json!({}));

        assert!(render_hook_noop(HookClient::Claude, HookEvent::PreToolUse)
            .stdout
            .is_none());
        assert!(render_hook_noop(HookClient::Codex, HookEvent::PostToolUse)
            .stdout
            .is_none());
    }

    #[test]
    fn hook_render_pre_tool_use_denies_only_for_urgent_items() {
        let normal_only = SteerDrainResult {
            task_id: "t-abc123".to_string(),
            items: vec![sample_steer_item(false)],
            has_urgent: false,
            remaining_pending: false,
            remaining_has_urgent: false,
        };
        let agy_normal = render_hook_output(HookClient::Agy, HookEvent::PreToolUse, &normal_only);
        assert!(!agy_normal.denied);
        assert_eq!(
            serde_json::from_str::<Value>(agy_normal.stdout.as_deref().unwrap()).unwrap()
                ["decision"],
            "allow"
        );
        assert!(
            render_hook_output(HookClient::Claude, HookEvent::PreToolUse, &normal_only)
                .stdout
                .is_none()
        );

        let urgent = SteerDrainResult {
            task_id: "t-abc123".to_string(),
            items: vec![sample_steer_item(true)],
            has_urgent: true,
            remaining_pending: false,
            remaining_has_urgent: false,
        };
        for client in [HookClient::Claude, HookClient::Codex] {
            let out = render_hook_output(client, HookEvent::PreToolUse, &urgent);
            assert!(out.denied && out.injected);
            let parsed: Value = serde_json::from_str(out.stdout.as_deref().unwrap()).unwrap();
            assert_eq!(parsed["hookSpecificOutput"]["hookEventName"], "PreToolUse");
            assert_eq!(parsed["hookSpecificOutput"]["permissionDecision"], "deny");
            let reason = parsed["hookSpecificOutput"]["permissionDecisionReason"]
                .as_str()
                .unwrap();
            assert!(reason.contains("QUARTERMASTER URGENT STEER"));
            assert!(reason.contains("Stop and switch to staging first"));
        }

        let agy_out = render_hook_output(HookClient::Agy, HookEvent::PreToolUse, &urgent);
        assert!(agy_out.denied && agy_out.injected);
        let agy_val: Value = serde_json::from_str(agy_out.stdout.as_deref().unwrap()).unwrap();
        assert_eq!(agy_val["decision"], "deny");
        assert!(agy_val["reason"]
            .as_str()
            .unwrap()
            .contains("Stop and switch to staging first"));
    }

    #[test]
    fn hook_render_post_tool_use_and_pre_invocation_inject_context() {
        let res = SteerDrainResult {
            task_id: "t-abc123".to_string(),
            items: vec![sample_steer_item(false)],
            has_urgent: false,
            remaining_pending: false,
            remaining_has_urgent: false,
        };
        for client in [HookClient::Claude, HookClient::Codex] {
            let out = render_hook_output(client, HookEvent::PostToolUse, &res);
            assert!(!out.denied && out.injected);
            let parsed: Value = serde_json::from_str(out.stdout.as_deref().unwrap()).unwrap();
            assert_eq!(parsed["hookSpecificOutput"]["hookEventName"], "PostToolUse");
            let ctx = parsed["hookSpecificOutput"]["additionalContext"]
                .as_str()
                .unwrap();
            assert!(ctx.contains("QUARTERMASTER MID-TURN MESSAGE"));
            assert!(ctx.contains("msg-0123456789ab"));
        }

        let agy_out = render_hook_output(HookClient::Agy, HookEvent::PreInvocation, &res);
        assert!(!agy_out.denied && agy_out.injected);
        let parsed: Value = serde_json::from_str(agy_out.stdout.as_deref().unwrap()).unwrap();
        let sys_msg = parsed["injectSteps"][0]["systemMessage"]["systemMessage"]
            .as_str()
            .unwrap();
        assert!(sys_msg.contains("Stop and switch to staging first"));
    }

    #[test]
    fn dirty_level_merge_and_hook_steerable_agent_kinds() {
        assert_eq!(
            InboxDirtyLevel::merge(None, InboxDirtyLevel::Normal),
            InboxDirtyLevel::Normal
        );
        assert_eq!(
            InboxDirtyLevel::merge(Some(InboxDirtyLevel::Normal), InboxDirtyLevel::Urgent),
            InboxDirtyLevel::Urgent
        );
        assert_eq!(
            InboxDirtyLevel::merge(Some(InboxDirtyLevel::Urgent), InboxDirtyLevel::Normal),
            InboxDirtyLevel::Urgent
        );
        assert!(is_hook_steerable_agent_kind("claude"));
        assert!(is_hook_steerable_agent_kind("codex"));
        assert!(is_hook_steerable_agent_kind("agy"));
        assert!(!is_hook_steerable_agent_kind("pi"));
    }
}
