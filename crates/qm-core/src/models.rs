use std::collections::BTreeMap;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::cleanup::{CleanupEventSummary, PendingCleanupTask};
use crate::close::{PendingAttestation, TaskEvaluationEntry};
use crate::error::DomainError;
use crate::messages::{Message, SiblingActivityItem};
use crate::prime::{ActiveDispatch, DispatchFailureSummary, DispatchRecord};
use crate::review::{AwaitingAttestationTask, ReviewLoopSummary};
use crate::schedules::StuckScheduledTask;
use crate::state::{DepType, LeaseOutcome, LeaseState, TaskKind, TaskStatus, VerdictKind};
use crate::submit::TaskSubmission;
use crate::telemetry::TaskThrashAlert;

/// Current Rust-owned schema version (`qm.schema_migrations`).
pub const CURRENT_SCHEMA_VERSION: i32 = 10;

/// Clean task lifecycle statuses (pause/deferral/hold live on the task's hold fields).
pub const VALID_TASK_STATUSES: &[&str] = &["open", "in_progress", "blocked", "needs_me", "closed"];

pub const DEFAULT_TASK_ISSUE_TYPE: &str = "task";
pub const DEFAULT_TASK_PRIORITY: i32 = 2;

pub const TASK_KIND_DEFAULT: &str = "task";
pub const TASK_KIND_REVIEW_HELPER: &str = "internal_review_helper";
pub const TASK_KIND_COUNCIL_HELPER: &str = "internal_council_helper";

pub const VALID_TASK_KINDS: &[&str] = &[
    TASK_KIND_DEFAULT,
    TASK_KIND_REVIEW_HELPER,
    TASK_KIND_COUNCIL_HELPER,
];

/// Task dependency edge types (hierarchy lives solely on `tasks.parent_id`).
pub const DEP_BLOCKS: &str = "blocks";
pub const DEP_RELATED: &str = "related";
pub const DEP_DISCOVERED_FROM: &str = "discovered-from";

pub const VALID_DEP_TYPES: &[&str] = &[DEP_BLOCKS, DEP_RELATED, DEP_DISCOVERED_FROM];

pub const LEASE_STATE_HELD: &str = "held";
pub const LEASE_STATE_RELEASED: &str = "released";
pub const LEASE_STATE_EXPIRED: &str = "expired";

pub const LEASE_END_RELEASED: &str = "released";
pub const LEASE_END_TTL: &str = "ttl";

pub const LEASE_TTL_DEFAULT_SECS: i64 = 30 * 60;
pub const LEASE_TTL_MIN_SECS: i64 = 60;
pub const LEASE_TTL_MAX_SECS: i64 = 24 * 60 * 60;
pub const LEASE_PURPOSE_MAX_CHARS: usize = 200;

pub const CLAIM_TTL_MIN_SECS: i64 = 60;
pub const CLAIM_TTL_MAX_SECS: i64 = 7 * 24 * 60 * 60;

pub fn is_valid_task_status(status: &str) -> bool {
    VALID_TASK_STATUSES.contains(&status)
}

pub fn validate_writable_status(status: &str) -> Result<&str, DomainError> {
    Ok(TaskStatus::parse_writable(status)?.as_str())
}

pub fn is_valid_task_kind(kind: &str) -> bool {
    VALID_TASK_KINDS.contains(&kind)
}

pub fn is_valid_dep_type(dep_type: &str) -> bool {
    VALID_DEP_TYPES.contains(&dep_type)
}

pub fn validate_lease_ttl(ttl_secs: i64) -> Result<(), DomainError> {
    if !(LEASE_TTL_MIN_SECS..=LEASE_TTL_MAX_SECS).contains(&ttl_secs) {
        return Err(DomainError::InvalidInput(format!(
            "ttl {ttl_secs}s is outside {LEASE_TTL_MIN_SECS}s to {LEASE_TTL_MAX_SECS}s (1m to 24h)"
        )));
    }
    Ok(())
}

pub fn validate_claim_ttl(ttl_secs: i64) -> Result<(), DomainError> {
    if !(CLAIM_TTL_MIN_SECS..=CLAIM_TTL_MAX_SECS).contains(&ttl_secs) {
        return Err(DomainError::InvalidInput(format!(
            "claim ttl {ttl_secs}s is outside {CLAIM_TTL_MIN_SECS}s to {CLAIM_TTL_MAX_SECS}s (1m to 7d)"
        )));
    }
    Ok(())
}

pub fn validate_lease_purpose(purpose: &str) -> Result<(), DomainError> {
    if purpose.contains('\0') {
        return Err(DomainError::InvalidInput(
            "purpose must not contain NUL bytes".to_string(),
        ));
    }
    let count = purpose.chars().count();
    if count > LEASE_PURPOSE_MAX_CHARS {
        return Err(DomainError::InvalidInput(format!(
            "purpose is {count} characters; the maximum is {LEASE_PURPOSE_MAX_CHARS}"
        )));
    }
    Ok(())
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct SchemaMigration {
    pub version: i32,
    pub name: String,
    pub checksum_sha256: String,
    pub applied_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct SchemaStatus {
    pub versions: Vec<i32>,
    pub migrations: Vec<SchemaMigration>,
    pub max_version: i32,
    pub expected_version: i32,
}

impl SchemaStatus {
    pub fn is_supported(&self) -> bool {
        self.max_version == self.expected_version
    }
}

/// Unified scheduling hold attached directly to a task (replaces legacy
/// `paused` status, `task_holds`, `defer_until`, and `pinned`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskHold {
    pub task_id: String,
    #[serde(default)]
    pub reason: String,
    #[serde(default)]
    pub by_actor: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub until: Option<String>,
    pub held_at: String,
}

#[derive(Debug, Clone, Default)]
pub struct SetHoldInput {
    pub task_id: String,
    pub reason: String,
    pub by_actor: String,
    pub until: Option<SystemTime>,
    pub now: Option<SystemTime>,
}

/// Fenced ownership claim on a task, decoupled from lifecycle status.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskClaim {
    pub claimed_by: String,
    pub fencing: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub claimed_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
}

#[derive(Debug, Clone, Default)]
pub struct ClaimTaskInput {
    pub task_id: String,
    pub actor: String,
    pub ttl_seconds: Option<i64>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Default)]
pub struct UnclaimTaskInput {
    pub task_id: String,
    pub actor: String,
    pub expected_fencing: Option<i64>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CloseVerdict {
    pub id: String,
    pub task_id: String,
    pub kind: VerdictKind,
    pub actor: String,
    pub reason: String,
    pub evidence: Value,
    pub verified_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskSummary {
    pub id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub parent_id: Option<String>,
    pub claimed_by: String,
    pub claim_fencing: i64,
    pub held: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hold_until: Option<String>,
    pub created_at: String,
    pub updated_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub close_verdict_kind: Option<VerdictKind>,
    /// Effective priority inherited from blocked downstream tasks via `TaskDag`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub effective_priority: Option<i32>,
    /// Critical-path chain depth computed by `TaskDag` (longest non-closed dependent chain).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub critical_path_depth: Option<u32>,
    /// Count of non-closed tasks directly unblocked when this task closes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unblocks_count: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskDependency {
    pub id: i64,
    pub depends_on: String,
    pub is_external: bool,
    pub dep_type: DepType,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub depends_on_status: Option<TaskStatus>,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskNote {
    pub id: i64,
    pub seq: i32,
    pub actor: String,
    pub body: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskDetail {
    pub id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    pub issue_type: String,
    pub task_kind: TaskKind,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub parent_id: Option<String>,
    pub incarnation: i32,
    pub claim: TaskClaim,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hold: Option<TaskHold>,
    pub description: String,
    pub design: String,
    pub acceptance_criteria: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub close_verdict_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub close_verdict: Option<CloseVerdict>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub close_reason: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_evaluation: Option<TaskEvaluationEntry>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pending_attestation: Option<PendingAttestation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_dispatch: Option<DispatchRecord>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_dispatch_failure: Option<DispatchFailureSummary>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_cleanup: Option<CleanupEventSummary>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_schedule_alert: Option<StuckScheduledTask>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_submission: Option<TaskSubmission>,
    pub created_at: String,
    pub updated_at: String,
    pub labels: Vec<String>,
    pub dependencies: Vec<TaskDependency>,
    pub notes: Vec<TaskNote>,
    pub total_notes: i64,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct TaskListFilter {
    pub status: Option<String>,
    pub repo: Option<String>,
    pub include_closed: bool,
    pub limit: Option<i64>,
}

#[derive(Debug, Clone, Default)]
pub struct CreateTaskInput {
    pub title: String,
    pub description: String,
    pub design: String,
    pub acceptance_criteria: String,
    pub issue_type: Option<String>,
    pub task_kind: Option<String>,
    pub priority: Option<i32>,
    pub repo: Option<String>,
    pub parent: Option<String>,
    pub claimed_by: Option<String>,
    pub labels: Vec<String>,
    pub blocked_by: Vec<String>,
    pub actor: String,
    pub explicit_id: Option<String>,
}

fn is_false(v: &bool) -> bool {
    !*v
}

/// Pure relational resource lease (no JSON blob duplication).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct Lease {
    pub resource: String,
    pub lease_id: String,
    pub holder_task_id: String,
    pub fencing: i64,
    pub state: LeaseState,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub purpose: String,
    pub ttl_seconds: i64,
    pub acquired_at: String,
    pub expires_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub renewed_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub end_reason: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub actor: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct LeaseResult {
    #[serde(flatten)]
    pub lease: Lease,
    pub outcome: LeaseOutcome,
    #[serde(default, skip_serializing_if = "is_false")]
    pub deduped: bool,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseAcquireInput {
    pub resource: String,
    pub task_id: String,
    pub ttl_seconds: Option<i64>,
    pub purpose: Option<String>,
    pub key: Option<String>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseRenewInput {
    pub lease_id: String,
    pub task_id: String,
    pub ttl_seconds: Option<i64>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseReleaseInput {
    pub lease_id: String,
    pub task_id: String,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Single canonical append-only audit & reactive event row (`qm.events`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct Event {
    pub seq: i64,
    pub event_id: String,
    pub schema_v: i32,
    pub kind: String,
    pub entity_type: String,
    pub entity_id: String,
    pub actor: String,
    pub payload: Value,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct NeedsYouTask {
    pub id: String,
    pub title: String,
    pub priority: i32,
    pub claimed_by: String,
    pub parent_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub updated_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub decision_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub decision_kind: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub question: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub opened_at: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct OpenDecision {
    pub id: String,
    pub kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_status: Option<TaskStatus>,
    pub subject: String,
    pub class: i32,
    pub question: String,
    pub opened_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CatchupData {
    pub status_counts: BTreeMap<String, i64>,
    pub total_non_closed: i64,
    pub held_count: i64,
    pub needs_you_count: usize,
    pub needs_you: Vec<NeedsYouTask>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub awaiting_attestation: Vec<AwaitingAttestationTask>,
    pub other_open_decisions_count: usize,
    pub other_open_decisions: Vec<OpenDecision>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_review_loops: Vec<ReviewLoopSummary>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_dispatches: Vec<ActiveDispatch>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub stuck_scheduled_tasks: Vec<crate::schedules::StuckScheduledTask>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub thrashing_tasks: Vec<TaskThrashAlert>,
    #[serde(default)]
    pub pending_cleanups_count: usize,
    #[serde(default)]
    pub pending_cleanups: Vec<PendingCleanupTask>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub overdue_handoffs: Vec<Message>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_sibling_activity: Vec<SiblingActivityItem>,
    pub recently_closed: Vec<TaskSummary>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ScheduleRun {
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_eval_at: Option<String>,
    pub last_outcome: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_task_id: Option<String>,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ConfiguredSchedule {
    pub name: String,
    pub file_path: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ScheduleEntry {
    pub name: String,
    pub configured: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub file_path: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_eval_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_outcome: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_task_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub stuck_tasks: Vec<crate::schedules::StuckScheduledTask>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TableCounts {
    pub tasks: i64,
    pub notes: i64,
    pub labels: i64,
    pub dependencies: i64,
    pub leases: i64,
    pub events: i64,
    pub decisions: i64,
    pub close_verdicts: i64,
    pub review_loops: i64,
    pub schedule_runs: i64,
    #[serde(default)]
    pub messages: i64,
}

/// Summary returned by the one-time legacy Go DB -> Rust v1 importer.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ImportReport {
    pub tasks: u64,
    pub closed_verdicts: u64,
    pub paused_to_holds: u64,
    pub deferred_to_holds: u64,
    pub explicit_holds: u64,
    pub notes: u64,
    pub labels: u64,
    pub dependencies: u64,
    pub leases: u64,
    pub decisions: u64,
    pub review_loops: u64,
    pub review_rounds: u64,
    pub schedule_runs: u64,
}

/// Per-table parity summary returned by `store verify-projections`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProjectionTableCheck {
    pub table: String,
    pub ok: bool,
    pub expected_rows: usize,
    pub actual_rows: usize,
    pub mismatch_count: usize,
}

/// One field/row discrepancy found while verifying materialized projections
/// against replay of `qm.events` / `qm.messages`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProjectionMismatch {
    pub table: String,
    pub key: String,
    pub detail: String,
}

/// Full parity verification report returned by `Store::verify_projections`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ProjectionVerificationReport {
    pub ok: bool,
    pub tables: Vec<ProjectionTableCheck>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub mismatches: Vec<ProjectionMismatch>,
}
