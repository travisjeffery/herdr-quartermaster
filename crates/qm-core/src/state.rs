//! Exhaustive domain state enums, unified [`HerdrAgentState`], and the pure
//! [`transition_task`] state-machine kernel for Quartermaster.
//!
//! All types serialize and deserialize as their exact canonical wire strings so
//! Postgres rows, JSON CLI output, and `qm-compat` remain 100% wire-compatible
//! while giving Rust callers compile-time exhaustiveness checking.

use std::fmt;
use std::str::FromStr;
use std::time::{Duration, SystemTime};

use serde::{Deserialize, Serialize};

use crate::close::{
    VERDICT_KIND_ATTESTED, VERDICT_KIND_LEGACY_IMPORT, VERDICT_KIND_OPERATOR, VERDICT_KIND_VERIFIED,
};
use crate::error::DomainError;
use crate::messages::{
    MSG_KIND_BROADCAST, MSG_KIND_FILE_CLAIM, MSG_KIND_HANDOFF, MSG_KIND_INTERFACE_PROPOSAL,
    MSG_KIND_QUESTION, MSG_KIND_REVIEW_QUESTION, MSG_KIND_TELL, MSG_STATE_ACKNOWLEDGED,
    MSG_STATE_ANSWERED, MSG_STATE_DEFAULTED, MSG_STATE_EXPIRED, MSG_STATE_GRANTED, MSG_STATE_OPEN,
    MSG_STATE_PICKED_UP, MSG_STATE_WITHDRAWN,
};
use crate::models::{
    DEP_BLOCKS, DEP_DISCOVERED_FROM, DEP_RELATED, LEASE_STATE_EXPIRED, LEASE_STATE_HELD,
    LEASE_STATE_RELEASED, TASK_KIND_COUNCIL_HELPER, TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER,
};
use crate::review::{
    ESCALATION_AWAITING_ATTESTATION, REVIEW_STATE_CAN_MERGE, REVIEW_STATE_CHANGES_REQUESTED,
    REVIEW_STATE_ESCALATED, REVIEW_STATE_PENDING, REVIEW_VERDICT_CANNOT_MERGE,
    REVIEW_VERDICT_CAN_MERGE, ROUTE_RESULT_ATTESTED_CLOSED, ROUTE_RESULT_AWAITING_ATTESTATION,
    ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_ESCALATED_MAX_ROUNDS,
    ROUTE_RESULT_STANDING_FAILURE, ROUTE_RESULT_VERIFIED_CLOSED, ROUTE_RESULT_WEAK_CRITERIA,
};

/// Route result recorded when an operator closes a task with an open review loop.
pub const ROUTE_RESULT_OPERATOR_CLOSED: &str = "operator_closed";

macro_rules! impl_str_compat {
    ($ty:ty) => {
        impl fmt::Display for $ty {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str(self.as_str())
            }
        }

        impl AsRef<str> for $ty {
            fn as_ref(&self) -> &str {
                self.as_str()
            }
        }

        impl PartialEq<str> for $ty {
            fn eq(&self, other: &str) -> bool {
                self.as_str() == other
            }
        }

        impl PartialEq<&str> for $ty {
            fn eq(&self, other: &&str) -> bool {
                self.as_str() == *other
            }
        }

        impl PartialEq<String> for $ty {
            fn eq(&self, other: &String) -> bool {
                self.as_str() == other.as_str()
            }
        }

        impl PartialEq<$ty> for &str {
            fn eq(&self, other: &$ty) -> bool {
                *self == other.as_str()
            }
        }

        impl PartialEq<$ty> for String {
            fn eq(&self, other: &$ty) -> bool {
                self.as_str() == other.as_str()
            }
        }
    };
}

// ---------------------------------------------------------------------------
// Core exhaustive lifecycle enums
// ---------------------------------------------------------------------------

/// Task lifecycle status (`qm.tasks.status`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TaskStatus {
    Open,
    InProgress,
    Blocked,
    NeedsMe,
    Closed,
}

impl TaskStatus {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Open => "open",
            Self::InProgress => "in_progress",
            Self::Blocked => "blocked",
            Self::NeedsMe => "needs_me",
            Self::Closed => "closed",
        }
    }

    pub const fn is_closed(self) -> bool {
        matches!(self, Self::Closed)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "open" => Ok(Self::Open),
            "in_progress" => Ok(Self::InProgress),
            "blocked" => Ok(Self::Blocked),
            "needs_me" => Ok(Self::NeedsMe),
            "closed" => Ok(Self::Closed),
            other => Err(DomainError::InvalidStatus(other.to_string())),
        }
    }

    /// Parses a user-writable status for `set_status`, refusing `closed`
    /// (verdict required) and `paused` (replaced by task holds).
    pub fn parse_writable(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "closed" => Err(DomainError::CloseNotSupported),
            "paused" => Err(DomainError::PausedRemoved),
            other => Self::parse(other),
        }
    }
}

impl FromStr for TaskStatus {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(TaskStatus);

/// Task classification (`qm.tasks.task_kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TaskKind {
    Task,
    InternalReviewHelper,
    InternalCouncilHelper,
}

impl TaskKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Task => TASK_KIND_DEFAULT,
            Self::InternalReviewHelper => TASK_KIND_REVIEW_HELPER,
            Self::InternalCouncilHelper => TASK_KIND_COUNCIL_HELPER,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            TASK_KIND_DEFAULT => Ok(Self::Task),
            TASK_KIND_REVIEW_HELPER => Ok(Self::InternalReviewHelper),
            TASK_KIND_COUNCIL_HELPER => Ok(Self::InternalCouncilHelper),
            other => Err(DomainError::InvalidInput(format!(
                "invalid task_kind {other:?}"
            ))),
        }
    }
}

impl FromStr for TaskKind {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(TaskKind);

/// Dependency edge type (`qm.task_dependencies.dep_type`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum DepType {
    #[serde(rename = "blocks")]
    Blocks,
    #[serde(rename = "related")]
    Related,
    #[serde(rename = "discovered-from")]
    DiscoveredFrom,
}

impl DepType {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Blocks => DEP_BLOCKS,
            Self::Related => DEP_RELATED,
            Self::DiscoveredFrom => DEP_DISCOVERED_FROM,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            DEP_BLOCKS => Ok(Self::Blocks),
            DEP_RELATED => Ok(Self::Related),
            DEP_DISCOVERED_FROM => Ok(Self::DiscoveredFrom),
            other => Err(DomainError::InvalidInput(format!(
                "invalid dep_type {other:?}"
            ))),
        }
    }
}

impl FromStr for DepType {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(DepType);

/// Lease lifecycle state (`qm.leases.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LeaseState {
    Held,
    Released,
    Expired,
}

impl LeaseState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Held => LEASE_STATE_HELD,
            Self::Released => LEASE_STATE_RELEASED,
            Self::Expired => LEASE_STATE_EXPIRED,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            LEASE_STATE_HELD => Ok(Self::Held),
            LEASE_STATE_RELEASED => Ok(Self::Released),
            LEASE_STATE_EXPIRED => Ok(Self::Expired),
            other => Err(DomainError::InvalidInput(format!(
                "invalid lease state {other:?}"
            ))),
        }
    }
}

impl FromStr for LeaseState {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(LeaseState);

/// Outcome returned by lease acquire/renew/release operations.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LeaseOutcome {
    Acquired,
    AlreadyHeld,
    Renewed,
    Released,
    AlreadyEnded,
}

impl LeaseOutcome {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Acquired => "acquired",
            Self::AlreadyHeld => "already_held",
            Self::Renewed => "renewed",
            Self::Released => "released",
            Self::AlreadyEnded => "already_ended",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "acquired" => Ok(Self::Acquired),
            "already_held" => Ok(Self::AlreadyHeld),
            "renewed" => Ok(Self::Renewed),
            "released" => Ok(Self::Released),
            "already_ended" => Ok(Self::AlreadyEnded),
            other => Err(DomainError::InvalidInput(format!(
                "invalid lease outcome {other:?}"
            ))),
        }
    }
}

impl FromStr for LeaseOutcome {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(LeaseOutcome);

/// Close verdict kind (`qm.close_verdicts.kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum VerdictKind {
    Verified,
    Attested,
    Operator,
    LegacyImport,
}

impl VerdictKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Verified => VERDICT_KIND_VERIFIED,
            Self::Attested => VERDICT_KIND_ATTESTED,
            Self::Operator => VERDICT_KIND_OPERATOR,
            Self::LegacyImport => VERDICT_KIND_LEGACY_IMPORT,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            VERDICT_KIND_VERIFIED => Ok(Self::Verified),
            VERDICT_KIND_ATTESTED => Ok(Self::Attested),
            VERDICT_KIND_OPERATOR => Ok(Self::Operator),
            VERDICT_KIND_LEGACY_IMPORT => Ok(Self::LegacyImport),
            other => Err(DomainError::InvalidInput(format!(
                "invalid close verdict kind {other:?}"
            ))),
        }
    }
}

impl FromStr for VerdictKind {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(VerdictKind);

/// Structured reason why a review loop entered `escalated`, replacing prose
/// matching against [`ESCALATION_AWAITING_ATTESTATION`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum EscalationReason {
    AwaitingAttestation,
    MaxRoundsReached,
    Other,
}

impl EscalationReason {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::AwaitingAttestation => "awaiting_attestation",
            Self::MaxRoundsReached => "max_rounds_reached",
            Self::Other => "other",
        }
    }

    pub fn parse_opt(raw: &str) -> Result<Option<Self>, DomainError> {
        match raw.trim() {
            "" => Ok(None),
            "awaiting_attestation" => Ok(Some(Self::AwaitingAttestation)),
            "max_rounds_reached" => Ok(Some(Self::MaxRoundsReached)),
            "other" => Ok(Some(Self::Other)),
            other => Err(DomainError::InvalidInput(format!(
                "invalid escalation_reason {other:?}"
            ))),
        }
    }

    /// Backwards-compatible fallback used only when importing legacy rows that
    /// predate the structured `escalation_reason` column.
    pub fn infer_from_legacy_why(state: ReviewLoopStatus, escalated_why: &str) -> Option<Self> {
        if state != ReviewLoopStatus::Escalated {
            return None;
        }
        let why = escalated_why.trim();
        if why == ESCALATION_AWAITING_ATTESTATION {
            Some(Self::AwaitingAttestation)
        } else if why.starts_with("round cap") {
            Some(Self::MaxRoundsReached)
        } else {
            Some(Self::Other)
        }
    }
}

impl_str_compat!(EscalationReason);

/// Stored review loop state (`qm.review_loops.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum ReviewLoopStatus {
    #[serde(rename = "")]
    Uninitialized,
    #[serde(rename = "pending")]
    Pending,
    #[serde(rename = "can_merge")]
    CanMerge,
    #[serde(rename = "changes_requested")]
    ChangesRequested,
    #[serde(rename = "escalated")]
    Escalated,
}

impl ReviewLoopStatus {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Uninitialized => "",
            Self::Pending => REVIEW_STATE_PENDING,
            Self::CanMerge => REVIEW_STATE_CAN_MERGE,
            Self::ChangesRequested => REVIEW_STATE_CHANGES_REQUESTED,
            Self::Escalated => REVIEW_STATE_ESCALATED,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "" => Ok(Self::Uninitialized),
            REVIEW_STATE_PENDING => Ok(Self::Pending),
            REVIEW_STATE_CAN_MERGE => Ok(Self::CanMerge),
            REVIEW_STATE_CHANGES_REQUESTED => Ok(Self::ChangesRequested),
            REVIEW_STATE_ESCALATED => Ok(Self::Escalated),
            other => Err(DomainError::InvalidInput(format!(
                "invalid review loop state {other:?}"
            ))),
        }
    }
}

impl FromStr for ReviewLoopStatus {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(ReviewLoopStatus);

/// Algebraic domain state of a review loop combining status, round, and
/// structured [`EscalationReason`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum ReviewLoopState {
    Uninitialized,
    Pending {
        round: i32,
    },
    ChangesRequested {
        round: i32,
    },
    Escalated {
        round: i32,
        reason: EscalationReason,
    },
    CanMerge {
        round: i32,
    },
}

impl ReviewLoopState {
    pub fn from_parts(
        status: ReviewLoopStatus,
        round: i32,
        reason: Option<EscalationReason>,
        legacy_why: &str,
    ) -> Self {
        match status {
            ReviewLoopStatus::Uninitialized => Self::Uninitialized,
            ReviewLoopStatus::Pending => Self::Pending { round },
            ReviewLoopStatus::ChangesRequested => Self::ChangesRequested { round },
            ReviewLoopStatus::Escalated => Self::Escalated {
                round,
                reason: reason.unwrap_or_else(|| {
                    EscalationReason::infer_from_legacy_why(status, legacy_why)
                        .unwrap_or(EscalationReason::Other)
                }),
            },
            ReviewLoopStatus::CanMerge => Self::CanMerge { round },
        }
    }

    pub const fn is_awaiting_attestation(self) -> bool {
        matches!(
            self,
            Self::Escalated {
                reason: EscalationReason::AwaitingAttestation,
                ..
            }
        )
    }
}

/// Review round verdict (`qm.review_rounds.verdict`).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum ReviewVerdict {
    #[default]
    #[serde(rename = "")]
    Pending,
    #[serde(rename = "can_merge")]
    CanMerge,
    #[serde(rename = "cannot_merge")]
    CannotMerge,
}

impl ReviewVerdict {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Pending => "",
            Self::CanMerge => REVIEW_VERDICT_CAN_MERGE,
            Self::CannotMerge => REVIEW_VERDICT_CANNOT_MERGE,
        }
    }

    pub const fn is_empty(&self) -> bool {
        matches!(self, Self::Pending)
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "" => Ok(Self::Pending),
            REVIEW_VERDICT_CAN_MERGE => Ok(Self::CanMerge),
            REVIEW_VERDICT_CANNOT_MERGE => Ok(Self::CannotMerge),
            other => Err(DomainError::InvalidInput(format!(
                "invalid review verdict {other:?}"
            ))),
        }
    }
}

impl FromStr for ReviewVerdict {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(ReviewVerdict);

/// Known routing outcomes recorded on `qm.review_rounds.route_result`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum ReviewRouteResult {
    #[serde(rename = "")]
    Unrouted,
    #[serde(rename = "verified_closed")]
    VerifiedClosed,
    #[serde(rename = "attested_closed")]
    AttestedClosed,
    #[serde(rename = "operator_closed")]
    OperatorClosed,
    #[serde(rename = "changes_requested")]
    ChangesRequested,
    #[serde(rename = "awaiting_operator_attestation")]
    AwaitingOperatorAttestation,
    #[serde(rename = "standing_failure_holds")]
    StandingFailureHolds,
    #[serde(rename = "weak_criteria")]
    WeakCriteria,
    #[serde(rename = "escalated_max_rounds")]
    EscalatedMaxRounds,
}

impl ReviewRouteResult {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Unrouted => "",
            Self::VerifiedClosed => ROUTE_RESULT_VERIFIED_CLOSED,
            Self::AttestedClosed => ROUTE_RESULT_ATTESTED_CLOSED,
            Self::OperatorClosed => ROUTE_RESULT_OPERATOR_CLOSED,
            Self::ChangesRequested => ROUTE_RESULT_CHANGES_REQUESTED,
            Self::AwaitingOperatorAttestation => ROUTE_RESULT_AWAITING_ATTESTATION,
            Self::StandingFailureHolds => ROUTE_RESULT_STANDING_FAILURE,
            Self::WeakCriteria => ROUTE_RESULT_WEAK_CRITERIA,
            Self::EscalatedMaxRounds => ROUTE_RESULT_ESCALATED_MAX_ROUNDS,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "" => Ok(Self::Unrouted),
            ROUTE_RESULT_VERIFIED_CLOSED => Ok(Self::VerifiedClosed),
            ROUTE_RESULT_ATTESTED_CLOSED => Ok(Self::AttestedClosed),
            ROUTE_RESULT_OPERATOR_CLOSED => Ok(Self::OperatorClosed),
            ROUTE_RESULT_CHANGES_REQUESTED => Ok(Self::ChangesRequested),
            ROUTE_RESULT_AWAITING_ATTESTATION => Ok(Self::AwaitingOperatorAttestation),
            ROUTE_RESULT_STANDING_FAILURE => Ok(Self::StandingFailureHolds),
            ROUTE_RESULT_WEAK_CRITERIA => Ok(Self::WeakCriteria),
            ROUTE_RESULT_ESCALATED_MAX_ROUNDS => Ok(Self::EscalatedMaxRounds),
            other => Err(DomainError::InvalidInput(format!(
                "invalid review route_result {other:?}"
            ))),
        }
    }
}

impl_str_compat!(ReviewRouteResult);

/// Message kind (`qm.messages.kind`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MessageKind {
    Tell,
    Question,
    ReviewQuestion,
    Broadcast,
    FileClaim,
    Handoff,
    InterfaceProposal,
}

impl MessageKind {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Tell => MSG_KIND_TELL,
            Self::Question => MSG_KIND_QUESTION,
            Self::ReviewQuestion => MSG_KIND_REVIEW_QUESTION,
            Self::Broadcast => MSG_KIND_BROADCAST,
            Self::FileClaim => MSG_KIND_FILE_CLAIM,
            Self::Handoff => MSG_KIND_HANDOFF,
            Self::InterfaceProposal => MSG_KIND_INTERFACE_PROPOSAL,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            MSG_KIND_TELL => Ok(Self::Tell),
            MSG_KIND_QUESTION => Ok(Self::Question),
            MSG_KIND_REVIEW_QUESTION => Ok(Self::ReviewQuestion),
            MSG_KIND_BROADCAST => Ok(Self::Broadcast),
            MSG_KIND_FILE_CLAIM => Ok(Self::FileClaim),
            MSG_KIND_HANDOFF => Ok(Self::Handoff),
            MSG_KIND_INTERFACE_PROPOSAL => Ok(Self::InterfaceProposal),
            other => Err(DomainError::InvalidInput(format!(
                "invalid message kind {other:?}"
            ))),
        }
    }

    /// Reports whether `state` is a legal lifecycle state for this message kind
    /// (matches Postgres `CHECK` constraints in migration 0004).
    pub const fn allows_state(self, state: MessageState) -> bool {
        match self {
            Self::Tell => matches!(
                state,
                MessageState::Open | MessageState::Acknowledged | MessageState::Withdrawn
            ),
            Self::Question | Self::ReviewQuestion | Self::InterfaceProposal => matches!(
                state,
                MessageState::Open
                    | MessageState::Answered
                    | MessageState::Defaulted
                    | MessageState::Withdrawn
            ),
            Self::Broadcast => matches!(
                state,
                MessageState::Open | MessageState::Withdrawn | MessageState::Expired
            ),
            Self::FileClaim => matches!(
                state,
                MessageState::Granted | MessageState::Withdrawn | MessageState::Expired
            ),
            Self::Handoff => matches!(
                state,
                MessageState::Open
                    | MessageState::PickedUp
                    | MessageState::Withdrawn
                    | MessageState::Expired
            ),
        }
    }
}

impl FromStr for MessageKind {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(MessageKind);

/// Message lifecycle state (`qm.messages.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MessageState {
    Open,
    Acknowledged,
    Answered,
    Defaulted,
    Withdrawn,
    Granted,
    PickedUp,
    Expired,
}

impl MessageState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Open => MSG_STATE_OPEN,
            Self::Acknowledged => MSG_STATE_ACKNOWLEDGED,
            Self::Answered => MSG_STATE_ANSWERED,
            Self::Defaulted => MSG_STATE_DEFAULTED,
            Self::Withdrawn => MSG_STATE_WITHDRAWN,
            Self::Granted => MSG_STATE_GRANTED,
            Self::PickedUp => MSG_STATE_PICKED_UP,
            Self::Expired => MSG_STATE_EXPIRED,
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            MSG_STATE_OPEN => Ok(Self::Open),
            MSG_STATE_ACKNOWLEDGED => Ok(Self::Acknowledged),
            MSG_STATE_ANSWERED => Ok(Self::Answered),
            MSG_STATE_DEFAULTED => Ok(Self::Defaulted),
            MSG_STATE_WITHDRAWN => Ok(Self::Withdrawn),
            MSG_STATE_GRANTED => Ok(Self::Granted),
            MSG_STATE_PICKED_UP => Ok(Self::PickedUp),
            MSG_STATE_EXPIRED => Ok(Self::Expired),
            other => Err(DomainError::InvalidInput(format!(
                "invalid message state {other:?}"
            ))),
        }
    }
}

impl FromStr for MessageState {
    type Err = DomainError;
    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Self::parse(s)
    }
}

impl_str_compat!(MessageState);

/// Outcome of a question / review_question / interface_proposal message.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum QuestionOutcome {
    Open,
    Answered {
        answer_body: String,
        answered_by: String,
        answered_at: Option<String>,
    },
    Defaulted {
        late_answer_body: String,
        late_answered_by: String,
        late_answered_at: Option<String>,
    },
    Withdrawn,
}

/// Tagged domain view of a `qm.messages` row for exhaustive matching by kind.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MessagePayload {
    Tell {
        body: String,
    },
    Question {
        body: String,
        default_action: String,
        deadline_at: Option<String>,
        outcome: QuestionOutcome,
    },
    ReviewQuestion {
        body: String,
        round_key: String,
        default_action: String,
        deadline_at: Option<String>,
        outcome: QuestionOutcome,
    },
    InterfaceProposal {
        body: String,
        default_action: String,
        deadline_at: Option<String>,
        outcome: QuestionOutcome,
    },
    Broadcast {
        body: String,
        expires_at: Option<String>,
    },
    FileClaim {
        body: String,
        lease_resource: String,
        lease_id: String,
    },
    Handoff {
        body: String,
        picked_up_by_task: Option<String>,
        picked_up_by_actor: String,
        picked_up_at: Option<String>,
    },
}

/// Decision lifecycle state (`qm.decisions.state`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DecisionState {
    Open,
    Answered,
    Withdrawn,
    Expired,
}

impl DecisionState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Open => "open",
            Self::Answered => "answered",
            Self::Withdrawn => "withdrawn",
            Self::Expired => "expired",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim() {
            "open" => Ok(Self::Open),
            "answered" => Ok(Self::Answered),
            "withdrawn" => Ok(Self::Withdrawn),
            "expired" => Ok(Self::Expired),
            other => Err(DomainError::InvalidInput(format!(
                "invalid decision state {other:?}"
            ))),
        }
    }
}

impl_str_compat!(DecisionState);

// ---------------------------------------------------------------------------
// Unified Herdr agent state parser
// ---------------------------------------------------------------------------

/// Single canonical Herdr agent pane state used across cleanup, schedules,
/// review start, readiness probing, and doorbell routing.
///
/// Replaces the five inconsistent string parsers previously spread across
/// `qm-core`, `qm-herdr`, and `qm-cli`. In particular, [`Self::Unknown`] is
/// fail-safe: it blocks teardown (counts as live) and is NEVER treated as
/// [`Self::Working`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum HerdrAgentState {
    /// Launch is still pending (`launch_pending == true` or explicit starting status).
    Starting,
    /// Agent is actively executing.
    Working,
    /// Interactive session settled and idle.
    Idle,
    /// Interactive session finished its turn cleanly.
    Done,
    /// Agent is waiting on an approval/trust/tool prompt.
    Blocked,
    /// Stopped, failed, exited, dead, or no agent present.
    Exited,
    /// Unclassified or empty status — fail-safe: blocks teardown, NOT Working.
    Unknown,
}

impl HerdrAgentState {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Starting => "starting",
            Self::Working => "working",
            Self::Idle => "idle",
            Self::Done => "done",
            Self::Blocked => "blocked",
            Self::Exited => "exited",
            Self::Unknown => "unknown",
        }
    }

    /// Parses an optional Herdr `agent_status` string into [`HerdrAgentState`].
    pub fn from_status(raw: Option<&str>) -> Self {
        Self::parse(raw, None, None)
    }

    /// Parses Herdr `agent.get` status + readiness flags into [`HerdrAgentState`].
    pub fn parse(
        raw: Option<&str>,
        _interactive_ready: Option<bool>,
        launch_pending: Option<bool>,
    ) -> Self {
        if launch_pending == Some(true) {
            return Self::Starting;
        }
        let Some(status) = raw else {
            return Self::Exited;
        };
        match status.trim().to_ascii_lowercase().as_str() {
            "stopped" | "failed" | "exited" | "dead" => Self::Exited,
            "starting" | "launching" | "booting" | "initializing" => Self::Starting,
            "working" | "running" | "busy" | "active" => Self::Working,
            "idle" => Self::Idle,
            "done" | "completed" | "finished" => Self::Done,
            "blocked" => Self::Blocked,
            // "" / "unknown" / any unclassified status fails safe as Unknown.
            _ => Self::Unknown,
        }
    }

    /// Fail-safe liveness check: every state except [`Self::Exited`] is live
    /// (including [`Self::Unknown`] and [`Self::Starting`]) so cleanup and
    /// review guards never clobber an unclassified or booting pane.
    pub const fn is_live(self) -> bool {
        !matches!(self, Self::Exited)
    }

    /// Settled interactive states eligible for post-close idle-grace teardown
    /// and scheduled-task review hand-off.
    pub const fn is_idle_or_done(self) -> bool {
        matches!(self, Self::Idle | Self::Done)
    }

    /// Actively executing (or starting up). Never includes [`Self::Unknown`].
    pub const fn is_working(self) -> bool {
        matches!(self, Self::Starting | Self::Working)
    }

    /// Eligible to receive a best-effort one-line doorbell prompt (excludes
    /// `blocked`, `exited`, `starting`, and unclassified `unknown` panes so
    /// nothing fights a startup/approval dialog or dead pane).
    pub const fn is_doorbell_eligible(self) -> bool {
        matches!(self, Self::Working | Self::Idle | Self::Done)
    }

    /// Evaluates whether the pane is ready to receive an opening dispatch brief.
    pub fn readiness_check(
        self,
        raw_status: &str,
        interactive_ready: Option<bool>,
    ) -> Result<(), String> {
        if matches!(self, Self::Starting) {
            return Err("agent launch is still pending".to_string());
        }
        if interactive_ready == Some(false) {
            return Err("pane interactive_ready is false".to_string());
        }
        match self {
            Self::Blocked => Err("agent status is blocked".to_string()),
            Self::Exited => {
                let norm = raw_status.trim().to_ascii_lowercase();
                if norm.is_empty() {
                    Err("agent status is exited".to_string())
                } else {
                    Err(format!("agent status is {norm}"))
                }
            }
            Self::Unknown if interactive_ready != Some(true) => {
                Err("agent status is unknown and interactive_ready is not true".to_string())
            }
            Self::Working | Self::Idle | Self::Done | Self::Unknown => Ok(()),
            Self::Starting => unreachable!(),
        }
    }
}

impl_str_compat!(HerdrAgentState);

// ---------------------------------------------------------------------------
// Pure task state-machine kernel (`transition_task`)
// ---------------------------------------------------------------------------

/// Fenced claim state of a task.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ClaimState {
    Unclaimed {
        last_fencing: i64,
    },
    Claimed {
        holder: String,
        fencing: i64,
        claimed_at: SystemTime,
        expires_at: Option<SystemTime>,
    },
}

impl ClaimState {
    pub fn from_row(
        claimed_by: String,
        fencing: i64,
        claimed_at: Option<SystemTime>,
        expires_at: Option<SystemTime>,
    ) -> Self {
        let holder = claimed_by.trim().to_string();
        if holder.is_empty() {
            Self::Unclaimed {
                last_fencing: fencing,
            }
        } else {
            Self::Claimed {
                holder,
                fencing,
                claimed_at: claimed_at.unwrap_or(SystemTime::UNIX_EPOCH),
                expires_at,
            }
        }
    }

    pub fn is_active(&self, now: SystemTime) -> bool {
        match self {
            Self::Unclaimed { .. } => false,
            Self::Claimed { expires_at, .. } => expires_at.is_none_or(|exp| exp > now),
        }
    }

    pub fn fencing(&self) -> i64 {
        match self {
            Self::Unclaimed { last_fencing } => *last_fencing,
            Self::Claimed { fencing, .. } => *fencing,
        }
    }

    pub fn holder(&self) -> &str {
        match self {
            Self::Unclaimed { .. } => "",
            Self::Claimed { holder, .. } => holder.as_str(),
        }
    }

    pub fn claimed_at(&self) -> Option<SystemTime> {
        match self {
            Self::Unclaimed { .. } => None,
            Self::Claimed { claimed_at, .. } => Some(*claimed_at),
        }
    }

    pub fn expires_at(&self) -> Option<SystemTime> {
        match self {
            Self::Unclaimed { .. } => None,
            Self::Claimed { expires_at, .. } => *expires_at,
        }
    }
}

/// Active scheduling hold attached to a task.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HoldState {
    pub reason: String,
    pub by_actor: String,
    pub until: Option<SystemTime>,
    pub held_at: SystemTime,
}

impl HoldState {
    pub fn is_active(&self, now: SystemTime) -> bool {
        self.until.is_none_or(|u| u > now)
    }
}

/// Pure in-memory aggregate for a locked `qm.tasks` row.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TaskAggregate {
    pub id: String,
    pub status: TaskStatus,
    pub incarnation: i32,
    pub claim: ClaimState,
    pub hold: Option<HoldState>,
    pub close_verdict_id: Option<String>,
    pub close_reason: String,
    pub closed_at: Option<SystemTime>,
}

/// Domain command applied to a [`TaskAggregate`] by [`transition_task`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TaskCommand {
    Claim {
        actor: String,
        ttl: Option<Duration>,
        from_dispatch_attach: bool,
    },
    Unclaim {
        actor: String,
        expected_fencing: Option<i64>,
    },
    SetStatus {
        to: TaskStatus,
        actor: String,
    },
    Hold {
        reason: String,
        by_actor: String,
        until: Option<SystemTime>,
    },
    ClearHold {
        actor: String,
    },
    Close {
        verdict_kind: VerdictKind,
        verdict_id: String,
        actor: String,
        reason: String,
    },
}

/// Pure domain event emitted by [`transition_task`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DomainEvent {
    TaskCreated {
        status: TaskStatus,
        claimed_by: Option<String>,
        claim_fencing: i64,
    },
    StatusChanged {
        from: TaskStatus,
        to: TaskStatus,
        reason: Option<String>,
    },
    TaskClaimed {
        claimed_by: String,
        fencing: i64,
        expires_at: Option<SystemTime>,
        previous_holder: Option<String>,
        previous_status: TaskStatus,
        status: TaskStatus,
        acquired_new_claim: bool,
    },
    TaskUnclaimed {
        previous_holder: Option<String>,
        fencing: i64,
        previous_status: TaskStatus,
        status: TaskStatus,
    },
    TaskHeld {
        reason: String,
        by_actor: String,
        until: Option<SystemTime>,
    },
    TaskHoldCleared,
    TaskClosed {
        verdict_kind: VerdictKind,
        verdict_id: String,
        reason: String,
    },
}

/// Cross-entity store side effects mandated by a [`TaskTransition`] so no
/// caller can forget to synchronize coupled tables on close or status changes.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StoreSideEffect {
    MarkDispatchesClosed,
    SyncReviewLoopOnClose { verdict_kind: VerdictKind },
    SettleMessagesOnClose,
    ReleaseTaskLeasesOnClose,
}

/// Result of applying a [`TaskCommand`] through [`transition_task`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TaskTransition {
    pub next: TaskAggregate,
    pub changed: bool,
    pub acquired_new_claim: bool,
    pub events: Vec<DomainEvent>,
    pub side_effects: Vec<StoreSideEffect>,
}

/// Structured transition refusal returned by [`transition_task`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TransitionError {
    AlreadyClosed {
        task_id: String,
        action: &'static str,
    },
    InvalidTransition(String),
    InvalidInput(String),
    CloseNotSupported,
    AlreadyClaimed {
        task_id: String,
        holder: String,
        fencing: i64,
        expires_at: Option<SystemTime>,
    },
    FencingMismatch {
        task_id: String,
        expected: i64,
        actual: i64,
    },
    InvariantViolation(String),
}

impl fmt::Display for TransitionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::AlreadyClosed { task_id, action } => {
                write!(f, "cannot {action} closed task {task_id}")
            }
            Self::InvalidTransition(msg) => f.write_str(msg),
            Self::InvalidInput(msg) => f.write_str(msg),
            Self::CloseNotSupported => {
                write!(f, "cannot set status to closed directly (verdict required)")
            }
            Self::AlreadyClaimed {
                task_id,
                holder,
                fencing,
                ..
            } => write!(
                f,
                "task {task_id} is already claimed by {holder} (fencing {fencing})"
            ),
            Self::FencingMismatch {
                task_id,
                expected,
                actual,
            } => write!(
                f,
                "claim fencing mismatch on {task_id}: expected {expected}, found {actual}"
            ),
            Self::InvariantViolation(msg) => write!(f, "task invariant violated: {msg}"),
        }
    }
}

impl std::error::Error for TransitionError {}

impl TaskAggregate {
    /// Creates an initial [`TaskAggregate`] for a newly created task.
    ///
    /// Enforces the creation invariant: a task created with a non-empty
    /// `claimed_by` starts in [`TaskStatus::InProgress`] with `fencing = 1`
    /// (never `open` + claimed).
    pub fn create(
        id: String,
        claimed_by: Option<&str>,
        now: SystemTime,
    ) -> Result<TaskTransition, TransitionError> {
        let holder = claimed_by.map(str::trim).unwrap_or("").to_string();
        let (status, claim, claimed_opt, claim_fencing) = if holder.is_empty() {
            (
                TaskStatus::Open,
                ClaimState::Unclaimed { last_fencing: 0 },
                None,
                0,
            )
        } else {
            (
                TaskStatus::InProgress,
                ClaimState::Claimed {
                    holder: holder.clone(),
                    fencing: 1,
                    claimed_at: now,
                    expires_at: None,
                },
                Some(holder),
                1,
            )
        };
        let next = Self {
            id,
            status,
            incarnation: 1,
            claim,
            hold: None,
            close_verdict_id: None,
            close_reason: String::new(),
            closed_at: None,
        };
        next.assert_invariants()?;
        Ok(TaskTransition {
            next,
            changed: true,
            acquired_new_claim: claim_fencing > 0,
            events: vec![DomainEvent::TaskCreated {
                status,
                claimed_by: claimed_opt,
                claim_fencing,
            }],
            side_effects: Vec::new(),
        })
    }

    /// Verifies structural and lifecycle invariants mirroring the database
    /// `CHECK` constraints plus post-close cleanliness invariants.
    pub fn assert_invariants(&self) -> Result<(), TransitionError> {
        if self.incarnation < 1 {
            return Err(TransitionError::InvariantViolation(format!(
                "task {} incarnation {} must be >= 1",
                self.id, self.incarnation
            )));
        }
        if self.claim.fencing() < 0 {
            return Err(TransitionError::InvariantViolation(format!(
                "task {} fencing {} must be >= 0",
                self.id,
                self.claim.fencing()
            )));
        }
        if let ClaimState::Claimed {
            ref holder,
            fencing,
            ..
        } = self.claim
        {
            if holder.trim().is_empty() {
                return Err(TransitionError::InvariantViolation(format!(
                    "task {} claimed with empty holder",
                    self.id
                )));
            }
            if fencing < 1 {
                return Err(TransitionError::InvariantViolation(format!(
                    "task {} claimed with fencing {fencing} < 1",
                    self.id
                )));
            }
        }
        match self.status {
            TaskStatus::Closed => {
                if self.closed_at.is_none() || self.close_verdict_id.is_none() {
                    return Err(TransitionError::InvariantViolation(format!(
                        "closed task {} must have closed_at and close_verdict_id",
                        self.id
                    )));
                }
                if self.hold.is_some() {
                    return Err(TransitionError::InvariantViolation(format!(
                        "closed task {} must not carry an active hold",
                        self.id
                    )));
                }
                if matches!(self.claim, ClaimState::Claimed { .. }) {
                    return Err(TransitionError::InvariantViolation(format!(
                        "closed task {} must not carry an active claim",
                        self.id
                    )));
                }
            }
            TaskStatus::Open
            | TaskStatus::InProgress
            | TaskStatus::Blocked
            | TaskStatus::NeedsMe => {
                if self.closed_at.is_some() || self.close_verdict_id.is_some() {
                    return Err(TransitionError::InvariantViolation(format!(
                        "non-closed task {} ({}) must not carry closed_at or close_verdict_id",
                        self.id, self.status
                    )));
                }
            }
        }
        Ok(())
    }

    /// Verifies cross-entity invariants coupling a task with its review loop.
    pub fn assert_cross_entity_invariants(
        &self,
        review_loop: Option<ReviewLoopState>,
    ) -> Result<(), TransitionError> {
        self.assert_invariants()?;
        if let Some(rl) = review_loop {
            if self.status == TaskStatus::Closed {
                match rl {
                    ReviewLoopState::Pending { .. }
                    | ReviewLoopState::ChangesRequested { .. }
                    | ReviewLoopState::Escalated { .. } => {
                        return Err(TransitionError::InvariantViolation(format!(
                            "closed task {} cannot have open review loop state {rl:?}",
                            self.id
                        )));
                    }
                    ReviewLoopState::Uninitialized | ReviewLoopState::CanMerge { .. } => {}
                }
            }
            if rl.is_awaiting_attestation()
                && !matches!(self.status, TaskStatus::Open | TaskStatus::InProgress)
            {
                return Err(TransitionError::InvariantViolation(format!(
                    "task {} awaiting attestation must be open or in_progress (found {})",
                    self.id, self.status
                )));
            }
        }
        Ok(())
    }
}

/// Pure, exhaustive task lifecycle state-machine kernel.
///
/// Every task mutation in `qm-store` passes its locked [`TaskAggregate`] and
/// [`TaskCommand`] through this function, persists the resulting [`TaskTransition::next`],
/// records its events, and executes all required [`TaskTransition::side_effects`].
pub fn transition_task(
    agg: &TaskAggregate,
    cmd: TaskCommand,
    now: SystemTime,
) -> Result<TaskTransition, TransitionError> {
    match cmd {
        TaskCommand::Claim {
            actor,
            ttl,
            from_dispatch_attach,
        } => {
            let actor = actor.trim().to_string();
            if actor.is_empty() {
                return Err(TransitionError::InvalidInput(
                    "claim actor is required".to_string(),
                ));
            }
            if agg.status == TaskStatus::Closed {
                return Err(TransitionError::AlreadyClosed {
                    task_id: agg.id.clone(),
                    action: "claim",
                });
            }

            let is_active = agg.claim.is_active(now);
            let prev_holder = agg.claim.holder().to_string();
            let prev_fencing = agg.claim.fencing();

            if is_active && prev_holder != actor {
                return Err(TransitionError::AlreadyClaimed {
                    task_id: agg.id.clone(),
                    holder: prev_holder,
                    fencing: prev_fencing,
                    expires_at: agg.claim.expires_at(),
                });
            }

            let acquired_new_claim = !(is_active && prev_holder == actor);
            let new_fencing = if acquired_new_claim {
                prev_fencing + 1
            } else {
                prev_fencing
            };
            let new_status = match agg.status {
                TaskStatus::Open => TaskStatus::InProgress,
                TaskStatus::NeedsMe if from_dispatch_attach => TaskStatus::InProgress,
                TaskStatus::InProgress | TaskStatus::Blocked | TaskStatus::NeedsMe => agg.status,
                TaskStatus::Closed => unreachable!(),
            };

            let requested_expires_at = ttl.map(|d| now + d);
            let (claimed_at, expires_at) = if acquired_new_claim {
                (now, requested_expires_at)
            } else if from_dispatch_attach {
                (
                    agg.claim.claimed_at().unwrap_or(now),
                    requested_expires_at.or_else(|| agg.claim.expires_at()),
                )
            } else {
                (now, requested_expires_at)
            };

            let mut next = agg.clone();
            next.status = new_status;
            next.claim = ClaimState::Claimed {
                holder: actor.clone(),
                fencing: new_fencing,
                claimed_at,
                expires_at,
            };
            next.assert_invariants()?;

            let mut events = Vec::new();
            if from_dispatch_attach
                && agg.status == TaskStatus::NeedsMe
                && new_status == TaskStatus::InProgress
            {
                events.push(DomainEvent::StatusChanged {
                    from: agg.status,
                    to: new_status,
                    reason: Some("dispatch_attach".to_string()),
                });
            }
            events.push(DomainEvent::TaskClaimed {
                claimed_by: actor,
                fencing: new_fencing,
                expires_at,
                previous_holder: (!prev_holder.is_empty()).then_some(prev_holder),
                previous_status: agg.status,
                status: new_status,
                acquired_new_claim,
            });

            Ok(TaskTransition {
                next,
                changed: true,
                acquired_new_claim,
                events,
                side_effects: Vec::new(),
            })
        }

        TaskCommand::Unclaim {
            actor: _,
            expected_fencing,
        } => {
            if agg.status == TaskStatus::Closed {
                return Err(TransitionError::AlreadyClosed {
                    task_id: agg.id.clone(),
                    action: "unclaim",
                });
            }
            let current_fencing = agg.claim.fencing();
            if let Some(expected) = expected_fencing {
                if current_fencing != expected {
                    return Err(TransitionError::FencingMismatch {
                        task_id: agg.id.clone(),
                        expected,
                        actual: current_fencing,
                    });
                }
            }

            let new_status = match agg.status {
                TaskStatus::InProgress => TaskStatus::Open,
                TaskStatus::Open | TaskStatus::Blocked | TaskStatus::NeedsMe => agg.status,
                TaskStatus::Closed => unreachable!(),
            };
            let prev_holder = agg.claim.holder().to_string();
            let changed = !prev_holder.is_empty() || agg.status != new_status;

            let mut next = agg.clone();
            next.status = new_status;
            next.claim = ClaimState::Unclaimed {
                last_fencing: current_fencing,
            };
            next.assert_invariants()?;

            let events = if changed {
                vec![DomainEvent::TaskUnclaimed {
                    previous_holder: (!prev_holder.is_empty()).then_some(prev_holder),
                    fencing: current_fencing,
                    previous_status: agg.status,
                    status: new_status,
                }]
            } else {
                Vec::new()
            };

            Ok(TaskTransition {
                next,
                changed,
                acquired_new_claim: false,
                events,
                side_effects: Vec::new(),
            })
        }

        TaskCommand::SetStatus { to, actor: _ } => {
            if to == TaskStatus::Closed {
                return Err(TransitionError::CloseNotSupported);
            }
            if agg.status == TaskStatus::Closed {
                return Err(TransitionError::AlreadyClosed {
                    task_id: agg.id.clone(),
                    action: "change status of",
                });
            }
            if agg.status == to {
                return Ok(TaskTransition {
                    next: agg.clone(),
                    changed: false,
                    acquired_new_claim: false,
                    events: Vec::new(),
                    side_effects: Vec::new(),
                });
            }
            let mut next = agg.clone();
            next.status = to;
            next.assert_invariants()?;
            Ok(TaskTransition {
                next,
                changed: true,
                acquired_new_claim: false,
                events: vec![DomainEvent::StatusChanged {
                    from: agg.status,
                    to,
                    reason: None,
                }],
                side_effects: Vec::new(),
            })
        }

        TaskCommand::Hold {
            reason,
            by_actor,
            until,
        } => {
            if agg.status == TaskStatus::Closed {
                return Err(TransitionError::AlreadyClosed {
                    task_id: agg.id.clone(),
                    action: "hold",
                });
            }
            let mut next = agg.clone();
            next.hold = Some(HoldState {
                reason: reason.clone(),
                by_actor: by_actor.clone(),
                until,
                held_at: now,
            });
            next.assert_invariants()?;
            Ok(TaskTransition {
                next,
                changed: true,
                acquired_new_claim: false,
                events: vec![DomainEvent::TaskHeld {
                    reason,
                    by_actor,
                    until,
                }],
                side_effects: Vec::new(),
            })
        }

        TaskCommand::ClearHold { actor: _ } => {
            if agg.hold.is_none() {
                return Ok(TaskTransition {
                    next: agg.clone(),
                    changed: false,
                    acquired_new_claim: false,
                    events: Vec::new(),
                    side_effects: Vec::new(),
                });
            }
            let mut next = agg.clone();
            next.hold = None;
            next.assert_invariants()?;
            Ok(TaskTransition {
                next,
                changed: true,
                acquired_new_claim: false,
                events: vec![DomainEvent::TaskHoldCleared],
                side_effects: Vec::new(),
            })
        }

        TaskCommand::Close {
            verdict_kind,
            verdict_id,
            actor: _,
            reason,
        } => {
            if agg.status == TaskStatus::Closed {
                return Err(TransitionError::InvalidTransition(format!(
                    "task {} is already closed",
                    agg.id
                )));
            }
            if verdict_kind == VerdictKind::Attested
                && !matches!(agg.status, TaskStatus::Open | TaskStatus::InProgress)
            {
                return Err(TransitionError::InvalidTransition(format!(
                    "task {} is {}; attested close requires status open or in_progress",
                    agg.id, agg.status
                )));
            }
            if verdict_id.trim().is_empty() {
                return Err(TransitionError::InvalidInput(
                    "close requires a non-empty verdict_id".to_string(),
                ));
            }

            let mut next = agg.clone();
            next.status = TaskStatus::Closed;
            next.claim = ClaimState::Unclaimed {
                last_fencing: agg.claim.fencing(),
            };
            next.hold = None;
            next.close_verdict_id = Some(verdict_id.clone());
            next.close_reason = reason.clone();
            next.closed_at = Some(now);
            next.assert_invariants()?;

            Ok(TaskTransition {
                next,
                changed: true,
                acquired_new_claim: false,
                events: vec![DomainEvent::TaskClosed {
                    verdict_kind,
                    verdict_id,
                    reason,
                }],
                side_effects: vec![
                    StoreSideEffect::MarkDispatchesClosed,
                    StoreSideEffect::SyncReviewLoopOnClose { verdict_kind },
                    StoreSideEffect::SettleMessagesOnClose,
                    StoreSideEffect::ReleaseTaskLeasesOnClose,
                ],
            })
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::UNIX_EPOCH;

    fn ts(secs: u64) -> SystemTime {
        UNIX_EPOCH + Duration::from_secs(secs)
    }

    #[test]
    fn create_task_claimed_starts_in_progress_and_unclaimed_starts_open() {
        let unclaimed = TaskAggregate::create("t-abc123".to_string(), None, ts(100)).unwrap();
        assert_eq!(unclaimed.next.status, TaskStatus::Open);
        assert_eq!(unclaimed.next.claim.fencing(), 0);
        assert!(unclaimed.next.claim.holder().is_empty());

        let claimed =
            TaskAggregate::create("t-abc124".to_string(), Some("claude"), ts(100)).unwrap();
        assert_eq!(claimed.next.status, TaskStatus::InProgress);
        assert_eq!(claimed.next.claim.fencing(), 1);
        assert_eq!(claimed.next.claim.holder(), "claude");
    }

    #[test]
    fn claim_attach_vs_regular_claim_needs_me_semantics_and_fencing() {
        let base = TaskAggregate {
            id: "t-abc123".to_string(),
            status: TaskStatus::NeedsMe,
            incarnation: 1,
            claim: ClaimState::Unclaimed { last_fencing: 2 },
            hold: None,
            close_verdict_id: None,
            close_reason: String::new(),
            closed_at: None,
        };

        // Regular claim preserves needs_me and bumps fencing.
        let reg = transition_task(
            &base,
            TaskCommand::Claim {
                actor: "claude".to_string(),
                ttl: Some(Duration::from_secs(600)),
                from_dispatch_attach: false,
            },
            ts(200),
        )
        .unwrap();
        assert_eq!(reg.next.status, TaskStatus::NeedsMe);
        assert_eq!(reg.next.claim.fencing(), 3);
        assert!(reg.acquired_new_claim);

        // Attach claim moves needs_me -> in_progress and emits StatusChanged.
        let att = transition_task(
            &base,
            TaskCommand::Claim {
                actor: "claude".to_string(),
                ttl: None,
                from_dispatch_attach: true,
            },
            ts(200),
        )
        .unwrap();
        assert_eq!(att.next.status, TaskStatus::InProgress);
        assert_eq!(att.next.claim.fencing(), 3);
        assert!(att.events.iter().any(|e| matches!(
            e,
            DomainEvent::StatusChanged {
                from: TaskStatus::NeedsMe,
                to: TaskStatus::InProgress,
                ..
            }
        )));
    }

    #[test]
    fn close_clears_claim_and_hold_preserves_fencing_and_emits_all_side_effects() {
        let agg = TaskAggregate {
            id: "t-abc123".to_string(),
            status: TaskStatus::InProgress,
            incarnation: 1,
            claim: ClaimState::Claimed {
                holder: "claude".to_string(),
                fencing: 4,
                claimed_at: ts(100),
                expires_at: Some(ts(500)),
            },
            hold: Some(HoldState {
                reason: "waiting".to_string(),
                by_actor: "tj".to_string(),
                until: None,
                held_at: ts(120),
            }),
            close_verdict_id: None,
            close_reason: String::new(),
            closed_at: None,
        };

        let tr = transition_task(
            &agg,
            TaskCommand::Close {
                verdict_kind: VerdictKind::Operator,
                verdict_id: "vrd-0123456789ab".to_string(),
                actor: "tj".to_string(),
                reason: "superseded".to_string(),
            },
            ts(300),
        )
        .unwrap();

        assert_eq!(tr.next.status, TaskStatus::Closed);
        assert_eq!(tr.next.claim.holder(), "");
        assert_eq!(tr.next.claim.fencing(), 4);
        assert!(tr.next.hold.is_none());
        assert_eq!(
            tr.side_effects,
            vec![
                StoreSideEffect::MarkDispatchesClosed,
                StoreSideEffect::SyncReviewLoopOnClose {
                    verdict_kind: VerdictKind::Operator
                },
                StoreSideEffect::SettleMessagesOnClose,
                StoreSideEffect::ReleaseTaskLeasesOnClose,
            ]
        );
        assert!(tr
            .next
            .assert_cross_entity_invariants(Some(ReviewLoopState::Pending { round: 1 }))
            .is_err());
        assert!(tr
            .next
            .assert_cross_entity_invariants(Some(ReviewLoopState::CanMerge { round: 1 }))
            .is_ok());
    }

    #[test]
    fn herdr_agent_state_unifies_all_predicates_and_never_treats_unknown_as_working() {
        assert_eq!(HerdrAgentState::from_status(None), HerdrAgentState::Exited);
        assert_eq!(
            HerdrAgentState::from_status(Some("stopped")),
            HerdrAgentState::Exited
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("FAILED")),
            HerdrAgentState::Exited
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("working")),
            HerdrAgentState::Working
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("idle")),
            HerdrAgentState::Idle
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("DONE")),
            HerdrAgentState::Done
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("blocked")),
            HerdrAgentState::Blocked
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("unknown")),
            HerdrAgentState::Unknown
        );
        assert_eq!(
            HerdrAgentState::from_status(Some("")),
            HerdrAgentState::Unknown
        );
        assert_eq!(
            HerdrAgentState::parse(Some("idle"), Some(true), Some(true)),
            HerdrAgentState::Starting
        );

        // Unknown is live (fail-safe: blocks teardown), NOT working, NOT idle/done, NOT doorbell-eligible.
        assert!(HerdrAgentState::Unknown.is_live());
        assert!(!HerdrAgentState::Unknown.is_working());
        assert!(!HerdrAgentState::Unknown.is_idle_or_done());
        assert!(!HerdrAgentState::Unknown.is_doorbell_eligible());
    }

    #[test]
    fn message_kind_allows_only_legal_states() {
        assert!(MessageKind::Tell.allows_state(MessageState::Open));
        assert!(MessageKind::Tell.allows_state(MessageState::Acknowledged));
        assert!(MessageKind::Tell.allows_state(MessageState::Withdrawn));
        assert!(!MessageKind::Tell.allows_state(MessageState::Answered));
        assert!(!MessageKind::Tell.allows_state(MessageState::Granted));

        assert!(MessageKind::FileClaim.allows_state(MessageState::Granted));
        assert!(MessageKind::FileClaim.allows_state(MessageState::Withdrawn));
        assert!(!MessageKind::FileClaim.allows_state(MessageState::Open));

        assert!(MessageKind::Question.allows_state(MessageState::Defaulted));
        assert!(!MessageKind::Question.allows_state(MessageState::PickedUp));

        assert!(MessageKind::Handoff.allows_state(MessageState::PickedUp));
        assert!(!MessageKind::Handoff.allows_state(MessageState::Answered));
    }

    #[test]
    fn serde_round_trip_matches_exact_wire_strings() {
        assert_eq!(
            serde_json::to_string(&TaskStatus::InProgress).unwrap(),
            "\"in_progress\""
        );
        assert_eq!(
            serde_json::to_string(&DepType::DiscoveredFrom).unwrap(),
            "\"discovered-from\""
        );
        assert_eq!(
            serde_json::to_string(&ReviewLoopStatus::Uninitialized).unwrap(),
            "\"\""
        );
        assert_eq!(
            serde_json::to_string(&ReviewVerdict::Pending).unwrap(),
            "\"\""
        );
        assert_eq!(
            serde_json::to_string(&EscalationReason::AwaitingAttestation).unwrap(),
            "\"awaiting_attestation\""
        );
        assert_eq!(
            serde_json::to_string(&MessageKind::InterfaceProposal).unwrap(),
            "\"interface_proposal\""
        );
    }

    #[test]
    fn randomized_task_state_machine_preserves_invariants_across_1000_steps() {
        let mut seed: u64 = 0x514d_5354_4154_4501;
        let mut next_u64 = || {
            seed = seed
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            seed
        };

        let actors = ["claude", "codex", "agy", "tj"];
        let statuses = [
            TaskStatus::Open,
            TaskStatus::InProgress,
            TaskStatus::Blocked,
            TaskStatus::NeedsMe,
            TaskStatus::Closed,
        ];
        let verdicts = [
            VerdictKind::Verified,
            VerdictKind::Attested,
            VerdictKind::Operator,
        ];

        for trial in 0..25u64 {
            let init_actor = if next_u64() % 2 == 0 {
                Some(actors[(next_u64() as usize) % actors.len()])
            } else {
                None
            };
            let mut now_secs = 1_700_000_000 + trial * 1000;
            let mut agg =
                TaskAggregate::create(format!("t-sim{trial:03}"), init_actor, ts(now_secs))
                    .expect("create must succeed")
                    .next;
            agg.assert_invariants().expect("initial invariants");

            for step in 0..40u64 {
                now_secs += (next_u64() % 120) + 1;
                let now = ts(now_secs);
                let prev_fencing = agg.claim.fencing();
                let was_closed = agg.status == TaskStatus::Closed;

                let cmd = match next_u64() % 7 {
                    0 | 1 => TaskCommand::Claim {
                        actor: actors[(next_u64() as usize) % actors.len()].to_string(),
                        ttl: if next_u64() % 2 == 0 {
                            Some(Duration::from_secs(60))
                        } else {
                            None
                        },
                        from_dispatch_attach: next_u64() % 2 == 0,
                    },
                    2 => TaskCommand::Unclaim {
                        actor: actors[(next_u64() as usize) % actors.len()].to_string(),
                        expected_fencing: if next_u64() % 3 == 0 {
                            Some(prev_fencing)
                        } else if next_u64() % 3 == 1 {
                            Some(prev_fencing + 99)
                        } else {
                            None
                        },
                    },
                    3 => TaskCommand::SetStatus {
                        to: statuses[(next_u64() as usize) % statuses.len()],
                        actor: "tj".to_string(),
                    },
                    4 => TaskCommand::Hold {
                        reason: format!("hold-{step}"),
                        by_actor: "tj".to_string(),
                        until: if next_u64() % 2 == 0 {
                            Some(ts(now_secs + 300))
                        } else {
                            None
                        },
                    },
                    5 => TaskCommand::ClearHold {
                        actor: "tj".to_string(),
                    },
                    _ => TaskCommand::Close {
                        verdict_kind: verdicts[(next_u64() as usize) % verdicts.len()],
                        verdict_id: format!("vrd-{trial:06x}{step:06x}"),
                        actor: "tj".to_string(),
                        reason: "done".to_string(),
                    },
                };

                match transition_task(&agg, cmd.clone(), now) {
                    Ok(tr) => {
                        tr.next
                            .assert_invariants()
                            .expect("post-transition invariants");
                        // Monotonic fencing never decreases.
                        assert!(tr.next.claim.fencing() >= prev_fencing);
                        // Closed tasks only accept ClearHold.
                        if was_closed {
                            assert!(matches!(cmd, TaskCommand::ClearHold { .. }));
                            assert_eq!(tr.next.status, TaskStatus::Closed);
                        }
                        agg = tr.next;
                    }
                    Err(_) => {
                        // Refused transitions leave agg untouched and valid.
                        agg.assert_invariants().expect("unchanged invariants");
                    }
                }
            }
        }
    }

    #[test]
    fn escalation_reason_and_review_loop_state_reject_magic_string_dependency() {
        let st = ReviewLoopState::from_parts(
            ReviewLoopStatus::Escalated,
            2,
            Some(EscalationReason::AwaitingAttestation),
            "completely different custom prose",
        );
        assert!(st.is_awaiting_attestation());
        assert_eq!(
            st,
            ReviewLoopState::Escalated {
                round: 2,
                reason: EscalationReason::AwaitingAttestation,
            }
        );

        let max_rounds = ReviewLoopState::from_parts(
            ReviewLoopStatus::Escalated,
            3,
            Some(EscalationReason::MaxRoundsReached),
            ESCALATION_AWAITING_ATTESTATION,
        );
        // Structured reason takes precedence over prose!
        assert!(!max_rounds.is_awaiting_attestation());
    }
}
