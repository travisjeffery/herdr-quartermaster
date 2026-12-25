use std::time::{Duration, SystemTime};

use serde::{Deserialize, Serialize};

use crate::prime::DispatchRecord;
use crate::state::HerdrAgentState;

/// Default grace window after a task is closed before an `idle` or `done`
/// interactive agent pane is torn down by cleanup (1 hour).
pub const DEFAULT_CLEANUP_IDLE_GRACE_SECS: u64 = 3_600;

/// Canonical `qm.events` kind recorded on every post-close or standalone
/// cleanup attempt (referencing the task's dispatch record without deleting or
/// altering it).
pub const EVENT_TASK_CLEANUP: &str = "task.cleanup";

/// Prefix used on system-generated cleanup notes (`qm.task_notes`).
/// Intentionally emits single-line summaries with zero `PR:`/`RUN:`/`RAN:`
/// evidence pointers so recording cleanup never perturbs
/// `evaluation_context_digest`.
pub const CLEANUP_NOTE_PREFIX: &str = "CLEANUP:";

/// Reports whether a Herdr agent status represents a genuinely live worker
/// (not stopped, failed, exited, or dead). Used by the review loop and by
/// cleanup's foreign-agent shared-workspace guard.
///
/// Delegates to [`HerdrAgentState::from_status`] so all crates share one
/// canonical Herdr status parser.
pub fn is_live_worker_status(status: &str) -> bool {
    HerdrAgentState::from_status(Some(status)).is_live()
}

/// Reports whether a Herdr agent status is a settled interactive state (`idle`
/// or `done`) eligible for closed-task teardown once the grace window elapses.
/// Actively running (`working`), approval-waiting (`blocked`), and unclassified
/// (`unknown`/empty) agents are never eligible for grace-window teardown.
///
/// Delegates to [`HerdrAgentState::from_status`].
pub fn is_idle_or_done_worker_status(status: &str) -> bool {
    HerdrAgentState::from_status(Some(status)).is_idle_or_done()
}

/// Cleanup teardown eligibility decision for one Herdr agent attached to a
/// closed task's dispatch target.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WorkerTeardownDecision {
    /// Agent is already exited/stopped/failed/dead; tear down immediately.
    EligibleExited,
    /// Agent is `idle` or `done` and the closed task's grace window has elapsed.
    EligibleIdleGraceExpired { elapsed: Duration, grace: Duration },
    /// Agent is actively working, blocked, or unclassified; never tear down.
    BlockedActive,
    /// Agent is `idle` or `done`, but the closed task is still within the grace
    /// window (or `closed_at` is missing/in the future); defer teardown.
    BlockedWithinGrace {
        remaining: Option<Duration>,
        grace: Duration,
    },
}

impl WorkerTeardownDecision {
    pub fn blocks_teardown(self) -> bool {
        matches!(self, Self::BlockedActive | Self::BlockedWithinGrace { .. })
    }
}

/// Evaluates whether a Herdr agent on a closed task blocks teardown under the
/// configured `idle_grace` window (default: 1h).
///
/// - Exited/stopped/failed/dead agents are immediately eligible.
/// - `working`, `blocked`, `unknown`, and unrecognized statuses always block.
/// - `idle` and `done` agents block until `now >= closed_at + idle_grace`.
///   Missing or future `closed_at` fails safe by blocking until verified.
pub fn evaluate_cleanup_worker_teardown(
    status: &str,
    closed_at: Option<SystemTime>,
    now: SystemTime,
    idle_grace: Duration,
) -> WorkerTeardownDecision {
    if !is_live_worker_status(status) {
        return WorkerTeardownDecision::EligibleExited;
    }
    if !is_idle_or_done_worker_status(status) {
        return WorkerTeardownDecision::BlockedActive;
    }
    let Some(closed_ts) = closed_at else {
        return WorkerTeardownDecision::BlockedWithinGrace {
            remaining: None,
            grace: idle_grace,
        };
    };
    let Ok(elapsed) = now.duration_since(closed_ts) else {
        return WorkerTeardownDecision::BlockedWithinGrace {
            remaining: Some(idle_grace),
            grace: idle_grace,
        };
    };
    if elapsed >= idle_grace {
        WorkerTeardownDecision::EligibleIdleGraceExpired {
            elapsed,
            grace: idle_grace,
        }
    } else {
        WorkerTeardownDecision::BlockedWithinGrace {
            remaining: Some(idle_grace.saturating_sub(elapsed)),
            grace: idle_grace,
        }
    }
}

/// Formats a [`Duration`] concisely for cleanup reasons (e.g. `1h`, `45m`,
/// `1h30m`, `30s`, `0s`).
pub fn format_grace_duration(d: Duration) -> String {
    let total_secs = d.as_secs();
    if total_secs == 0 {
        return "0s".to_string();
    }
    let days = total_secs / 86_400;
    let rem = total_secs % 86_400;
    let hours = rem / 3_600;
    let rem = rem % 3_600;
    let mins = rem / 60;
    let secs = rem % 60;

    let mut out = String::new();
    if days > 0 {
        out.push_str(&format!("{days}d"));
    }
    if hours > 0 {
        out.push_str(&format!("{hours}h"));
    }
    if mins > 0 {
        out.push_str(&format!("{mins}m"));
    }
    if secs > 0 && days == 0 && hours == 0 {
        out.push_str(&format!("{secs}s"));
    }
    if out.is_empty() {
        out.push_str(&format!("{total_secs}s"));
    }
    out
}

fn is_false(v: &bool) -> bool {
    !*v
}

/// How a cleanup run was triggered.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CleanupTrigger {
    PostClose,
    Manual,
    Sweep,
}

impl CleanupTrigger {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::PostClose => "post_close",
            Self::Manual => "manual",
            Self::Sweep => "sweep",
        }
    }
}

/// Action taken (or previewed in dry-run) for a recorded Herdr workspace/pane.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum HerdrCleanupAction {
    WorkspaceClosed,
    PaneClosed,
    AlreadyGone,
    SkippedLiveWorker,
    SkippedSharedTarget,
    NotApplicable,
    WouldCloseWorkspace,
    WouldClosePane,
    Failed,
}

impl HerdrCleanupAction {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::WorkspaceClosed => "workspace_closed",
            Self::PaneClosed => "pane_closed",
            Self::AlreadyGone => "already_gone",
            Self::SkippedLiveWorker => "skipped_live_worker",
            Self::SkippedSharedTarget => "skipped_shared_target",
            Self::NotApplicable => "not_applicable",
            Self::WouldCloseWorkspace => "would_close_workspace",
            Self::WouldClosePane => "would_close_pane",
            Self::Failed => "failed",
        }
    }

    pub fn is_clean_or_gone(self) -> bool {
        matches!(
            self,
            Self::WorkspaceClosed | Self::PaneClosed | Self::AlreadyGone | Self::NotApplicable
        )
    }
}

/// Structured outcome for one Herdr workspace/pane teardown target.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct HerdrCleanupOutcome {
    pub action: HerdrCleanupAction,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub live_agent_status: Option<String>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub shared_workspace: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
}

/// Structured reason a git worktree was preserved in place rather than removed.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum WorktreePreserveReason {
    Dirty,
    Unmerged,
    Both,
    MainCheckout,
    NotGitWorktree,
    RepoUnavailable,
    SharedWithActiveTask,
}

impl WorktreePreserveReason {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Dirty => "dirty",
            Self::Unmerged => "unmerged",
            Self::Both => "dirty+unmerged",
            Self::MainCheckout => "main_checkout",
            Self::NotGitWorktree => "not_git_worktree",
            Self::RepoUnavailable => "repo_unavailable",
            Self::SharedWithActiveTask => "shared_with_active_task",
        }
    }
}

/// Action taken (or previewed in dry-run) for a task's recorded git worktree.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum WorktreeCleanupAction {
    Removed,
    AlreadyGone,
    Preserved,
    SkippedLiveWorker,
    SkippedHerdrUnverified,
    NotApplicable,
    WouldRemove,
    Failed,
}

impl WorktreeCleanupAction {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Removed => "removed",
            Self::AlreadyGone => "already_gone",
            Self::Preserved => "preserved",
            Self::SkippedLiveWorker => "skipped_live_worker",
            Self::SkippedHerdrUnverified => "skipped_herdr_unverified",
            Self::NotApplicable => "not_applicable",
            Self::WouldRemove => "would_remove",
            Self::Failed => "failed",
        }
    }

    pub fn is_clean_or_gone(self) -> bool {
        matches!(
            self,
            Self::Removed | Self::AlreadyGone | Self::NotApplicable
        )
    }
}

/// Structured outcome for a task's git worktree cleanup evaluation.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct WorktreeCleanupOutcome {
    pub action: WorktreeCleanupAction,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preserve_reason: Option<WorktreePreserveReason>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub dirty: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub unmerged: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub checked_out_branch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub main_ref: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
}

impl WorktreeCleanupOutcome {
    pub fn not_applicable(reason: impl Into<String>) -> Self {
        Self {
            action: WorktreeCleanupAction::NotApplicable,
            path: None,
            preserve_reason: None,
            dirty: false,
            unmerged: false,
            checked_out_branch: None,
            main_ref: None,
            reason: reason.into(),
        }
    }
}

/// Action taken (or previewed in dry-run) for a task's local git branch(es).
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum BranchCleanupAction {
    Deleted,
    AlreadyGone,
    Preserved,
    SkippedLiveWorker,
    SkippedHerdrUnverified,
    NotApplicable,
    WouldDelete,
    Failed,
}

impl BranchCleanupAction {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Deleted => "deleted",
            Self::AlreadyGone => "already_gone",
            Self::Preserved => "preserved",
            Self::SkippedLiveWorker => "skipped_live_worker",
            Self::SkippedHerdrUnverified => "skipped_herdr_unverified",
            Self::NotApplicable => "not_applicable",
            Self::WouldDelete => "would_delete",
            Self::Failed => "failed",
        }
    }

    pub fn is_clean_or_gone(self) -> bool {
        matches!(
            self,
            Self::Deleted | Self::AlreadyGone | Self::NotApplicable
        )
    }
}

/// Structured outcome for a task's local git branch cleanup evaluation.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct BranchCleanupOutcome {
    pub action: BranchCleanupAction,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub deleted_branches: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub preserved_branches: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
}

impl BranchCleanupOutcome {
    pub fn not_applicable(reason: impl Into<String>) -> Self {
        Self {
            action: BranchCleanupAction::NotApplicable,
            branch: None,
            deleted_branches: Vec::new(),
            preserved_branches: Vec::new(),
            reason: reason.into(),
        }
    }
}

/// Overall classification for one task cleanup execution.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CleanupOverallOutcome {
    Cleaned,
    AlreadyClean,
    Preserved,
    SkippedLiveWorker,
    Partial,
    Failed,
    NoDispatch,
    DryRun,
}

impl CleanupOverallOutcome {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Cleaned => "cleaned",
            Self::AlreadyClean => "already_clean",
            Self::Preserved => "preserved",
            Self::SkippedLiveWorker => "skipped_live_worker",
            Self::Partial => "partial",
            Self::Failed => "failed",
            Self::NoDispatch => "no_dispatch",
            Self::DryRun => "dry_run",
        }
    }

    pub fn is_clean_terminal(self) -> bool {
        matches!(self, Self::Cleaned | Self::AlreadyClean)
    }

    /// Reports whether this recorded cleanup outcome still needs a future retry
    /// sweep (deferred because a live worker was still attached, partially
    /// completed, or failed). Deliberately preserved dirty/unmerged worktrees
    /// and clean terminal outcomes are not pending retries.
    pub fn is_pending_cleanup(self) -> bool {
        matches!(self, Self::SkippedLiveWorker | Self::Partial | Self::Failed)
    }
}

/// Normalized Herdr cleanup state for duplicate-record suppression.
/// Collapses clean/gone actions so a subsequent observation of an
/// already-closed target matches the prior closing event, and ignores
/// transient live-agent status wording (`working`/`idle`/`done`) while
/// preserving target identity and failure/shared reasons.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum HerdrOutcomeFingerprint {
    Clean,
    SkippedLiveWorker {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        workspace_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pane_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        agent_name: Option<String>,
    },
    SkippedSharedTarget {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        workspace_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pane_id: Option<String>,
        #[serde(default, skip_serializing_if = "is_false")]
        shared_workspace: bool,
        reason: String,
    },
    Failed {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        workspace_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pane_id: Option<String>,
        reason: String,
    },
    Other {
        action: HerdrCleanupAction,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        workspace_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pane_id: Option<String>,
        reason: String,
    },
}

impl HerdrOutcomeFingerprint {
    pub fn from_outcome(o: &HerdrCleanupOutcome) -> Self {
        if o.action.is_clean_or_gone() {
            return Self::Clean;
        }
        match o.action {
            HerdrCleanupAction::SkippedLiveWorker => Self::SkippedLiveWorker {
                workspace_id: norm_opt_str(o.workspace_id.as_deref()),
                pane_id: norm_opt_str(o.pane_id.as_deref()),
                agent_name: norm_opt_str(o.agent_name.as_deref()),
            },
            HerdrCleanupAction::SkippedSharedTarget => Self::SkippedSharedTarget {
                workspace_id: norm_opt_str(o.workspace_id.as_deref()),
                pane_id: norm_opt_str(o.pane_id.as_deref()),
                shared_workspace: o.shared_workspace,
                reason: one_line_safe(&o.reason),
            },
            HerdrCleanupAction::Failed => Self::Failed {
                workspace_id: norm_opt_str(o.workspace_id.as_deref()),
                pane_id: norm_opt_str(o.pane_id.as_deref()),
                reason: one_line_safe(&o.reason),
            },
            other => Self::Other {
                action: other,
                workspace_id: norm_opt_str(o.workspace_id.as_deref()),
                pane_id: norm_opt_str(o.pane_id.as_deref()),
                reason: one_line_safe(&o.reason),
            },
        }
    }
}

/// Normalized git worktree cleanup state for duplicate-record suppression.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum WorktreeOutcomeFingerprint {
    Clean,
    Preserved {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        preserve_reason: Option<WorktreePreserveReason>,
        #[serde(default, skip_serializing_if = "is_false")]
        dirty: bool,
        #[serde(default, skip_serializing_if = "is_false")]
        unmerged: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        checked_out_branch: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        main_ref: Option<String>,
        reason: String,
    },
    SkippedLiveWorker {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<String>,
    },
    SkippedHerdrUnverified {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<String>,
    },
    Failed {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<String>,
        reason: String,
    },
    Other {
        action: WorktreeCleanupAction,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<String>,
        reason: String,
    },
}

impl WorktreeOutcomeFingerprint {
    pub fn from_outcome(o: &WorktreeCleanupOutcome) -> Self {
        if o.action.is_clean_or_gone() {
            return Self::Clean;
        }
        match o.action {
            WorktreeCleanupAction::Preserved => Self::Preserved {
                path: norm_opt_str(o.path.as_deref()),
                preserve_reason: o.preserve_reason,
                dirty: o.dirty,
                unmerged: o.unmerged,
                checked_out_branch: norm_opt_str(o.checked_out_branch.as_deref()),
                main_ref: norm_opt_str(o.main_ref.as_deref()),
                reason: one_line_safe(&o.reason),
            },
            WorktreeCleanupAction::SkippedLiveWorker => Self::SkippedLiveWorker {
                path: norm_opt_str(o.path.as_deref()),
            },
            WorktreeCleanupAction::SkippedHerdrUnverified => Self::SkippedHerdrUnverified {
                path: norm_opt_str(o.path.as_deref()),
            },
            WorktreeCleanupAction::Failed => Self::Failed {
                path: norm_opt_str(o.path.as_deref()),
                reason: one_line_safe(&o.reason),
            },
            other => Self::Other {
                action: other,
                path: norm_opt_str(o.path.as_deref()),
                reason: one_line_safe(&o.reason),
            },
        }
    }
}

/// Normalized git branch cleanup state for duplicate-record suppression.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum BranchOutcomeFingerprint {
    Clean,
    Preserved {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        branch: Option<String>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        preserved_branches: Vec<String>,
        reason: String,
    },
    SkippedLiveWorker {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        branch: Option<String>,
    },
    SkippedHerdrUnverified {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        branch: Option<String>,
    },
    Failed {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        branch: Option<String>,
        reason: String,
    },
    Other {
        action: BranchCleanupAction,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        branch: Option<String>,
        reason: String,
    },
}

impl BranchOutcomeFingerprint {
    pub fn from_outcome(o: &BranchCleanupOutcome) -> Self {
        if o.action.is_clean_or_gone() {
            return Self::Clean;
        }
        match o.action {
            BranchCleanupAction::Preserved => Self::Preserved {
                branch: norm_opt_str(o.branch.as_deref()),
                preserved_branches: o
                    .preserved_branches
                    .iter()
                    .map(|b| b.trim().to_string())
                    .filter(|b| !b.is_empty())
                    .collect(),
                reason: one_line_safe(&o.reason),
            },
            BranchCleanupAction::SkippedLiveWorker => Self::SkippedLiveWorker {
                branch: norm_opt_str(o.branch.as_deref()),
            },
            BranchCleanupAction::SkippedHerdrUnverified => Self::SkippedHerdrUnverified {
                branch: norm_opt_str(o.branch.as_deref()),
            },
            BranchCleanupAction::Failed => Self::Failed {
                branch: norm_opt_str(o.branch.as_deref()),
                reason: one_line_safe(&o.reason),
            },
            other => Self::Other {
                action: other,
                branch: norm_opt_str(o.branch.as_deref()),
                reason: one_line_safe(&o.reason),
            },
        }
    }
}

/// Canonical per-dispatch outcome fingerprint used to suppress duplicate
/// `task.cleanup` events and `CLEANUP:` notes across repeated sweeps when the
/// observed outcome has not changed.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CleanupOutcomeFingerprint {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    pub outcome: CleanupOverallOutcome,
    pub herdr_all_clean: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub herdr: Vec<HerdrOutcomeFingerprint>,
    pub worktree: WorktreeOutcomeFingerprint,
    pub branch: BranchOutcomeFingerprint,
}

impl CleanupOutcomeFingerprint {
    pub fn from_parts(
        dispatch_event_id: Option<&str>,
        outcome: CleanupOverallOutcome,
        herdr: &[HerdrCleanupOutcome],
        worktree: &WorktreeCleanupOutcome,
        branch: &BranchCleanupOutcome,
    ) -> Self {
        let herdr_all_clean = herdr.iter().all(|h| h.action.is_clean_or_gone());
        let norm_herdr = if herdr_all_clean {
            Vec::new()
        } else {
            herdr
                .iter()
                .map(HerdrOutcomeFingerprint::from_outcome)
                .collect()
        };
        Self {
            dispatch_event_id: norm_opt_str(dispatch_event_id),
            outcome,
            herdr_all_clean,
            herdr: norm_herdr,
            worktree: WorktreeOutcomeFingerprint::from_outcome(worktree),
            branch: BranchOutcomeFingerprint::from_outcome(branch),
        }
    }
}

fn norm_opt_str(s: Option<&str>) -> Option<String> {
    s.map(str::trim)
        .filter(|v| !v.is_empty())
        .map(ToString::to_string)
}

/// Complete report for cleaning up one task's recorded dispatch machinery.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TaskCleanupReport {
    pub task_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_title: Option<String>,
    pub trigger: CleanupTrigger,
    #[serde(default, skip_serializing_if = "is_false")]
    pub dry_run: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub noop: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub record_suppressed: bool,
    pub outcome: CleanupOverallOutcome,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    pub dispatches_evaluated: usize,
    #[serde(default)]
    pub herdr: Vec<HerdrCleanupOutcome>,
    pub worktree: WorktreeCleanupOutcome,
    pub branch: BranchCleanupOutcome,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub event_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_seq: Option<i32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub warnings: Vec<String>,
}

impl TaskCleanupReport {
    /// Returns true if any Herdr, worktree, or branch operation failed.
    pub fn has_failure(&self) -> bool {
        self.outcome == CleanupOverallOutcome::Failed
            || self
                .herdr
                .iter()
                .any(|h| h.action == HerdrCleanupAction::Failed)
            || self.worktree.action == WorktreeCleanupAction::Failed
            || self.branch.action == BranchCleanupAction::Failed
    }

    /// Returns true if this execution closed a Herdr workspace/pane, removed a
    /// git worktree, or deleted a local branch.
    pub fn has_mutation(&self) -> bool {
        self.herdr.iter().any(|h| {
            matches!(
                h.action,
                HerdrCleanupAction::WorkspaceClosed | HerdrCleanupAction::PaneClosed
            )
        }) || self.worktree.action == WorktreeCleanupAction::Removed
            || self.branch.action == BranchCleanupAction::Deleted
    }

    /// Computes the canonical per-dispatch outcome fingerprint used to suppress
    /// duplicate cleanup records across repeated runs with unchanged outcomes.
    pub fn outcome_fingerprint(&self) -> CleanupOutcomeFingerprint {
        CleanupOutcomeFingerprint::from_parts(
            self.dispatch_event_id.as_deref(),
            self.outcome,
            &self.herdr,
            &self.worktree,
            &self.branch,
        )
    }

    /// Returns true when the task still appears to have live machinery (or an
    /// unresolved probe error) that makes it a candidate for `--sweep`.
    pub fn has_live_machinery(&self) -> bool {
        let herdr_live = self.herdr.iter().any(|h| {
            !matches!(
                h.action,
                HerdrCleanupAction::AlreadyGone | HerdrCleanupAction::NotApplicable
            )
        });
        let wt_live = !matches!(
            self.worktree.action,
            WorktreeCleanupAction::AlreadyGone | WorktreeCleanupAction::NotApplicable
        );
        let branch_live = !matches!(
            self.branch.action,
            BranchCleanupAction::AlreadyGone | BranchCleanupAction::NotApplicable
        );
        herdr_live || wt_live || branch_live
    }
}

/// Summary report returned by `quartermaster-rs cleanup --sweep`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CleanupSweepReport {
    pub dry_run: bool,
    #[serde(default, skip_serializing_if = "is_false")]
    pub skipped_locked: bool,
    pub scanned_closed_tasks: usize,
    pub candidates: usize,
    pub cleaned: usize,
    pub preserved: usize,
    pub skipped_live_worker: usize,
    pub failed: usize,
    pub already_clean: usize,
    pub tasks: Vec<TaskCleanupReport>,
}

/// Summary of the latest `task.cleanup` event stored for a task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CleanupEventSummary {
    pub event_id: String,
    pub cleaned_at: String,
    pub actor: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    pub outcome: CleanupOverallOutcome,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fingerprint: Option<CleanupOutcomeFingerprint>,
}

/// Closed task whose latest recorded `task.cleanup` outcome is still
/// deferred/pending retry (e.g. `skipped_live_worker`, `partial`, `failed`),
/// surfaced by `quartermaster catchup`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PendingCleanupTask {
    pub task_id: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
    pub outcome: CleanupOverallOutcome,
    pub cleaned_at: String,
    pub event_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
}

/// Extracts a concise single-line reason explaining why a cleanup outcome is
/// still pending retry.
pub fn summarize_pending_cleanup_reason(
    herdr: &[HerdrCleanupOutcome],
    worktree: &WorktreeCleanupOutcome,
    branch: &BranchCleanupOutcome,
) -> Option<String> {
    for h in herdr {
        if !h.action.is_clean_or_gone() && !h.reason.trim().is_empty() {
            return Some(one_line_safe(&h.reason));
        }
    }
    if !worktree.action.is_clean_or_gone() && !worktree.reason.trim().is_empty() {
        return Some(one_line_safe(&worktree.reason));
    }
    if !branch.action.is_clean_or_gone() && !branch.reason.trim().is_empty() {
        return Some(one_line_safe(&branch.reason));
    }
    None
}

/// Closed task carrying at least one recorded `task.dispatched` event (input to
/// `cleanup --sweep`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ClosedDispatchedTask {
    pub task_id: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
    pub dispatches: Vec<DispatchRecord>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_cleanup: Option<CleanupEventSummary>,
}

/// Store write input for recording a cleanup outcome event + `CLEANUP:` note
/// without altering or deleting the task row, verdict, or dispatch record.
#[derive(Debug, Clone)]
pub struct RecordCleanupInput {
    pub task_id: String,
    pub actor: String,
    pub report: TaskCleanupReport,
    pub now: Option<SystemTime>,
}

/// Durable receipt returned by `WriteStore::record_cleanup`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct RecordedCleanup {
    pub event_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_id: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note_seq: Option<i32>,
    pub recorded_at: String,
}

/// Formats a concise, single-line `CLEANUP:` note recording what was closed,
/// removed, preserved (with path and reason), skipped (with reason), or failed
/// (with reason). Guarantees zero `PR:`/`RUN:`/`RAN:` evidence pointers so
/// recording cleanup never alters `evaluation_context_digest`.
pub fn format_cleanup_note(report: &TaskCleanupReport) -> String {
    let mut parts: Vec<String> = Vec::new();
    parts.push(format!(
        "outcome={} trigger={}",
        report.outcome.as_str(),
        report.trigger.as_str()
    ));
    if let Some(ref disp_evt) = report.dispatch_event_id {
        let trimmed = disp_evt.trim();
        if !trimmed.is_empty() {
            parts.push(format!("dispatch={trimmed}"));
        }
    }

    if report.herdr.is_empty() {
        parts.push("herdr=none".to_string());
    } else {
        let mut h_items = Vec::with_capacity(report.herdr.len());
        for h in &report.herdr {
            let target = match (&h.workspace_id, &h.pane_id) {
                (Some(ws), Some(p)) if !ws.is_empty() && !p.is_empty() => format!("{ws}/{p}"),
                (Some(ws), _) if !ws.is_empty() => ws.clone(),
                (_, Some(p)) if !p.is_empty() => p.clone(),
                _ => "-".to_string(),
            };
            let mut item = format!("{}({})", h.action.as_str(), one_line_safe(&target));
            if !h.reason.trim().is_empty() {
                item.push_str(&format!(": {}", one_line_safe(&h.reason)));
            }
            h_items.push(item);
        }
        parts.push(format!("herdr=[{}]", h_items.join("; ")));
    }

    let mut wt_part = format!("worktree={}", report.worktree.action.as_str());
    if let Some(ref path) = report.worktree.path {
        if !path.trim().is_empty() {
            wt_part.push_str(&format!("({})", one_line_safe(path)));
        }
    }
    if let Some(reason_kind) = report.worktree.preserve_reason {
        wt_part.push_str(&format!(" [{}]", reason_kind.as_str()));
    }
    if !report.worktree.reason.trim().is_empty() {
        wt_part.push_str(&format!(": {}", one_line_safe(&report.worktree.reason)));
    }
    parts.push(wt_part);

    let mut br_part = format!("branch={}", report.branch.action.as_str());
    if !report.branch.deleted_branches.is_empty() {
        br_part.push_str(&format!(
            "(deleted={})",
            one_line_safe(&report.branch.deleted_branches.join(","))
        ));
    } else if !report.branch.preserved_branches.is_empty() {
        br_part.push_str(&format!(
            "(preserved={})",
            one_line_safe(&report.branch.preserved_branches.join(","))
        ));
    } else if let Some(ref b) = report.branch.branch {
        if !b.trim().is_empty() {
            br_part.push_str(&format!("({})", one_line_safe(b)));
        }
    }
    if !report.branch.reason.trim().is_empty() {
        br_part.push_str(&format!(": {}", one_line_safe(&report.branch.reason)));
    }
    parts.push(br_part);

    format!("{CLEANUP_NOTE_PREFIX} {}", parts.join(" | "))
}

fn one_line_safe(s: &str) -> String {
    let collapsed = s.split_whitespace().collect::<Vec<_>>().join(" ");
    // Strip/neutralize any accidental GitHub PR/run URLs so cleanup notes
    // never alter Phase 3 evidence-pointer extraction.
    collapsed.replace("https://github.com/", "github.com/")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::close::extract_evidence_pointers;
    use crate::models::TaskNote;

    #[test]
    fn live_worker_status_matches_review_semantics() {
        assert!(is_live_worker_status("working"));
        assert!(is_live_worker_status("idle"));
        assert!(is_live_worker_status("blocked"));
        assert!(is_live_worker_status("done"));
        assert!(is_live_worker_status("unknown"));
        assert!(is_live_worker_status(""));
        assert!(!is_live_worker_status("stopped"));
        assert!(!is_live_worker_status("FAILED"));
        assert!(!is_live_worker_status("exited"));
        assert!(!is_live_worker_status(" dead "));
    }

    #[test]
    fn cleanup_worker_teardown_enforces_idle_done_grace_and_protects_active() {
        let base = SystemTime::UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let grace = Duration::from_secs(DEFAULT_CLEANUP_IDLE_GRACE_SECS);

        // Exited/stopped/failed/dead are immediately eligible regardless of closed_at.
        for status in ["exited", "stopped", "failed", "dead"] {
            assert_eq!(
                evaluate_cleanup_worker_teardown(status, Some(base), base, grace),
                WorkerTeardownDecision::EligibleExited
            );
            assert_eq!(
                evaluate_cleanup_worker_teardown(status, None, base, grace),
                WorkerTeardownDecision::EligibleExited
            );
        }

        // working/blocked/unknown/empty ALWAYS block even long after close.
        let way_later = base + Duration::from_secs(86_400);
        for status in ["working", "blocked", "unknown", ""] {
            let dec = evaluate_cleanup_worker_teardown(status, Some(base), way_later, grace);
            assert_eq!(dec, WorkerTeardownDecision::BlockedActive);
            assert!(dec.blocks_teardown());
        }

        // idle and done block within 1h grace and become eligible at/after 1h.
        for status in ["idle", "done", " IDLE ", "DONE"] {
            assert!(is_idle_or_done_worker_status(status));

            let at_close = evaluate_cleanup_worker_teardown(status, Some(base), base, grace);
            assert_eq!(
                at_close,
                WorkerTeardownDecision::BlockedWithinGrace {
                    remaining: Some(grace),
                    grace,
                }
            );
            assert!(at_close.blocks_teardown());

            let just_before = evaluate_cleanup_worker_teardown(
                status,
                Some(base),
                base + Duration::from_secs(3_599),
                grace,
            );
            assert_eq!(
                just_before,
                WorkerTeardownDecision::BlockedWithinGrace {
                    remaining: Some(Duration::from_secs(1)),
                    grace,
                }
            );

            let at_boundary = evaluate_cleanup_worker_teardown(
                status,
                Some(base),
                base + Duration::from_secs(3_600),
                grace,
            );
            assert_eq!(
                at_boundary,
                WorkerTeardownDecision::EligibleIdleGraceExpired {
                    elapsed: Duration::from_secs(3_600),
                    grace,
                }
            );
            assert!(!at_boundary.blocks_teardown());

            // Missing closed_at or future closed_at fails safe by blocking.
            assert!(
                evaluate_cleanup_worker_teardown(status, None, way_later, grace).blocks_teardown()
            );
            assert!(evaluate_cleanup_worker_teardown(
                status,
                Some(base + Duration::from_secs(60)),
                base,
                grace
            )
            .blocks_teardown());

            // Explicit 0s grace allows immediate teardown of idle/done.
            assert!(
                !evaluate_cleanup_worker_teardown(status, Some(base), base, Duration::ZERO)
                    .blocks_teardown()
            );
        }

        // Explicit 0s grace still protects working agents.
        assert_eq!(
            evaluate_cleanup_worker_teardown("working", Some(base), way_later, Duration::ZERO),
            WorkerTeardownDecision::BlockedActive
        );

        assert_eq!(format_grace_duration(Duration::ZERO), "0s");
        assert_eq!(format_grace_duration(Duration::from_secs(45)), "45s");
        assert_eq!(format_grace_duration(Duration::from_secs(2_520)), "42m");
        assert_eq!(format_grace_duration(Duration::from_secs(3_600)), "1h");
        assert_eq!(format_grace_duration(Duration::from_secs(5_400)), "1h30m");
    }

    #[test]
    fn cleanup_note_is_single_line_and_adds_no_evidence_pointers() {
        let report = TaskCleanupReport {
            task_id: "t-abc123".to_string(),
            task_title: Some("Example".to_string()),
            trigger: CleanupTrigger::PostClose,
            dry_run: false,
            noop: false,
            record_suppressed: false,
            outcome: CleanupOverallOutcome::Preserved,
            dispatch_event_id: Some("evt-0123456789ab".to_string()),
            dispatches_evaluated: 1,
            herdr: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::WorkspaceClosed,
                workspace_id: Some("w1".to_string()),
                pane_id: Some("w1:p1".to_string()),
                agent_name: Some("t-abc123".to_string()),
                live_agent_status: None,
                shared_workspace: false,
                reason: "closed exclusive workspace w1".to_string(),
            }],
            worktree: WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::Preserved,
                path: Some("/data/worktrees/repo/t-abc123".to_string()),
                preserve_reason: Some(WorktreePreserveReason::Both),
                dirty: true,
                unmerged: true,
                checked_out_branch: Some("tj/t-abc123".to_string()),
                main_ref: Some("refs/heads/main".to_string()),
                reason: "1 modified, 1 untracked\nRAN: not a real pointer; see https://github.com/o/r/pull/1".to_string(),
            },
            branch: BranchCleanupOutcome {
                action: BranchCleanupAction::Preserved,
                branch: Some("tj/t-abc123".to_string()),
                deleted_branches: Vec::new(),
                preserved_branches: vec!["tj/t-abc123".to_string()],
                reason: "worktree preserved (dirty+unmerged)".to_string(),
            },
            event_id: None,
            note_seq: None,
            warnings: Vec::new(),
        };

        let body = format_cleanup_note(&report);
        assert!(body.starts_with(CLEANUP_NOTE_PREFIX));
        assert!(!body.contains('\n'));
        assert!(body.contains("outcome=preserved"));
        assert!(body.contains("dispatch=evt-0123456789ab"));
        assert!(body.contains("workspace_closed(w1/w1:p1)"));
        assert!(body.contains("/data/worktrees/repo/t-abc123"));
        assert!(body.contains("[dirty+unmerged]"));

        let ptrs = extract_evidence_pointers(&[TaskNote {
            id: 1,
            seq: 1,
            actor: "cleanup".to_string(),
            body,
            created_at: "2026-12-23T00:00:00Z".to_string(),
        }]);
        assert!(ptrs.pr_urls.is_empty());
        assert!(ptrs.run_urls.is_empty());
        assert!(ptrs.ran_lines.is_empty());
    }

    #[test]
    fn outcome_fingerprint_suppresses_unchanged_and_distinguishes_changes() {
        let skipped_post_close = TaskCleanupReport {
            task_id: "t-abc123".to_string(),
            task_title: Some("Example".to_string()),
            trigger: CleanupTrigger::PostClose,
            dry_run: false,
            noop: false,
            record_suppressed: false,
            outcome: CleanupOverallOutcome::SkippedLiveWorker,
            dispatch_event_id: Some("evt-0123456789ab".to_string()),
            dispatches_evaluated: 1,
            herdr: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::SkippedLiveWorker,
                workspace_id: Some("w1".to_string()),
                pane_id: Some("w1:p1".to_string()),
                agent_name: Some("t-abc123".to_string()),
                live_agent_status: Some("done".to_string()),
                shared_workspace: false,
                reason: "live worker t-abc123 (status=done) still attached in pane w1:p1; skipping teardown".to_string(),
            }],
            worktree: WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::SkippedLiveWorker,
                path: Some("/data/worktrees/repo/t-abc123".to_string()),
                preserve_reason: None,
                dirty: false,
                unmerged: false,
                checked_out_branch: None,
                main_ref: None,
                reason: "live worker still attached; worktree evaluation deferred".to_string(),
            },
            branch: BranchCleanupOutcome {
                action: BranchCleanupAction::SkippedLiveWorker,
                branch: Some("tj/t-abc123".to_string()),
                deleted_branches: Vec::new(),
                preserved_branches: Vec::new(),
                reason: "live worker still attached; branch evaluation deferred".to_string(),
            },
            event_id: None,
            note_seq: None,
            warnings: Vec::new(),
        };

        // Sweep observation with transient idle status matches PostClose done observation.
        let mut skipped_sweep_idle = skipped_post_close.clone();
        skipped_sweep_idle.trigger = CleanupTrigger::Sweep;
        skipped_sweep_idle.herdr[0].live_agent_status = Some("idle".to_string());
        skipped_sweep_idle.herdr[0].reason =
            "live worker t-abc123 (status=idle) still attached in pane w1:p1; skipping teardown"
                .to_string();
        assert_eq!(
            skipped_post_close.outcome_fingerprint(),
            skipped_sweep_idle.outcome_fingerprint()
        );
        assert!(!skipped_sweep_idle.has_mutation());

        // Different dispatch_event_id produces a distinct fingerprint.
        let mut new_dispatch = skipped_sweep_idle.clone();
        new_dispatch.dispatch_event_id = Some("evt-ffffffffffff".to_string());
        assert_ne!(
            skipped_post_close.outcome_fingerprint(),
            new_dispatch.outcome_fingerprint()
        );

        // Preserved dirty after WorkspaceClosed matches Preserved dirty after AlreadyGone.
        let preserved_close = TaskCleanupReport {
            task_id: "t-abc123".to_string(),
            task_title: None,
            trigger: CleanupTrigger::PostClose,
            dry_run: false,
            noop: false,
            record_suppressed: false,
            outcome: CleanupOverallOutcome::Preserved,
            dispatch_event_id: Some("evt-0123456789ab".to_string()),
            dispatches_evaluated: 1,
            herdr: vec![HerdrCleanupOutcome {
                action: HerdrCleanupAction::WorkspaceClosed,
                workspace_id: Some("w1".to_string()),
                pane_id: Some("w1:p1".to_string()),
                agent_name: Some("t-abc123".to_string()),
                live_agent_status: None,
                shared_workspace: false,
                reason: "closed workspace w1".to_string(),
            }],
            worktree: WorktreeCleanupOutcome {
                action: WorktreeCleanupAction::Preserved,
                path: Some("/data/worktrees/repo/t-abc123".to_string()),
                preserve_reason: Some(WorktreePreserveReason::Dirty),
                dirty: true,
                unmerged: false,
                checked_out_branch: Some("tj/t-abc123".to_string()),
                main_ref: Some("refs/heads/main".to_string()),
                reason: "preserved: dirty (1 modified)".to_string(),
            },
            branch: BranchCleanupOutcome {
                action: BranchCleanupAction::Preserved,
                branch: Some("tj/t-abc123".to_string()),
                deleted_branches: Vec::new(),
                preserved_branches: vec!["tj/t-abc123".to_string()],
                reason: "worktree preserved (dirty)".to_string(),
            },
            event_id: None,
            note_seq: None,
            warnings: Vec::new(),
        };
        assert!(preserved_close.has_mutation());

        let mut preserved_sweep = preserved_close.clone();
        preserved_sweep.trigger = CleanupTrigger::Sweep;
        preserved_sweep.herdr[0].action = HerdrCleanupAction::AlreadyGone;
        preserved_sweep.herdr[0].reason = "workspace w1 already gone".to_string();
        assert!(!preserved_sweep.has_mutation());
        assert_eq!(
            preserved_close.outcome_fingerprint(),
            preserved_sweep.outcome_fingerprint()
        );
        assert_ne!(
            skipped_post_close.outcome_fingerprint(),
            preserved_close.outcome_fingerprint()
        );

        // Changed preserve reason (dirty -> dirty+unmerged) differs.
        let mut preserved_both = preserved_sweep.clone();
        preserved_both.worktree.preserve_reason = Some(WorktreePreserveReason::Both);
        preserved_both.worktree.unmerged = true;
        preserved_both.worktree.reason = "preserved: dirty+unmerged".to_string();
        assert_ne!(
            preserved_sweep.outcome_fingerprint(),
            preserved_both.outcome_fingerprint()
        );

        // Failed with a new reason differs, while identical failure reason matches.
        let mut failed_a = skipped_post_close.clone();
        failed_a.outcome = CleanupOverallOutcome::Failed;
        failed_a.herdr[0].action = HerdrCleanupAction::Failed;
        failed_a.herdr[0].reason = "herdr liveness check failed: connection refused".to_string();
        failed_a.worktree.action = WorktreeCleanupAction::SkippedHerdrUnverified;
        failed_a.branch.action = BranchCleanupAction::SkippedHerdrUnverified;

        let mut failed_a_repeat = failed_a.clone();
        failed_a_repeat.trigger = CleanupTrigger::Sweep;
        assert_eq!(
            failed_a.outcome_fingerprint(),
            failed_a_repeat.outcome_fingerprint()
        );

        let mut failed_b = failed_a_repeat.clone();
        failed_b.herdr[0].reason = "herdr liveness check failed: permission denied".to_string();
        assert_ne!(
            failed_a.outcome_fingerprint(),
            failed_b.outcome_fingerprint()
        );
    }

    #[test]
    fn pending_cleanup_classification_and_reason_summary() {
        assert!(CleanupOverallOutcome::SkippedLiveWorker.is_pending_cleanup());
        assert!(CleanupOverallOutcome::Partial.is_pending_cleanup());
        assert!(CleanupOverallOutcome::Failed.is_pending_cleanup());
        assert!(!CleanupOverallOutcome::Cleaned.is_pending_cleanup());
        assert!(!CleanupOverallOutcome::AlreadyClean.is_pending_cleanup());
        assert!(!CleanupOverallOutcome::Preserved.is_pending_cleanup());
        assert!(!CleanupOverallOutcome::NoDispatch.is_pending_cleanup());
        assert!(!CleanupOverallOutcome::DryRun.is_pending_cleanup());

        let herdr = vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::SkippedLiveWorker,
            workspace_id: Some("w1".to_string()),
            pane_id: Some("w1:p1".to_string()),
            agent_name: Some("t-1".to_string()),
            live_agent_status: Some("done".to_string()),
            shared_workspace: false,
            reason: "live worker t-1 (status=done) still attached".to_string(),
        }];
        let wt = WorktreeCleanupOutcome::not_applicable("unused");
        let br = BranchCleanupOutcome::not_applicable("unused");
        assert_eq!(
            summarize_pending_cleanup_reason(&herdr, &wt, &br).as_deref(),
            Some("live worker t-1 (status=done) still attached")
        );
    }
}
