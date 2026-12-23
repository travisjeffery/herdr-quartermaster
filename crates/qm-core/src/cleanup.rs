use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::prime::DispatchRecord;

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
/// (not stopped, failed, exited, or dead). Shared between the review loop and
/// post-close cleanup so both enforce the exact same liveness notion.
pub fn is_live_worker_status(status: &str) -> bool {
    !matches!(
        status.trim().to_ascii_lowercase().as_str(),
        "stopped" | "failed" | "exited" | "dead"
    )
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
    pub note_id: i64,
    pub note_seq: i32,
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
    fn cleanup_note_is_single_line_and_adds_no_evidence_pointers() {
        let report = TaskCleanupReport {
            task_id: "t-abc123".to_string(),
            task_title: Some("Example".to_string()),
            trigger: CleanupTrigger::PostClose,
            dry_run: false,
            noop: false,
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
}
