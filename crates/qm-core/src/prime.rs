use std::cmp::Ordering;
use std::collections::BTreeMap;
use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::cleanup::{CleanupEventSummary, CLEANUP_NOTE_PREFIX};
use crate::close::{
    build_evaluation_skeleton, validate_attest_caller_context, CriteriaSet, EvaluationSkeleton,
    EvidencePointers, PendingAttestation, TaskEvaluationEntry, QM_WORKER_TASK_ENV,
    VERIFY_NOTE_PREFIX,
};
use crate::messages::PrimeSiblingInbox;
use crate::models::{CloseVerdict, TaskClaim, TaskHold, TaskNote};
use crate::review::{
    ReviewLoop, REVIEW_ESCALATED_NOTE_PREFIX, REVIEW_QUESTION_NOTE_PREFIX,
    REVIEW_REQUEST_NOTE_PREFIX, REVIEW_VERDICT_NOTE_PREFIX,
};
use crate::schedules::{StuckScheduledTask, STUCK_ACTIVE_NOTE_PREFIX};
use crate::session::SessionRole;
use crate::state::{DepType, TaskKind, TaskStatus};
use crate::submit::{EvidenceArtifact, TaskSubmission};

/// Canonical `qm.events` kind recorded whenever a task is dispatched into Herdr.
pub const EVENT_TASK_DISPATCHED: &str = "task.dispatched";

/// Canonical `qm.events` kind recorded when an existing Herdr pane/worktree is
/// bound via `dispatch --attach`, linking the `task.dispatched` event with the
/// observed pane identity and `QUARTERMASTER_TASK` fence verification state.
pub const EVENT_TASK_DISPATCH_ATTACHED: &str = "task.dispatch_attached";

/// Canonical `qm.events` kind recorded when dispatch opens a pane but fails to
/// achieve readiness or deliver the prime brief after bounded retries.
pub const EVENT_TASK_DISPATCH_FAILED: &str = "task.dispatch_failed";

/// Prefix used on system-generated dispatch notes (`qm.task_notes`).
pub const DISPATCH_NOTE_PREFIX: &str = "DISPATCH:";

/// Prefix used on system-generated dispatch failure notes (`qm.task_notes`).
pub const DISPATCH_FAILED_NOTE_PREFIX: &str = "DISPATCH FAILED:";

/// Default bound on recent notes rendered by `prime`.
pub const DEFAULT_PRIME_NOTES_LIMIT: i64 = 20;

/// Default character budget for progressive-disclosure `prime` rendering.
pub const DEFAULT_PRIME_BUDGET_CHARS: usize = 16_000;

/// Soft per-note character cap inside token-budgeted `prime` rendering.
pub const PRIME_NOTE_SOFT_CAP_CHARS: usize = 1_200;

/// Default bound on child tasks rendered by `prime`.
pub const DEFAULT_PRIME_CHILDREN_LIMIT: i64 = 50;

/// Reports whether a historical `qm.task_notes` body is a legacy system-generated
/// operational note (`DISPATCH:`, `CLEANUP:`, `REVIEW ...`, `STUCK ACTIVE:`,
/// `VERIFY:`). New operational events are stored only in `qm.events` +
/// materialized projections; this helper lets `prime` deprioritize/skip legacy
/// chatter from older databases while preserving human/agent engineering notes.
pub fn is_legacy_operational_note(body: &str) -> bool {
    let trimmed = body.trim_start();
    trimmed.starts_with(DISPATCH_NOTE_PREFIX)
        || trimmed.starts_with(DISPATCH_FAILED_NOTE_PREFIX)
        || trimmed.starts_with(CLEANUP_NOTE_PREFIX)
        || trimmed.starts_with(VERIFY_NOTE_PREFIX)
        || trimmed.starts_with(STUCK_ACTIVE_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_REQUEST_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_VERDICT_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_QUESTION_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_ESCALATED_NOTE_PREFIX)
}

/// Compact live git/worktree snapshot embedded in L0 of `prime` and dispatch
/// briefs to eliminate cold-start orientation turns.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct GitWorktreeState {
    pub worktree_path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    pub head_sha: String,
    pub head_short: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_ref: Option<String>,
    #[serde(default)]
    pub ahead: usize,
    #[serde(default)]
    pub behind: usize,
    #[serde(default)]
    pub staged: usize,
    #[serde(default)]
    pub unstaged: usize,
    #[serde(default)]
    pub untracked: usize,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub dirty_files: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_commits: Vec<String>,
}

impl GitWorktreeState {
    pub fn is_dirty(&self) -> bool {
        self.staged > 0 || self.unstaged > 0 || self.untracked > 0 || !self.dirty_files.is_empty()
    }
}

/// Compact summary of the latest `task.dispatch_failed` event/projection for a task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DispatchFailureSummary {
    pub event_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub failed_at: String,
    pub agent_name: String,
    pub agent_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default)]
    pub mode: DispatchMode,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub workspace_id: String,
    pub pane_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub worktree_path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub branch: String,
    #[serde(default)]
    pub claim_fencing: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub stage: String,
    #[serde(default)]
    pub attempts: u32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error: String,
}

/// Whether a dispatch started a normal implementation session or a verification session.
#[derive(Debug, Clone, Copy, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum DispatchMode {
    #[default]
    Work,
    Verify,
}

impl DispatchMode {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Work => "work",
            Self::Verify => "verify",
        }
    }
}

/// Summary of transient readiness/launch retries observed during dispatch
/// before launch succeeded or exhausted its retry budget.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct DispatchRetrySummary {
    /// Total number of transient retries performed across launch, readiness
    /// polling, and prompt delivery.
    #[serde(default)]
    pub count: u32,
    /// Per-error-kind retry counts (for example `agent_pane_busy` and
    /// `agent_not_ready`), keyed deterministically for stable JSON and notes.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub by_error_kind: BTreeMap<String, u32>,
}

impl DispatchRetrySummary {
    /// Records one transient retry for `error_kind`.
    pub fn record(&mut self, error_kind: &str) {
        let kind = error_kind.trim();
        if kind.is_empty() {
            return;
        }
        self.count = self.count.saturating_add(1);
        *self.by_error_kind.entry(kind.to_string()).or_insert(0) += 1;
    }

    pub fn is_empty(&self) -> bool {
        self.count == 0
    }

    /// Formats a compact deterministic breakdown such as
    /// `agent_not_ready=1,agent_pane_busy=2`.
    pub fn format_breakdown(&self) -> String {
        self.by_error_kind
            .iter()
            .map(|(k, v)| format!("{k}={v}"))
            .collect::<Vec<_>>()
            .join(",")
    }
}

/// Durable record of a Herdr dispatch stored in `qm.events` (`task.dispatched`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DispatchRecord {
    pub task_id: String,
    pub event_id: String,
    pub dispatched_at: String,
    pub actor: String,
    pub agent_name: String,
    pub agent_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default)]
    pub mode: DispatchMode,
    pub workspace_id: String,
    pub pane_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub branch: String,
    pub claim_fencing: i64,
    #[serde(default, skip_serializing_if = "DispatchRetrySummary::is_empty")]
    pub retries: DispatchRetrySummary,
}

/// Store input for recording a completed Herdr dispatch on a task.
#[derive(Debug, Clone)]
pub struct RecordDispatchInput {
    pub task_id: String,
    pub actor: String,
    pub agent_name: String,
    pub agent_kind: String,
    pub model: Option<String>,
    pub mode: DispatchMode,
    pub workspace_id: String,
    pub pane_id: String,
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub branch: String,
    pub claim_fencing: i64,
    pub retries: DispatchRetrySummary,
    /// Optional SHA-256 hex hash of the per-dispatch `QM_SESSION_TOKEN`.
    pub session_token_hash: Option<String>,
    /// Role bound to `session_token_hash` (`worker` or `reviewer`).
    pub session_role: Option<SessionRole>,
    /// Optional review round bound to a `reviewer` session token.
    pub session_review_round: Option<i32>,
    pub now: Option<SystemTime>,
}

/// Store input for recording a loud dispatch failure when a worker pane never
/// became ready or prime delivery failed after bounded retries.
#[derive(Debug, Clone)]
pub struct RecordDispatchFailureInput {
    pub task_id: String,
    pub actor: String,
    pub agent_name: String,
    pub agent_kind: String,
    pub model: Option<String>,
    pub mode: DispatchMode,
    pub workspace_id: String,
    pub pane_id: String,
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub branch: String,
    pub claim_fencing: i64,
    pub stage: String,
    pub attempts: u32,
    pub retries: DispatchRetrySummary,
    pub error: String,
    pub now: Option<SystemTime>,
}

/// Durable receipt returned after recording a loud dispatch failure.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DispatchFailureRecord {
    pub task_id: String,
    pub event_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_id: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_seq: Option<i32>,
    pub status: TaskStatus,
    pub failed_at: String,
}

/// Verification status of `QUARTERMASTER_TASK` (the Phase 3 worker attestation
/// fence) on an existing Herdr pane bound via `dispatch --attach`.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AttachFenceStatus {
    /// `QUARTERMASTER_TASK=<task_id>` was observed in the pane's live process environment.
    Armed,
    /// `QUARTERMASTER_TASK` is not set in the already-running pane's environment
    /// and could not be armed retroactively.
    Unarmed,
    /// The pane's process environment could not be inspected, so `QUARTERMASTER_TASK`
    /// could not be armed or verified on the already-running pane.
    Unverified,
}

impl AttachFenceStatus {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Armed => "armed",
            Self::Unarmed => "unarmed",
            Self::Unverified => "unverified",
        }
    }
}

/// Recorded attestation-fence verification state for an attached dispatch.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct AttachFenceState {
    pub status: AttachFenceStatus,
    pub armed: bool,
    pub env_var: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub verified_pid: Option<u32>,
    pub detail: String,
}

impl AttachFenceState {
    pub fn armed(verified_pid: Option<u32>, detail: impl Into<String>) -> Self {
        Self {
            status: AttachFenceStatus::Armed,
            armed: true,
            env_var: QM_WORKER_TASK_ENV.to_string(),
            verified_pid,
            detail: detail.into(),
        }
    }

    pub fn unarmed(verified_pid: Option<u32>, detail: impl Into<String>) -> Self {
        Self {
            status: AttachFenceStatus::Unarmed,
            armed: false,
            env_var: QM_WORKER_TASK_ENV.to_string(),
            verified_pid,
            detail: detail.into(),
        }
    }

    pub fn unverified(detail: impl Into<String>) -> Self {
        Self {
            status: AttachFenceStatus::Unverified,
            armed: false,
            env_var: QM_WORKER_TASK_ENV.to_string(),
            verified_pid: None,
            detail: detail.into(),
        }
    }
}

/// Store input for atomically binding an existing Herdr pane/worktree to a task
/// claim (`dispatch --attach`).
#[derive(Debug, Clone)]
pub struct RecordDispatchAttachInput {
    pub dispatch: RecordDispatchInput,
    pub ttl_seconds: Option<i64>,
    pub fence: AttachFenceState,
}

/// Durable receipt returned after atomically attaching an existing pane/worktree
/// to a task claim.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct AttachDispatchResult {
    pub dispatch: DispatchRecord,
    pub attach_event_id: String,
    pub fence: AttachFenceState,
    pub acquired_new_claim: bool,
}

/// Non-closed dispatched task surfaced in `catchup`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveDispatch {
    pub task_id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub claimed_by: String,
    pub dispatch: DispatchRecord,
}

/// Compact summary of a task's parent or child surfaced in `prime`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskRelationSummary {
    pub id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
}

/// Dependency edge surfaced in `prime`, ordered with blockers first.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PrimeDependency {
    pub id: i64,
    pub depends_on: String,
    pub is_external: bool,
    pub dep_type: DepType,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub depends_on_status: Option<TaskStatus>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub depends_on_title: Option<String>,
    pub unresolved_blocker: bool,
    pub created_at: String,
}

/// Worker identity and Phase 3 attestation fence status surfaced in `prime`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct WorkerIdentity {
    pub worker_context: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub worker_task: Option<String>,
    pub can_attest: bool,
    pub fence_notice: String,
}

impl WorkerIdentity {
    /// Builds worker identity and attestation fence status from the caller's
    /// `QUARTERMASTER_TASK` value, matching [`validate_attest_caller_context`].
    pub fn from_env_value(task_id: Option<&str>, worker_task_env: Option<&str>) -> Self {
        let worker_task = worker_task_env
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);
        let check_task = task_id.unwrap_or("");
        let can_attest = validate_attest_caller_context(check_task, worker_task.as_deref()).is_ok();
        match worker_task {
            Some(ref wt) => Self {
                worker_context: true,
                worker_task: Some(wt.clone()),
                can_attest,
                fence_notice: format!(
                    "Worker session ({QM_WORKER_TASK_ENV}={wt}): cannot attest any task close (`close --attest` is refused); attestation is coordinator/operator-only."
                ),
            },
            None => Self {
                worker_context: false,
                worker_task: None,
                can_attest,
                fence_notice: format!(
                    "Non-worker session ({QM_WORKER_TASK_ENV} unset). Dispatched worker sessions carry {QM_WORKER_TASK_ENV}=<id> and can never attest a close; attestation is coordinator/operator-only."
                ),
            },
        }
    }
}

/// Complete read-only session priming snapshot for one v1 task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PrimeData {
    pub id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    pub issue_type: String,
    pub task_kind: TaskKind,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub description: String,
    pub design: String,
    pub labels: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hold: Option<TaskHold>,
    pub hold_active: bool,
    pub claim: TaskClaim,
    pub claim_expired: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub parent: Option<TaskRelationSummary>,
    pub children: Vec<TaskRelationSummary>,
    pub total_children: i64,
    pub children_truncated: bool,
    pub dependencies: Vec<PrimeDependency>,
    pub criteria: CriteriaSet,
    pub criteria_digest: String,
    pub evidence_pointers: EvidencePointers,
    pub context_digest: String,
    pub notes: Vec<TaskNote>,
    pub total_notes: i64,
    pub notes_limit: i64,
    pub notes_truncated: bool,
    pub notes_omitted: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub latest_dispatch: Option<DispatchRecord>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_dispatch_failure: Option<DispatchFailureSummary>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_cleanup: Option<CleanupEventSummary>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_schedule_alert: Option<StuckScheduledTask>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_submission: Option<TaskSubmission>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recent_gate_artifacts: Vec<EvidenceArtifact>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub git_state: Option<GitWorktreeState>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub close_verdict: Option<CloseVerdict>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub latest_evaluation: Option<TaskEvaluationEntry>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pending_attestation: Option<PendingAttestation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_loop: Option<ReviewLoop>,
    #[serde(default, skip_serializing_if = "PrimeSiblingInbox::is_empty")]
    pub siblings: PrimeSiblingInbox,
    pub worker: WorkerIdentity,
    pub created_at: String,
    pub updated_at: String,
}

impl PrimeData {
    /// Projects this prime snapshot into the verification hand-off shape
    /// (`prime --verify`) containing the 1:1 [`EvaluationSkeleton`] for
    /// `close --eval`.
    pub fn to_verify_prime(&self) -> VerifyPrimeData {
        VerifyPrimeData {
            task_id: self.id.clone(),
            title: self.title.clone(),
            description: self.description.clone(),
            status: self.status,
            repo: self.repo.clone(),
            criteria: self.criteria.clone(),
            criteria_digest: self.criteria_digest.clone(),
            evidence_pointers: self.evidence_pointers.clone(),
            context_digest: self.context_digest.clone(),
            latest_evaluation: self.latest_evaluation.clone(),
            pending_attestation: self.pending_attestation.clone(),
            review_loop: self.review_loop.clone(),
            siblings: self.siblings.clone(),
            worker: self.worker.clone(),
            evaluation_skeleton: build_evaluation_skeleton(&self.criteria),
        }
    }
}

/// Machine-readable verification hand-off document emitted by `prime --verify`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct VerifyPrimeData {
    pub task_id: String,
    pub title: String,
    pub description: String,
    pub status: TaskStatus,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub criteria: CriteriaSet,
    pub criteria_digest: String,
    pub evidence_pointers: EvidencePointers,
    pub context_digest: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub latest_evaluation: Option<TaskEvaluationEntry>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pending_attestation: Option<PendingAttestation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub review_loop: Option<ReviewLoop>,
    #[serde(default, skip_serializing_if = "PrimeSiblingInbox::is_empty")]
    pub siblings: PrimeSiblingInbox,
    pub worker: WorkerIdentity,
    pub evaluation_skeleton: EvaluationSkeleton,
}

/// Sorts dependencies with blockers first:
/// 1. Unresolved `blocks` dependencies
/// 2. Resolved/external `blocks` dependencies
/// 3. Other dependency types (`related`, `discovered-from`)
///
/// Ties break deterministically by `depends_on` then `id`.
pub fn sort_prime_dependencies(deps: &mut [PrimeDependency]) {
    deps.sort_by(|a, b| {
        dep_sort_rank(a)
            .cmp(&dep_sort_rank(b))
            .then_with(|| a.depends_on.cmp(&b.depends_on))
            .then_with(|| a.id.cmp(&b.id))
    });
}

fn dep_sort_rank(dep: &PrimeDependency) -> u8 {
    if dep.dep_type == DepType::Blocks {
        if dep.unresolved_blocker {
            0
        } else {
            1
        }
    } else {
        2
    }
}

/// Formats the `DISPATCH:` note written to `qm.task_notes` when a task is
/// dispatched into Herdr. Intentionally omits PR/run URLs and `RAN:` prefixes
/// so recording a dispatch never alters `evaluation_context_digest`.
pub fn format_dispatch_note(input: &RecordDispatchInput) -> String {
    let model_part = input
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|m| format!(" model={m}"))
        .unwrap_or_default();
    let tab_part = input
        .tab_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|t| format!(" tab={t}"))
        .unwrap_or_default();
    let retries_part = if input.retries.is_empty() {
        String::new()
    } else {
        format!(
            " retries={} ({})",
            input.retries.count,
            one_line(&input.retries.format_breakdown())
        )
    };
    format!(
        "{DISPATCH_NOTE_PREFIX} started {} ({}){} as {} workspace={} pane={}{} worktree={} branch={} fencing={}{retries_part}",
        one_line(&input.agent_kind),
        input.mode.as_str(),
        model_part,
        one_line(&input.agent_name),
        one_line(&input.workspace_id),
        one_line(&input.pane_id),
        tab_part,
        one_line(&input.worktree_path),
        one_line(&input.branch),
        input.claim_fencing
    )
}

/// Formats the `DISPATCH:` note written to `qm.task_notes` when an existing
/// Herdr pane and worktree are bound via `dispatch --attach`. Records the exact
/// pane identity and fence state (stating explicitly when `QUARTERMASTER_TASK`
/// could not be armed on the already-running pane) on a single line with zero
/// `PR:`/`RUN:`/`RAN:` evidence pointers so `evaluation_context_digest` is never
/// perturbed.
pub fn format_dispatch_attach_note(
    dispatch: &RecordDispatchInput,
    fence: &AttachFenceState,
) -> String {
    let model_part = dispatch
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|m| format!(" model={m}"))
        .unwrap_or_default();
    let tab_part = dispatch
        .tab_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|t| format!(" tab={t}"))
        .unwrap_or_default();
    let detail_part = one_line(&fence.detail);
    let fence_suffix = if detail_part.is_empty() {
        format!("fence={}", fence.status.as_str())
    } else {
        format!("fence={} ({detail_part})", fence.status.as_str())
    };
    format!(
        "{DISPATCH_NOTE_PREFIX} attached {} ({}){} as {} workspace={} pane={}{} worktree={} branch={} fencing={} {fence_suffix}",
        one_line(&dispatch.agent_kind),
        dispatch.mode.as_str(),
        model_part,
        one_line(&dispatch.agent_name),
        one_line(&dispatch.workspace_id),
        one_line(&dispatch.pane_id),
        tab_part,
        one_line(&dispatch.worktree_path),
        one_line(&dispatch.branch),
        dispatch.claim_fencing,
    )
}

/// Formats the `DISPATCH FAILED:` note written to `qm.task_notes` when
/// readiness or prime delivery fails after bounded retries. States plainly that
/// prime was never delivered and keeps a single line without `RAN:` prefixes so
/// recording the failure never alters `evaluation_context_digest`.
pub fn format_dispatch_failed_note(input: &RecordDispatchFailureInput) -> String {
    let model_part = input
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|m| format!(" model={m}"))
        .unwrap_or_default();
    let tab_part = input
        .tab_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|t| format!(" tab={t}"))
        .unwrap_or_default();
    let retries_part = if input.retries.is_empty() {
        String::new()
    } else {
        format!(
            ", retries={} [{}]",
            input.retries.count,
            one_line(&input.retries.format_breakdown())
        )
    };
    format!(
        "{DISPATCH_FAILED_NOTE_PREFIX} prime was never delivered for {} ({}){} as {} workspace={} pane={}{} worktree={} branch={} fencing={} after {} attempt(s) (stage={}{retries_part}): {}",
        one_line(&input.agent_kind),
        input.mode.as_str(),
        model_part,
        one_line(&input.agent_name),
        one_line(&input.workspace_id),
        one_line(&input.pane_id),
        tab_part,
        one_line(&input.worktree_path),
        one_line(&input.branch),
        input.claim_fencing,
        input.attempts.max(1),
        one_line(&input.stage),
        one_line(&input.error),
    )
}

fn one_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

#[allow(dead_code)]
fn _cmp_assert(_: Ordering) {}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::close::extract_evidence_pointers;

    #[test]
    fn sorts_dependencies_with_unresolved_blockers_first() {
        let mut deps = vec![
            PrimeDependency {
                id: 1,
                depends_on: "t-rel001".to_string(),
                is_external: false,
                dep_type: DepType::Related,
                depends_on_status: Some(TaskStatus::Open),
                depends_on_title: None,
                unresolved_blocker: false,
                created_at: "2026-12-22T00:00:00Z".to_string(),
            },
            PrimeDependency {
                id: 2,
                depends_on: "t-blk002".to_string(),
                is_external: false,
                dep_type: DepType::Blocks,
                depends_on_status: Some(TaskStatus::Closed),
                depends_on_title: None,
                unresolved_blocker: false,
                created_at: "2026-12-22T00:00:00Z".to_string(),
            },
            PrimeDependency {
                id: 3,
                depends_on: "t-blk001".to_string(),
                is_external: false,
                dep_type: DepType::Blocks,
                depends_on_status: Some(TaskStatus::InProgress),
                depends_on_title: None,
                unresolved_blocker: true,
                created_at: "2026-12-22T00:00:00Z".to_string(),
            },
            PrimeDependency {
                id: 4,
                depends_on: "t-disc01".to_string(),
                is_external: false,
                dep_type: DepType::DiscoveredFrom,
                depends_on_status: Some(TaskStatus::Open),
                depends_on_title: None,
                unresolved_blocker: false,
                created_at: "2026-12-22T00:00:00Z".to_string(),
            },
        ];

        sort_prime_dependencies(&mut deps);
        let ids: Vec<&str> = deps.iter().map(|d| d.depends_on.as_str()).collect();
        assert_eq!(ids, vec!["t-blk001", "t-blk002", "t-disc01", "t-rel001"]);
    }

    #[test]
    fn worker_identity_surfaces_fence_when_quartermaster_task_set() {
        let worker = WorkerIdentity::from_env_value(Some("t-abc123"), Some("t-abc123"));
        assert!(worker.worker_context);
        assert!(!worker.can_attest);
        assert_eq!(worker.worker_task.as_deref(), Some("t-abc123"));
        assert!(worker.fence_notice.contains("cannot attest"));

        let human = WorkerIdentity::from_env_value(Some("t-abc123"), None);
        assert!(!human.worker_context);
        assert!(human.can_attest);
        assert!(human.worker_task.is_none());
        assert!(human.fence_notice.contains("coordinator/operator-only"));
    }

    #[test]
    fn dispatch_note_does_not_introduce_evidence_pointers() {
        let note_body = format_dispatch_note(&RecordDispatchInput {
            task_id: "t-abc123".to_string(),
            actor: "claude".to_string(),
            agent_name: "t-abc123".to_string(),
            agent_kind: "claude".to_string(),
            model: Some("claude-opus-5-5".to_string()),
            mode: DispatchMode::Verify,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/data/worktrees/herdr-quartermaster/t-abc123".to_string(),
            branch: "tj/t-abc123-verify".to_string(),
            claim_fencing: 2,
            retries: DispatchRetrySummary::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        });
        assert!(note_body.starts_with(DISPATCH_NOTE_PREFIX));
        assert!(note_body.contains("workspace=w1"));
        assert!(note_body.contains("pane=w1:p1"));
        assert!(note_body.contains("worktree=/data/worktrees/herdr-quartermaster/t-abc123"));

        let ptrs = extract_evidence_pointers(&[TaskNote {
            id: 1,
            seq: 1,
            actor: "claude".to_string(),
            body: note_body,
            created_at: "2026-12-22T00:00:00Z".to_string(),
        }]);
        assert!(ptrs.pr_urls.is_empty());
        assert!(ptrs.run_urls.is_empty());
        assert!(ptrs.ran_lines.is_empty());
    }

    #[test]
    fn dispatch_failed_note_states_prime_never_delivered_and_adds_no_evidence_pointers() {
        assert_eq!(EVENT_TASK_DISPATCH_FAILED, "task.dispatch_failed");
        let note_body = format_dispatch_failed_note(&RecordDispatchFailureInput {
            task_id: "t-abc123".to_string(),
            actor: "claude".to_string(),
            agent_name: "t-abc123".to_string(),
            agent_kind: "claude".to_string(),
            model: Some("model-x".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/data/worktrees/repo/t-abc123".to_string(),
            branch: "tj/t-abc123-fix".to_string(),
            claim_fencing: 1,
            stage: "readiness".to_string(),
            attempts: 4,
            retries: DispatchRetrySummary::default(),
            error: "agent_not_ready\nRAN: should stay single line".to_string(),
            now: None,
        });
        assert!(note_body.starts_with(DISPATCH_FAILED_NOTE_PREFIX));
        assert!(note_body.contains("prime was never delivered"));
        assert!(note_body.contains("workspace=w1"));
        assert!(note_body.contains("pane=w1:p1"));
        assert!(note_body.contains("stage=readiness"));
        assert!(note_body.contains("4 attempt(s)"));
        assert!(!note_body.contains('\n'));

        let ptrs = extract_evidence_pointers(&[TaskNote {
            id: 2,
            seq: 1,
            actor: "claude".to_string(),
            body: note_body,
            created_at: "2026-12-22T00:00:00Z".to_string(),
        }]);
        assert!(ptrs.pr_urls.is_empty());
        assert!(ptrs.run_urls.is_empty());
        assert!(ptrs.ran_lines.is_empty());
    }

    #[test]
    fn dispatch_attach_note_records_pane_and_fence_without_evidence_pointers() {
        assert_eq!(EVENT_TASK_DISPATCH_ATTACHED, "task.dispatch_attached");
        let dispatch = RecordDispatchInput {
            task_id: "t-abc123".to_string(),
            actor: "agy".to_string(),
            agent_name: "t-abc123".to_string(),
            agent_kind: "agy".to_string(),
            model: Some("model-x".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w1RF".to_string(),
            pane_id: "w1RF:p1".to_string(),
            tab_id: Some("w1RF:t1".to_string()),
            worktree_path: "/data/worktrees/herdr-quartermaster/t-abc123".to_string(),
            branch: "tj/fix-attach".to_string(),
            claim_fencing: 3,
            retries: DispatchRetrySummary::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        };

        let armed = format_dispatch_attach_note(
            &dispatch,
            &AttachFenceState::armed(
                Some(4242),
                "QUARTERMASTER_TASK=t-abc123 verified in pane w1RF:p1 (agy pid 4242)",
            ),
        );
        assert!(armed.starts_with(DISPATCH_NOTE_PREFIX));
        assert!(armed.contains("attached agy (work)"));
        assert!(armed.contains("pane=w1RF:p1"));
        assert!(armed.contains("fencing=3"));
        assert!(armed.contains("fence=armed"));
        assert!(!armed.contains('\n'));

        let unarmed = format_dispatch_attach_note(
            &dispatch,
            &AttachFenceState::unarmed(
                Some(4242),
                "QUARTERMASTER_TASK could not be armed on already-running pane w1RF:p1\nRAN: stays single line",
            ),
        );
        assert!(unarmed.starts_with(DISPATCH_NOTE_PREFIX));
        assert!(unarmed.contains("fence=unarmed"));
        assert!(unarmed.contains("QUARTERMASTER_TASK could not be armed"));
        assert!(!unarmed.contains('\n'));

        let unverified = format_dispatch_attach_note(
            &dispatch,
            &AttachFenceState::unverified(
                "QUARTERMASTER_TASK could not be armed or verified on already-running pane w1RF:p1",
            ),
        );
        assert!(unverified.contains("fence=unverified"));

        for (idx, body) in [armed, unarmed, unverified].into_iter().enumerate() {
            let ptrs = extract_evidence_pointers(&[TaskNote {
                id: idx as i64 + 10,
                seq: idx as i32 + 1,
                actor: "agy".to_string(),
                body,
                created_at: "2026-12-22T00:00:00Z".to_string(),
            }]);
            assert!(ptrs.pr_urls.is_empty());
            assert!(ptrs.run_urls.is_empty());
            assert!(ptrs.ran_lines.is_empty());
        }
    }

    #[test]
    fn dispatch_retry_summary_records_counts_and_formats_notes_without_evidence_pointers() {
        let mut retries = DispatchRetrySummary::default();
        assert!(retries.is_empty());
        retries.record("agent_pane_busy");
        retries.record("agent_pane_busy");
        retries.record("agent_not_ready");
        assert!(!retries.is_empty());
        assert_eq!(retries.count, 3);
        assert_eq!(retries.by_error_kind.get("agent_pane_busy"), Some(&2));
        assert_eq!(retries.by_error_kind.get("agent_not_ready"), Some(&1));
        assert_eq!(
            retries.format_breakdown(),
            "agent_not_ready=1,agent_pane_busy=2"
        );

        let disp_note = format_dispatch_note(&RecordDispatchInput {
            task_id: "t-abc123".to_string(),
            actor: "agy".to_string(),
            agent_name: "t-abc123".to_string(),
            agent_kind: "agy".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/data/worktrees/demo/t-abc123".to_string(),
            branch: "tj/retry".to_string(),
            claim_fencing: 1,
            retries: retries.clone(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        });
        assert!(disp_note.starts_with(DISPATCH_NOTE_PREFIX));
        assert!(disp_note.contains("retries=3 (agent_not_ready=1,agent_pane_busy=2)"));
        assert!(!disp_note.contains('\n'));

        let fail_note = format_dispatch_failed_note(&RecordDispatchFailureInput {
            task_id: "t-abc123".to_string(),
            actor: "agy".to_string(),
            agent_name: "t-abc123".to_string(),
            agent_kind: "agy".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/data/worktrees/demo/t-abc123".to_string(),
            branch: "tj/retry".to_string(),
            claim_fencing: 1,
            stage: "agent_start".to_string(),
            attempts: 4,
            retries,
            error:
                "herdr agent.start: agent_pane_busy: target pane w1:p1 is not an available shell"
                    .to_string(),
            now: None,
        });
        assert!(fail_note.starts_with(DISPATCH_FAILED_NOTE_PREFIX));
        assert!(fail_note.contains("prime was never delivered"));
        assert!(fail_note
            .contains("stage=agent_start, retries=3 [agent_not_ready=1,agent_pane_busy=2]"));
        assert!(!fail_note.contains('\n'));

        for (idx, body) in [disp_note, fail_note].into_iter().enumerate() {
            let ptrs = extract_evidence_pointers(&[TaskNote {
                id: idx as i64 + 20,
                seq: idx as i32 + 1,
                actor: "agy".to_string(),
                body,
                created_at: "2026-12-23T00:00:00Z".to_string(),
            }]);
            assert!(ptrs.pr_urls.is_empty());
            assert!(ptrs.run_urls.is_empty());
            assert!(ptrs.ran_lines.is_empty());
        }
    }
}
