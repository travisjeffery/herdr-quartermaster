use std::collections::BTreeMap;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};

/// Frozen Go schema migration version expected by Phases 1–2.
pub const EXPECTED_SCHEMA_VERSION: i32 = 16;

/// Valid `qm_core.tasks.status` values from the schema CHECK constraint.
pub const VALID_TASK_STATUSES: &[&str] = &[
    "open",
    "in_progress",
    "blocked",
    "needs_me",
    "paused",
    "closed",
];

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

pub const DEP_BLOCKS: &str = "blocks";
pub const DEP_PARENT_CHILD: &str = "parent-child";
pub const DEP_RELATED: &str = "related";
pub const DEP_DISCOVERED_FROM: &str = "discovered-from";

pub const VALID_DEP_TYPES: &[&str] = &[
    DEP_BLOCKS,
    DEP_PARENT_CHILD,
    DEP_RELATED,
    DEP_DISCOVERED_FROM,
];

pub const PROTOCOL_VERSION: i32 = 1;

pub const LEASE_STATE_HELD: &str = "held";
pub const LEASE_STATE_RELEASED: &str = "released";
pub const LEASE_STATE_EXPIRED: &str = "expired";

pub const LEASE_END_RELEASED: &str = "released";
pub const LEASE_END_TTL: &str = "ttl";

pub const LEASE_TTL_DEFAULT_SECS: i64 = 30 * 60;
pub const LEASE_TTL_MIN_SECS: i64 = 60;
pub const LEASE_TTL_MAX_SECS: i64 = 24 * 60 * 60;
pub const LEASE_PURPOSE_MAX_CHARS: usize = 200;

pub fn is_valid_task_status(status: &str) -> bool {
    VALID_TASK_STATUSES.contains(&status)
}

pub fn is_valid_task_kind(kind: &str) -> bool {
    VALID_TASK_KINDS.contains(&kind)
}

pub fn is_valid_dep_type(dep_type: &str) -> bool {
    VALID_DEP_TYPES.contains(&dep_type)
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

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskSummary {
    pub id: String,
    pub title: String,
    pub status: String,
    pub priority: i32,
    pub assignee: String,
    pub parent_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub created_at: String,
    pub updated_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskDependency {
    pub id: i64,
    pub depends_on: String,
    pub is_external: bool,
    pub dep_type: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub depends_on_status: Option<String>,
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
    pub status: String,
    pub priority: i32,
    pub issue_type: String,
    pub task_kind: String,
    pub assignee: String,
    pub parent_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub description: String,
    pub design: String,
    pub acceptance_criteria: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub defer_until: Option<String>,
    pub pinned: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub close_reason: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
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
    pub include_closed: bool,
    pub limit: Option<i64>,
}

/// Parameters for creating a new open task, matching Go's `store.TaskCreateInput`.
#[derive(Debug, Clone, Default)]
pub struct CreateTaskInput {
    pub title: String,
    pub description: String,
    pub design: String,
    pub acceptance_criteria: String,
    pub issue_type: Option<String>,
    pub task_kind: Option<String>,
    pub priority: Option<i32>,
    pub parent: Option<String>,
    pub assignee: Option<String>,
    pub labels: Vec<String>,
    pub repo: Option<String>,
    pub blocked_by: Vec<String>,
    pub defer_until: Option<SystemTime>,
    pub id_prefix: Option<String>,
    pub default_repo_key: Option<String>,
    pub explicit_id: Option<String>,
}

/// Active hold record from `qm_core.task_holds`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskHold {
    pub task_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub job_id: Option<String>,
    #[serde(default)]
    pub reason: String,
    #[serde(default)]
    pub by_actor: String,
    pub created_at: String,
}

/// Parameters for creating or replacing a hold on a task in `qm_core.task_holds`.
#[derive(Debug, Clone, Default)]
pub struct SetTaskHoldInput {
    pub task_id: String,
    pub job_id: Option<String>,
    pub reason: String,
    pub by_actor: String,
    pub at: Option<SystemTime>,
}

/// Holder object inside `qm_core.resource_leases.lease_json`.
/// Post-B2 Go writes `"task"` and reads either `"task"` or legacy `"bead"`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct LeaseHolder {
    #[serde(alias = "bead")]
    pub task: String,
}

/// Actor attestation stored inside lease records and lease events.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct LeaseAttestation {
    #[serde(default)]
    pub level: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub via: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub layer: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tty: Option<bool>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub harness: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub pane: String,
    #[serde(default)]
    pub relayed: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub rule: String,
}

/// Actor stamped onto lease records and events (`qmpActor` / `store.Actor`).
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct LeaseActor {
    pub kind: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, alias = "bead", skip_serializing_if = "String::is_empty")]
    pub task: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub claim: String,
    #[serde(default)]
    pub attestation: LeaseAttestation,
}

impl LeaseActor {
    pub fn cli(name: impl Into<String>, task: Option<&str>) -> Self {
        let name = name.into();
        if let Some(t) = task.filter(|t| !t.trim().is_empty()) {
            Self {
                kind: "worker".to_string(),
                name: String::new(),
                task: t.trim().to_string(),
                claim: name,
                attestation: LeaseAttestation {
                    level: "agent".to_string(),
                    via: "cli".to_string(),
                    ..Default::default()
                },
            }
        } else {
            Self {
                kind: "operator".to_string(),
                name: name.clone(),
                task: String::new(),
                claim: name,
                attestation: LeaseAttestation {
                    level: "claimed".to_string(),
                    via: "cli".to_string(),
                    ..Default::default()
                },
            }
        }
    }

    pub fn system(rule: impl Into<String>) -> Self {
        Self {
            kind: "ticker".to_string(),
            name: "ticker".to_string(),
            task: String::new(),
            claim: String::new(),
            attestation: LeaseAttestation {
                level: "system".to_string(),
                rule: rule.into(),
                ..Default::default()
            },
        }
    }

    pub fn is_holder_worker(&self, task: &str) -> bool {
        self.kind == "worker" && self.task == task
    }
}

fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}

fn is_false(v: &bool) -> bool {
    !*v
}

/// Step-scoped resource lease stored in `qm_core.resource_leases.lease_json`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ResourceLease {
    pub v: i32,
    pub id: String,
    pub resource: String,
    pub holder: LeaseHolder,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub purpose: String,
    pub fencing: i64,
    pub state: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub ttl_seconds: i64,
    pub acquired_at: String,
    pub expires_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub renewed_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub end_reason: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub by: Option<LeaseActor>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub holder_seen_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub holder_missing_since: Option<String>,
}

/// Append-only lease transition stored in `qm_core.resource_lease_events.payload_json`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ResourceLeaseEvent {
    pub v: i32,
    pub at: String,
    pub event: String,
    pub lease: String,
    pub resource: String,
    pub holder: String,
    pub fencing: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub by: Option<LeaseActor>,
}

/// Return envelope for acquire/renew/release matching Go's `leaseResult`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct LeaseResult {
    #[serde(flatten)]
    pub lease: ResourceLease,
    pub outcome: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub deduped: bool,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseAcquireInput {
    pub resource: String,
    pub task: String,
    pub ttl_seconds: Option<i64>,
    pub purpose: Option<String>,
    pub key: Option<String>,
    pub by: Option<LeaseActor>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseRenewInput {
    pub lease_id: String,
    pub task: String,
    pub ttl_seconds: Option<i64>,
    pub by: Option<LeaseActor>,
    pub now: Option<SystemTime>,
}

#[derive(Debug, Clone, Default)]
pub struct LeaseReleaseInput {
    pub lease_id: String,
    pub task: String,
    pub by: Option<LeaseActor>,
    pub now: Option<SystemTime>,
}

/// Row from `qm_core.events`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct EventRow {
    pub seq: i64,
    pub event_id: String,
    pub lineage: String,
    pub epoch: String,
    pub kind: String,
    pub audience: String,
    pub audiences: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    pub payload: serde_json::Value,
    pub created_at: String,
}

/// Row from `qm_core.journal_entries`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct JournalEntry {
    pub id: i64,
    pub at: String,
    pub kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    pub class: i32,
    pub action: String,
    pub amount: String,
    pub pass: bool,
    pub text: String,
    pub verifier_context: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct NeedsYouTask {
    pub id: String,
    pub title: String,
    pub priority: i32,
    pub assignee: String,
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
    pub task_status: Option<String>,
    pub subject: String,
    pub class: i32,
    pub question: String,
    pub opened_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CatchupData {
    pub status_counts: BTreeMap<String, i64>,
    pub total_non_closed: i64,
    pub needs_you_count: usize,
    pub needs_you: Vec<NeedsYouTask>,
    pub other_open_decisions_count: usize,
    pub other_open_decisions: Vec<OpenDecision>,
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
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TableCounts {
    pub tasks: i64,
    pub notes: i64,
    pub plans: i64,
    pub delegations: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ExecutionPlanRow {
    pub digest: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    pub actor: String,
    pub source: String,
    pub plan_json: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DigestMismatch {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    pub stored_digest: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub computed_digest: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DigestCheckResult {
    pub total: usize,
    pub matched: usize,
    pub mismatches: Vec<DigestMismatch>,
}

impl DigestCheckResult {
    pub fn ok(&self) -> bool {
        self.matched == self.total && self.mismatches.is_empty()
    }
}
