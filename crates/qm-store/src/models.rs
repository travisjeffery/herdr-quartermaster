use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

/// Frozen Go schema migration version expected by Phase 1 read paths.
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

pub fn is_valid_task_status(status: &str) -> bool {
    VALID_TASK_STATUSES.contains(&status)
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
