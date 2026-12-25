use std::fmt::Write as _;

use qm_store::{
    build_evaluation_skeleton, format_round_progress, is_legacy_operational_note, CatchupData,
    CleanupOverallOutcome, CleanupSweepReport, CloseOutcome, CloseResult, ConfigCheck,
    CriterionStatus, DispatchMode, DoorbellOutcome, EvaluationOutcome, Event, FileClaimResult,
    GitWorktreeState, ImportReport, Lease, LeaseResult, Message, PrimeData, PrimeSiblingInbox,
    ReviewLoop, ReviewLoopSummary, ScheduleEntry, SchemaStatus, SettleMessagesReport, TableCounts,
    TaskCleanupReport, TaskDetail, TaskHold, TaskNote, TaskSubmission, TaskSummary,
    TaskVerificationState, WorkerIdentity, DEFAULT_PRIME_BUDGET_CHARS, LEASE_STATE_HELD,
    MSG_KIND_BROADCAST, MSG_KIND_FILE_CLAIM, MSG_KIND_HANDOFF, MSG_KIND_INTERFACE_PROPOSAL,
    MSG_KIND_QUESTION, MSG_KIND_REVIEW_QUESTION, PRIME_NOTE_SOFT_CAP_CHARS, QM_WORKER_TASK_ENV,
    VERDICT_KIND_ATTESTED,
};
use serde::Serialize;

use crate::dispatch::{DispatchOutput, FocusOutput};
use crate::messages::MessageOutput;
use crate::review::{ReviewAskOutput, ReviewStartOutcome, ReviewStartOutput, ReviewVerdictOutput};
use crate::schedules::{ScheduleReconcileAction, ScheduleReconcileReport};

const MAX_PRIME_NOTE_CHARS: usize = 2000;

#[derive(Debug, Serialize)]
pub struct DoctorConnection {
    pub socket: String,
    pub database: String,
    pub user: String,
    pub read_only: bool,
}

#[derive(Debug, Serialize)]
pub struct DoctorReport {
    pub ok: bool,
    pub connection: DoctorConnection,
    pub schema: SchemaStatus,
    pub counts: TableCounts,
    pub config: ConfigCheck,
}

#[derive(Debug, Serialize)]
pub struct TaskStatusOutput {
    pub id: String,
    pub status: String,
    pub claimed_by: String,
    pub claim_fencing: i64,
    pub updated_at: String,
}

#[derive(Debug, Serialize)]
pub struct TaskClaimOutput {
    pub id: String,
    pub status: String,
    pub claimed_by: String,
    pub fencing: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<String>,
    pub updated_at: String,
}

#[derive(Debug, Serialize)]
pub struct LabelChangeOutput {
    pub id: String,
    pub action: String,
    pub labels: Vec<String>,
    pub current_labels: Vec<String>,
}

#[derive(Debug, Serialize)]
pub struct DepChangeOutput {
    pub id: String,
    pub action: String,
    pub depends_on: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dep_type: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct HoldClearOutput {
    pub task_id: String,
    pub cleared: bool,
}

pub fn render_init(status: &SchemaStatus) -> String {
    format!(
        "Initialized qm schema v{} (applied {} migration(s))\n",
        status.max_version,
        status.versions.len()
    )
}

pub fn render_import(report: &ImportReport) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "Imported legacy store into qm v1:");
    let _ = writeln!(
        out,
        "  tasks={} (closed_verdicts={}, paused_to_holds={}, deferred_to_holds={}, explicit_holds={})",
        report.tasks,
        report.closed_verdicts,
        report.paused_to_holds,
        report.deferred_to_holds,
        report.explicit_holds
    );
    let _ = writeln!(
        out,
        "  notes={}, labels={}, dependencies={}, leases={}",
        report.notes, report.labels, report.dependencies, report.leases
    );
    let _ = writeln!(
        out,
        "  decisions={}, review_loops={}, review_rounds={}, schedule_runs={}",
        report.decisions, report.review_loops, report.review_rounds, report.schedule_runs
    );
    out
}

pub fn render_tasks(tasks: &[TaskSummary]) -> String {
    if tasks.is_empty() {
        return "No tasks found.\n".to_string();
    }

    let id_w = tasks
        .iter()
        .map(|t| t.id.len())
        .max()
        .unwrap_or(2)
        .max("ID".len());
    let status_w = tasks
        .iter()
        .map(|t| format_task_status_col(t).len())
        .max()
        .unwrap_or(6)
        .max("STATUS".len());
    let repo_w = tasks
        .iter()
        .map(|t| t.repo.as_deref().unwrap_or("-").len())
        .max()
        .unwrap_or(4)
        .max("REPO".len());
    let claim_w = tasks
        .iter()
        .map(|t| format_claim_col(t).len())
        .max()
        .unwrap_or(5)
        .max("CLAIM".len());

    let mut out = String::new();
    let _ = writeln!(
        out,
        "{:<id_w$}  PRI  {:<status_w$}  {:<repo_w$}  {:<claim_w$}  TITLE",
        "ID", "STATUS", "REPO", "CLAIM"
    );
    for t in tasks {
        let status = format_task_status_col(t);
        let repo = t.repo.as_deref().unwrap_or("-");
        let claim = format_claim_col(t);
        let dag_hint = format_dag_scheduling_hint(t);
        let _ = writeln!(
            out,
            "{:<id_w$}  P{:<2}  {:<status_w$}  {:<repo_w$}  {:<claim_w$}  {}{dag_hint}",
            t.id,
            t.priority,
            status,
            repo,
            claim,
            single_line(&t.title)
        );
    }
    let _ = writeln!(out, "\n{} task(s)", tasks.len());
    out
}

fn format_dag_scheduling_hint(t: &TaskSummary) -> String {
    let mut parts = Vec::new();
    if let Some(eff) = t.effective_priority {
        if eff < t.priority {
            parts.push(format!("eff=P{eff}"));
        }
    }
    if let Some(cp) = t.critical_path_depth {
        if cp > 1 {
            parts.push(format!("cp={cp}"));
        }
    }
    if let Some(unblocks) = t.unblocks_count {
        if unblocks > 0 {
            parts.push(format!("unblocks={unblocks}"));
        }
    }
    if parts.is_empty() {
        String::new()
    } else {
        format!("  [{}]", parts.join(", "))
    }
}

fn format_task_status_col(t: &TaskSummary) -> String {
    if t.held {
        format!("{}[held]", t.status)
    } else {
        t.status.to_string()
    }
}

fn format_claim_col(t: &TaskSummary) -> String {
    if t.claimed_by.trim().is_empty() {
        "-".to_string()
    } else {
        format!("{}#{}", t.claimed_by, t.claim_fencing)
    }
}

pub fn render_task_detail(task: &TaskDetail) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "{}  {}", task.id, single_line(&task.title));
    let _ = writeln!(
        out,
        "Status:   {}  (P{}, {}, {})",
        task.status, task.priority, task.issue_type, task.task_kind
    );
    if let Some(repo) = &task.repo {
        let _ = writeln!(out, "Repo:     {repo}");
    }
    if !task.claim.claimed_by.is_empty() {
        let mut claim_line = format!("{} (fencing {})", task.claim.claimed_by, task.claim.fencing);
        if let Some(exp) = &task.claim.expires_at {
            let _ = write!(claim_line, ", expires {exp}");
        }
        let _ = writeln!(out, "Claim:    {claim_line}");
    } else if task.claim.fencing > 0 {
        let _ = writeln!(out, "Claim:    (unclaimed, fencing {})", task.claim.fencing);
    }
    if let Some(parent) = &task.parent_id {
        let _ = writeln!(out, "Parent:   {parent}");
    }
    if let Some(hold) = &task.hold {
        let by = non_empty_or(&hold.by_actor, "unknown");
        let mut hold_line = format!("by {by} at {}", hold.held_at);
        if let Some(until) = &hold.until {
            let _ = write!(hold_line, " until {until}");
        }
        if !hold.reason.trim().is_empty() {
            let _ = write!(hold_line, " — {}", single_line(&hold.reason));
        }
        let _ = writeln!(out, "Hold:     {hold_line}");
    }
    if let Some(disp) = &task.latest_dispatch {
        let model_part = disp
            .model
            .as_deref()
            .map(|m| format!(" model={m}"))
            .unwrap_or_default();
        let retries_part = if disp.retries.is_empty() {
            String::new()
        } else {
            format!(
                "  retries={}({})",
                disp.retries.count,
                disp.retries.format_breakdown()
            )
        };
        let _ = writeln!(
            out,
            "Dispatch: {} ({}){}  workspace={}  pane={}  worktree={}  branch={}{retries_part}",
            disp.agent_kind,
            disp.mode.as_str(),
            model_part,
            disp.workspace_id,
            disp.pane_id,
            disp.worktree_path,
            non_empty_or(&disp.branch, "-")
        );
    }
    let _ = writeln!(out, "Created:  {}", task.created_at);
    let _ = writeln!(out, "Updated:  {}", task.updated_at);
    if let Some(closed_at) = &task.closed_at {
        let _ = writeln!(out, "Closed:   {closed_at}");
    }
    if let Some(verdict) = &task.close_verdict {
        let actor = non_empty_or(&verdict.actor, "unknown");
        let _ = writeln!(
            out,
            "Verdict:  {} ({}, by {}, {})",
            verdict.id,
            close_kind_label(verdict.kind.as_str()),
            actor,
            verdict.verified_at
        );
    } else if let Some(verdict_id) = &task.close_verdict_id {
        let _ = writeln!(out, "Verdict:  {verdict_id}");
    }
    if !task.close_reason.is_empty() {
        let _ = writeln!(out, "Reason:   {}", single_line(&task.close_reason));
    }
    if let Some(pa) = &task.pending_attestation {
        let _ = writeln!(
            out,
            "Verify:   awaiting attestation ({} blocked, {} passed; {})",
            pa.blocked_criteria.len(),
            pa.passed_criteria.len(),
            pa.event_id
        );
        for b in &pa.blocked_criteria {
            let _ = writeln!(
                out,
                "          ? {} [blocked: {}]",
                single_line(&b.criterion),
                single_line(&b.blocked_by)
            );
        }
    } else if let Some(ev) = &task.latest_evaluation {
        let actor = non_empty_or(&ev.actor, "verifier");
        let suffix = match ev.record.outcome {
            EvaluationOutcome::Unverifiable if ev.record.awaiting_attestation => {
                " (stale: criteria or evidence pointers changed)"
            }
            EvaluationOutcome::Unverifiable => " (standing failure holds)",
            _ => "",
        };
        let _ = writeln!(
            out,
            "Verify:   {}{} (by {}, {}, {})",
            evaluation_outcome_label(ev.record.outcome),
            suffix,
            actor,
            ev.created_at,
            ev.event_id
        );
    }

    if !task.labels.is_empty() {
        let _ = writeln!(out, "Labels:   {}", task.labels.join(", "));
    }

    if !task.description.trim().is_empty() {
        let _ = writeln!(out, "\nDescription:\n{}", task.description.trim_end());
    }
    if !task.acceptance_criteria.trim().is_empty() {
        let _ = writeln!(
            out,
            "\nAcceptance criteria:\n{}",
            task.acceptance_criteria.trim_end()
        );
    }
    if !task.design.trim().is_empty() {
        let _ = writeln!(out, "\nDesign:\n{}", task.design.trim_end());
    }

    let _ = writeln!(out, "\nDependencies ({}):", task.dependencies.len());
    if task.dependencies.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        for dep in &task.dependencies {
            let suffix = if dep.is_external {
                " [external]".to_string()
            } else if let Some(st) = &dep.depends_on_status {
                format!(" ({st})")
            } else {
                String::new()
            };
            let _ = writeln!(out, "  {} -> {}{}", dep.dep_type, dep.depends_on, suffix);
        }
    }

    let _ = writeln!(
        out,
        "\nNotes (showing {} of {}, newest first):",
        task.notes.len(),
        task.total_notes
    );
    if task.notes.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        for note in &task.notes {
            let actor = non_empty_or(&note.actor, "unknown");
            let _ = writeln!(out, "  #{}  {}  {}", note.seq, note.created_at, actor);
            for line in note.body.trim_end().lines() {
                let _ = writeln!(out, "    {line}");
            }
        }
    }

    out
}

pub fn render_catchup(data: &CatchupData) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Open tasks by status ({} total, {} held):",
        data.total_non_closed, data.held_count
    );
    if data.status_counts.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        let preferred = ["needs_me", "in_progress", "blocked", "open"];
        for st in preferred {
            if let Some(count) = data.status_counts.get(st) {
                let _ = writeln!(out, "  {st:<12} {count}");
            }
        }
        for (st, count) in &data.status_counts {
            if !preferred.contains(&st.as_str()) {
                let _ = writeln!(out, "  {st:<12} {count}");
            }
        }
    }

    let _ = writeln!(out, "\nNeeds you ({}):", data.needs_you_count);
    if data.needs_you.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        for item in &data.needs_you {
            let kind = item
                .decision_kind
                .as_deref()
                .map(|k| format!(" [{k}]"))
                .unwrap_or_default();
            let repo = item
                .repo
                .as_deref()
                .map(|r| format!(" ({r})"))
                .unwrap_or_default();
            let _ = writeln!(
                out,
                "  {}  P{}{}{}  {}",
                item.id,
                item.priority,
                kind,
                repo,
                single_line(&item.title)
            );
            if let Some(q) = &item.question {
                let _ = writeln!(out, "    ask: {}", truncate(&single_line(q), 140));
            }
        }
    }

    if !data.awaiting_attestation.is_empty() {
        let _ = writeln!(
            out,
            "\nAwaiting operator attestation ({}) [operator-only — run `quartermaster-rs close <id> --attest <file>`]:",
            data.awaiting_attestation.len()
        );
        for item in &data.awaiting_attestation {
            let repo = item
                .repo
                .as_deref()
                .map(|r| format!(" ({r})"))
                .unwrap_or_default();
            let _ = writeln!(
                out,
                "  {}  P{}  [{}]{}  {}  ({} blocked, {} passed; {})",
                item.task_id,
                item.priority,
                item.status,
                repo,
                single_line(&item.title),
                item.pending.blocked_criteria.len(),
                item.pending.passed_criteria.len(),
                item.pending.event_id
            );
            for b in &item.pending.blocked_criteria {
                let _ = writeln!(
                    out,
                    "    ? {} [blocked: {}]",
                    truncate(&single_line(&b.criterion), 100),
                    truncate(&single_line(&b.blocked_by), 80)
                );
            }
        }
    }

    if !data.other_open_decisions.is_empty() {
        let _ = writeln!(
            out,
            "\nOther open decisions ({}) [resolve with `quartermaster-rs decision answer|withdraw <id>`]:",
            data.other_open_decisions_count
        );
        for dec in &data.other_open_decisions {
            let task = dec.task_id.as_deref().unwrap_or("-");
            let status = dec
                .task_status
                .map(|s| format!(" ({s})"))
                .unwrap_or_default();
            let _ = writeln!(
                out,
                "  {}  [{}]  task={}{}  {}",
                dec.id,
                dec.kind,
                task,
                status,
                truncate(&single_line(&dec.question), 100)
            );
        }
    }

    if !data.thrashing_tasks.is_empty() {
        let _ = writeln!(
            out,
            "\nThrashing workers ({}) [hook loop guard]:",
            data.thrashing_tasks.len()
        );
        for alert in &data.thrashing_tasks {
            let _ = writeln!(
                out,
                "  {}  [{}]  calls={}  consec_fail={}  {}",
                alert.task_id,
                alert.reason_code,
                alert.tool_calls_total,
                alert.consecutive_failures,
                truncate(&single_line(&alert.summary), 110)
            );
        }
    }

    if !data.active_review_loops.is_empty() {
        let _ = writeln!(
            out,
            "\nActive review loops ({}):",
            data.active_review_loops.len()
        );
        for lp in &data.active_review_loops {
            let round_str = format_round_progress(lp.current_round, lp.max_rounds);
            let why = if !lp.escalated_why.is_empty() {
                format!(" — {}", single_line(&lp.escalated_why))
            } else {
                String::new()
            };
            let _ = writeln!(
                out,
                "  {}  [{}]  round {}  head={}  {}{why}",
                lp.task_id,
                lp.state,
                round_str,
                if lp.last_head_sha.len() >= 12 {
                    &lp.last_head_sha[..12]
                } else {
                    non_empty_or(&lp.last_head_sha, "-")
                },
                single_line(&lp.task_title)
            );
        }
    }

    if !data.active_dispatches.is_empty() {
        let _ = writeln!(
            out,
            "\nActive dispatches ({}):",
            data.active_dispatches.len()
        );
        let id_w = data
            .active_dispatches
            .iter()
            .map(|d| d.task_id.len())
            .max()
            .unwrap_or(2);
        for item in &data.active_dispatches {
            let d = &item.dispatch;
            let _ = writeln!(
                out,
                "  {:<id_w$}  {:<11}  {}({})  ws={}  pane={}  wt={}  {}",
                item.task_id,
                item.status,
                d.agent_kind,
                d.mode.as_str(),
                d.workspace_id,
                d.pane_id,
                d.worktree_path,
                single_line(&item.title)
            );
        }
    }

    if !data.stuck_scheduled_tasks.is_empty() {
        let _ = writeln!(
            out,
            "\nStuck scheduled tasks ({}):",
            data.stuck_scheduled_tasks.len()
        );
        let id_w = data
            .stuck_scheduled_tasks
            .iter()
            .map(|s| s.task_id.len())
            .max()
            .unwrap_or(2);
        let sched_w = data
            .stuck_scheduled_tasks
            .iter()
            .map(|s| s.schedule_name.len())
            .max()
            .unwrap_or(8);
        for item in &data.stuck_scheduled_tasks {
            let why = if item.summary.trim().is_empty() {
                String::new()
            } else {
                format!(" — {}", truncate(&single_line(&item.summary), 100))
            };
            let _ = writeln!(
                out,
                "  {:<id_w$}  [{}]  {:<sched_w$}  {}  {}{why}",
                item.task_id,
                item.reason_code,
                item.schedule_name,
                item.status,
                truncate(&single_line(&item.title), 72),
            );
        }
    }

    if !data.pending_cleanups.is_empty() {
        let _ = writeln!(out, "\nPending cleanups ({}):", data.pending_cleanups_count);
        let id_w = data
            .pending_cleanups
            .iter()
            .map(|p| p.task_id.len())
            .max()
            .unwrap_or(2);
        let outcome_w = data
            .pending_cleanups
            .iter()
            .map(|p| p.outcome.as_str().len() + 2)
            .max()
            .unwrap_or(4);
        for item in &data.pending_cleanups {
            let outcome_tag = format!("[{}]", item.outcome.as_str());
            let reason = item
                .reason
                .as_deref()
                .filter(|r| !r.trim().is_empty())
                .map(|r| format!(" — {}", truncate(&single_line(r), 100)))
                .unwrap_or_default();
            let _ = writeln!(
                out,
                "  {:<id_w$}  {:<outcome_w$}  {}{reason}",
                item.task_id,
                outcome_tag,
                truncate(&single_line(&item.title), 72),
            );
        }
    }

    if !data.overdue_handoffs.is_empty() {
        let _ = writeln!(
            out,
            "\nOverdue unclaimed handoffs ({}):",
            data.overdue_handoffs.len()
        );
        for h in &data.overdue_handoffs {
            let from = h
                .from_task_id
                .as_deref()
                .unwrap_or(non_empty_or(&h.from_actor, "sibling"));
            let _ = writeln!(
                out,
                "  {}  from={} -> {}  due={}  {}",
                h.id,
                from,
                h.to_task_id,
                h.deadline_at.as_deref().unwrap_or("-"),
                truncate(&single_line(&h.body), 100)
            );
        }
    }

    if !data.recent_sibling_activity.is_empty() {
        let _ = writeln!(
            out,
            "\nRecent task activity ({}):",
            data.recent_sibling_activity.len()
        );
        for ev in &data.recent_sibling_activity {
            let _ = writeln!(
                out,
                "  {}  {}  {} — {}",
                ev.created_at,
                ev.task_id,
                single_line(&ev.summary),
                truncate(&single_line(&ev.task_title), 80)
            );
        }
    }

    let _ = writeln!(out, "\nRecently closed ({}):", data.recently_closed.len());
    if data.recently_closed.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        let id_w = data
            .recently_closed
            .iter()
            .map(|t| t.id.len())
            .max()
            .unwrap_or(2);
        let kind_w = data
            .recently_closed
            .iter()
            .map(|t| {
                format_close_kind_tag(t.close_verdict_kind.map(qm_store::VerdictKind::as_str)).len()
            })
            .max()
            .unwrap_or(3);
        for task in &data.recently_closed {
            let closed = task.closed_at.as_deref().unwrap_or("-");
            let kind_tag =
                format_close_kind_tag(task.close_verdict_kind.map(qm_store::VerdictKind::as_str));
            let _ = writeln!(
                out,
                "  {:<27}  {:<id_w$}  {:<kind_w$}  {}",
                closed,
                task.id,
                kind_tag,
                single_line(&task.title)
            );
        }
    }

    out
}

pub fn render_schedules(entries: &[ScheduleEntry]) -> String {
    if entries.is_empty() {
        return "No schedules found.\n".to_string();
    }

    let name_w = entries
        .iter()
        .map(|s| s.name.len())
        .max()
        .unwrap_or(4)
        .max("NAME".len());
    let outcome_w = entries
        .iter()
        .map(|s| s.last_outcome.as_deref().unwrap_or("-").len())
        .max()
        .unwrap_or(12)
        .max("LAST OUTCOME".len());
    let eval_w = entries
        .iter()
        .map(|s| s.last_eval_at.as_deref().unwrap_or("-").len())
        .max()
        .unwrap_or(9)
        .max("LAST EVAL".len());

    let mut out = String::new();
    let _ = writeln!(
        out,
        "{:<name_w$}  CONFIG  {:<outcome_w$}  {:<eval_w$}  LAST TASK",
        "NAME", "LAST OUTCOME", "LAST EVAL"
    );
    for entry in entries {
        let cfg = if entry.configured { "yes" } else { "no" };
        let outcome = entry.last_outcome.as_deref().unwrap_or("-");
        let eval = entry.last_eval_at.as_deref().unwrap_or("-");
        let task = entry.last_task_id.as_deref().unwrap_or("-");
        let _ = writeln!(
            out,
            "{:<name_w$}  {:<6}  {:<outcome_w$}  {:<eval_w$}  {}",
            entry.name, cfg, outcome, eval, task
        );
    }

    let stuck: Vec<_> = entries.iter().flat_map(|e| e.stuck_tasks.iter()).collect();
    if !stuck.is_empty() {
        let _ = writeln!(out, "\nStuck scheduled tasks ({}):", stuck.len());
        let id_w = stuck.iter().map(|s| s.task_id.len()).max().unwrap_or(2);
        let sched_w = stuck
            .iter()
            .map(|s| s.schedule_name.len())
            .max()
            .unwrap_or(8);
        for item in stuck {
            let why = if item.summary.trim().is_empty() {
                String::new()
            } else {
                format!(" — {}", truncate(&single_line(&item.summary), 100))
            };
            let _ = writeln!(
                out,
                "  {:<id_w$}  [{}]  {:<sched_w$}  {}  {}{why}",
                item.task_id,
                item.reason_code,
                item.schedule_name,
                item.status,
                truncate(&single_line(&item.title), 72),
            );
        }
    }
    out
}

pub fn render_schedule_reconcile(report: &ScheduleReconcileReport) -> String {
    let mut out = String::new();
    if report.skipped_locked {
        let _ = writeln!(
            out,
            "Schedule reconcile skipped: another reconcile run holds the advisory lock."
        );
        return out;
    }
    let mode = if report.dry_run { " (dry-run)" } else { "" };
    let _ = writeln!(
        out,
        "Schedule reconcile{mode}: scanned={} reviews_started={} stuck={} alerts_recorded={}",
        report.scanned, report.reviews_started, report.stuck_count, report.alerts_recorded
    );
    for item in &report.items {
        let action = match item.action {
            ScheduleReconcileAction::ReviewStarted => "review_started",
            ScheduleReconcileAction::AlreadyWorking => "already_working",
            ScheduleReconcileAction::WaitingForReadiness => "waiting_for_readiness",
            ScheduleReconcileAction::SkippedNeedsMe => "skipped_needs_me",
            ScheduleReconcileAction::StuckAlerted => "stuck_alerted",
            ScheduleReconcileAction::StuckAlreadyAlerted => "stuck_already_alerted",
            ScheduleReconcileAction::WouldStartReview => "would_start_review",
            ScheduleReconcileAction::WouldAlertStuck => "would_alert_stuck",
        };
        let _ = writeln!(
            out,
            "  {}  [{}]  {}  {} — {}",
            item.task_id,
            action,
            item.schedule_name,
            item.reason_code,
            single_line(&item.summary)
        );
    }
    out
}

pub fn render_events(events: &[Event]) -> String {
    if events.is_empty() {
        return "No events found.\n".to_string();
    }
    let mut out = String::new();
    for ev in events {
        let actor = non_empty_or(&ev.actor, "-");
        let _ = writeln!(
            out,
            "#{}  {}  {}  {}:{}  by={}  {}",
            ev.seq, ev.created_at, ev.kind, ev.entity_type, ev.entity_id, actor, ev.payload
        );
    }
    out
}

pub fn render_doctor(report: &DoctorReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Connection: ok (socket={}, db={}, user={}, read_only={})",
        report.connection.socket,
        report.connection.database,
        report.connection.user,
        report.connection.read_only
    );

    let schema_state = if report.schema.is_supported() {
        "ok"
    } else {
        "FAIL"
    };
    let _ = writeln!(
        out,
        "Schema:     {schema_state} (qm max={}, expected={}, applied={} versions)",
        report.schema.max_version,
        report.schema.expected_version,
        report.schema.versions.len()
    );

    let _ = writeln!(
        out,
        "Counts:     tasks={}, notes={}, labels={}, deps={}, leases={}, events={}, decisions={}, verdicts={}, review_loops={}, schedules={}, messages={}",
        report.counts.tasks,
        report.counts.notes,
        report.counts.labels,
        report.counts.dependencies,
        report.counts.leases,
        report.counts.events,
        report.counts.decisions,
        report.counts.close_verdicts,
        report.counts.review_loops,
        report.counts.schedule_runs,
        report.counts.messages
    );

    if report.config.ok {
        let store_desc = match &report.config.store {
            Some(s) => format!(
                "backend={}, socket={}",
                s.backend.as_deref().unwrap_or("-"),
                s.socket_dir.as_deref().unwrap_or("-")
            ),
            None => "no [store] section".to_string(),
        };
        let _ = writeln!(
            out,
            "Config:     ok ({}, {} repos, profiles=[{}], {})",
            report.config.path,
            report.config.repo_keys.len(),
            report.config.profile_names.join(", "),
            store_desc
        );
    } else {
        let err = report.config.error.as_deref().unwrap_or("parse failed");
        let _ = writeln!(out, "Config:     FAIL ({err})");
    }

    let _ = writeln!(
        out,
        "\nOverall:    {}",
        if report.ok { "OK" } else { "FAILED" }
    );
    out
}

pub fn render_created_task(task: &TaskDetail) -> String {
    let mut out = format!(
        "Created {} (status={}, P{}, {}): {}\n",
        task.id,
        task.status,
        task.priority,
        task.issue_type,
        single_line(&task.title)
    );
    if let Some(parent) = &task.parent_id {
        let _ = writeln!(out, "  parent: {parent}");
    }
    if let Some(repo) = &task.repo {
        let _ = writeln!(out, "  repo: {repo}");
    }
    if !task.claim.claimed_by.is_empty() {
        let _ = writeln!(
            out,
            "  claimed_by: {} (fencing {})",
            task.claim.claimed_by, task.claim.fencing
        );
    }
    if !task.labels.is_empty() {
        let _ = writeln!(out, "  labels: {}", task.labels.join(", "));
    }
    out
}

pub fn render_added_note(task_id: &str, note: &TaskNote) -> String {
    let actor = non_empty_or(&note.actor, "unknown");
    format!(
        "Added note #{} to {} (by {}, {})\n",
        note.seq, task_id, actor, note.created_at
    )
}

pub fn render_status_change(out_data: &TaskStatusOutput) -> String {
    format!("Updated {}: status -> {}\n", out_data.id, out_data.status)
}

pub fn render_claimed(out_data: &TaskClaimOutput) -> String {
    match &out_data.expires_at {
        Some(exp) => format!(
            "Claimed {}: status -> {}, claimed_by -> {} (fencing {}, expires {exp})\n",
            out_data.id, out_data.status, out_data.claimed_by, out_data.fencing
        ),
        None => format!(
            "Claimed {}: status -> {}, claimed_by -> {} (fencing {})\n",
            out_data.id, out_data.status, out_data.claimed_by, out_data.fencing
        ),
    }
}

pub fn render_unclaimed(out_data: &TaskClaimOutput) -> String {
    format!(
        "Unclaimed {}: status -> {}, fencing {}\n",
        out_data.id, out_data.status, out_data.fencing
    )
}

pub fn render_label_change(out_data: &LabelChangeOutput) -> String {
    let verb = if out_data.action == "add" {
        "Added"
    } else {
        "Removed"
    };
    let current = if out_data.current_labels.is_empty() {
        "(none)".to_string()
    } else {
        out_data.current_labels.join(", ")
    };
    format!(
        "{verb} label(s) {} on {} (labels: {current})\n",
        out_data.labels.join(", "),
        out_data.id
    )
}

pub fn render_dep_change(out_data: &DepChangeOutput) -> String {
    if out_data.action == "add" {
        let kind = out_data.dep_type.as_deref().unwrap_or("blocks");
        format!(
            "Added dependency: {} depends on {} ({kind})\n",
            out_data.id, out_data.depends_on
        )
    } else if let Some(kind) = &out_data.dep_type {
        format!(
            "Removed dependency: {} no longer depends on {} ({kind})\n",
            out_data.id, out_data.depends_on
        )
    } else {
        format!(
            "Removed dependency: {} no longer depends on {}\n",
            out_data.id, out_data.depends_on
        )
    }
}

pub fn render_hold_set(hold: &TaskHold) -> String {
    let by = non_empty_or(&hold.by_actor, "unknown");
    let until = hold
        .until
        .as_deref()
        .map(|u| format!(", until {u}"))
        .unwrap_or_default();
    if hold.reason.trim().is_empty() {
        format!(
            "Held {} (by {}, {}{until})\n",
            hold.task_id, by, hold.held_at
        )
    } else {
        format!(
            "Held {} (by {}, {}{until}): {}\n",
            hold.task_id,
            by,
            hold.held_at,
            single_line(&hold.reason)
        )
    }
}

pub fn render_hold_clear(out_data: &HoldClearOutput) -> String {
    if out_data.cleared {
        format!("Cleared hold on {}\n", out_data.task_id)
    } else {
        format!("No active hold on {}\n", out_data.task_id)
    }
}

pub fn render_hold_show(task_id: &str, hold: Option<&TaskHold>) -> String {
    match hold {
        Some(h) => {
            let by = non_empty_or(&h.by_actor, "unknown");
            let mut out = format!("{}  held by {} at {}\n", h.task_id, by, h.held_at);
            if let Some(until) = &h.until {
                let _ = writeln!(out, "  until: {until}");
            }
            if !h.reason.trim().is_empty() {
                let _ = writeln!(out, "  reason: {}", single_line(&h.reason));
            }
            out
        }
        None => format!("No active hold on {task_id}\n"),
    }
}

pub fn render_holds(holds: &[TaskHold]) -> String {
    if holds.is_empty() {
        return "No active holds.\n".to_string();
    }
    let id_w = holds
        .iter()
        .map(|h| h.task_id.len())
        .max()
        .unwrap_or(4)
        .max("TASK".len());
    let by_w = holds
        .iter()
        .map(|h| non_empty_or(&h.by_actor, "-").len())
        .max()
        .unwrap_or(2)
        .max("BY".len());
    let until_w = holds
        .iter()
        .map(|h| h.until.as_deref().unwrap_or("-").len())
        .max()
        .unwrap_or(5)
        .max("UNTIL".len());
    let mut out = String::new();
    let _ = writeln!(
        out,
        "{:<id_w$}  {:<by_w$}  {:<27}  {:<until_w$}  REASON",
        "TASK", "BY", "SINCE", "UNTIL"
    );
    for h in holds {
        let _ = writeln!(
            out,
            "{:<id_w$}  {:<by_w$}  {:<27}  {:<until_w$}  {}",
            h.task_id,
            non_empty_or(&h.by_actor, "-"),
            h.held_at,
            h.until.as_deref().unwrap_or("-"),
            single_line(&h.reason)
        );
    }
    out
}

pub fn render_lease_result(res: &LeaseResult) -> String {
    let l = &res.lease;
    let suffix = if res.deduped { " (deduped)" } else { "" };
    match res.outcome.as_str() {
        "acquired" => format!(
            "Acquired lease {} on {} for {} (fencing {}, expires {}){suffix}\n",
            l.lease_id, l.resource, l.holder_task_id, l.fencing, l.expires_at
        ),
        "already_held" => format!(
            "Lease {} on {} already held by {} (fencing {}, expires {}){suffix}\n",
            l.lease_id, l.resource, l.holder_task_id, l.fencing, l.expires_at
        ),
        "renewed" => format!(
            "Renewed lease {} on {} for {} (fencing {}, expires {}){suffix}\n",
            l.lease_id, l.resource, l.holder_task_id, l.fencing, l.expires_at
        ),
        "released" => format!(
            "Released lease {} on {} (fencing {}){suffix}\n",
            l.lease_id, l.resource, l.fencing
        ),
        "already_ended" => format!(
            "Lease {} on {} had already ended (state={}){suffix}\n",
            l.lease_id,
            non_empty_or(&l.resource, "-"),
            l.state
        ),
        other => format!(
            "Lease {} on {}: {other} (state={}, fencing {}){suffix}\n",
            l.lease_id, l.resource, l.state, l.fencing
        ),
    }
}

pub fn render_lease_line(l: &Lease) -> String {
    let state = if l.state == LEASE_STATE_HELD {
        format!("held by {} until {}", l.holder_task_id, l.expires_at)
    } else if let Some(ended) = &l.ended_at {
        format!(
            "{} by {} at {} ({})",
            l.state,
            l.holder_task_id,
            ended,
            non_empty_or(&l.end_reason, "-")
        )
    } else {
        format!(
            "{} by {} ({})",
            l.state,
            l.holder_task_id,
            non_empty_or(&l.end_reason, "-")
        )
    };
    let mut line = format!(
        "{}  {}  {}  fencing {}",
        l.resource, state, l.lease_id, l.fencing
    );
    if !l.purpose.trim().is_empty() {
        let _ = write!(line, "  {}", truncate(&single_line(&l.purpose), 80));
    }
    line.push('\n');
    line
}

pub fn render_leases(leases: &[Lease]) -> String {
    if leases.is_empty() {
        return "No leases found.\n".to_string();
    }
    let mut out = String::new();
    for l in leases {
        out.push_str(&render_lease_line(l));
    }
    out
}

pub fn render_close_result(res: &CloseResult) -> String {
    let mut out = String::new();
    match res.outcome {
        CloseOutcome::Verified => {
            if let Some(v) = &res.verdict {
                let _ = writeln!(
                    out,
                    "Closed {} (verified, verdict {}, by {})",
                    res.task_id,
                    v.id,
                    non_empty_or(&v.actor, "verifier")
                );
                if !v.reason.trim().is_empty() {
                    let _ = writeln!(out, "  reason: {}", single_line(&v.reason));
                }
                if let Some(items) = v.evidence.get("criteria").and_then(|c| c.as_array()) {
                    for item in items {
                        let crit = item["criterion"].as_str().unwrap_or("");
                        let ev = item["evidence"].as_str().unwrap_or("");
                        let src = item["source"].as_str().unwrap_or("");
                        let _ = writeln!(
                            out,
                            "  ✓ {} — {} [{}]",
                            single_line(crit),
                            single_line(ev),
                            single_line(src)
                        );
                    }
                }
            } else {
                let _ = writeln!(out, "Closed {} (verified)", res.task_id);
            }
        }
        CloseOutcome::Attested => {
            if let Some(v) = &res.verdict {
                let _ = writeln!(
                    out,
                    "Closed {} (closed on attestation, verdict {}, by {})",
                    res.task_id,
                    v.id,
                    non_empty_or(&v.actor, "coordinator")
                );
                if !v.reason.trim().is_empty() {
                    let _ = writeln!(out, "  reason: {}", single_line(&v.reason));
                }
                if let Some(items) = v
                    .evidence
                    .get("attested_criteria")
                    .and_then(|c| c.as_array())
                {
                    for item in items {
                        let crit = item["criterion"].as_str().unwrap_or("");
                        let ev = item["evidence"].as_str().unwrap_or("");
                        let src = item["source"].as_str().unwrap_or("");
                        let _ = writeln!(
                            out,
                            "  ✓ (attested) {} — {} [{}]",
                            single_line(crit),
                            single_line(ev),
                            single_line(src)
                        );
                    }
                }
                if let Some(passed) = v.evidence.get("passed_criteria").and_then(|c| c.as_array()) {
                    if !passed.is_empty() {
                        let _ = writeln!(
                            out,
                            "  previously verified-passed: {} criterion(ia)",
                            passed.len()
                        );
                    }
                }
            } else {
                let _ = writeln!(out, "Closed {} (closed on attestation)", res.task_id);
            }
        }
        CloseOutcome::Operator => {
            if let Some(v) = &res.verdict {
                let _ = writeln!(
                    out,
                    "Closed {} (operator, verdict {}, by {}): {}",
                    res.task_id,
                    v.id,
                    non_empty_or(&v.actor, "operator"),
                    single_line(&v.reason)
                );
            } else {
                let _ = writeln!(out, "Closed {} (operator)", res.task_id);
            }
        }
        CloseOutcome::Failed => {
            let _ = writeln!(
                out,
                "Close refused for {}: verification failed (status={}, event={})",
                res.task_id,
                res.status,
                res.event_id.as_deref().unwrap_or("-")
            );
            if let Some(eval) = &res.evaluation {
                for c in &eval.criteria {
                    match c.status {
                        CriterionStatus::Failed => {
                            let _ = writeln!(
                                out,
                                "  ✗ {} — {} [{}]",
                                single_line(&c.criterion),
                                single_line(&c.evidence),
                                single_line(&c.source)
                            );
                        }
                        CriterionStatus::Passed => {
                            let _ = writeln!(
                                out,
                                "  ✓ {} — {} [{}]",
                                single_line(&c.criterion),
                                single_line(&c.evidence),
                                single_line(&c.source)
                            );
                        }
                        CriterionStatus::Blocked => {
                            let _ = writeln!(
                                out,
                                "  ? {} [blocked: {}]",
                                single_line(&c.criterion),
                                single_line(&c.blocked_by)
                            );
                        }
                    }
                }
                if let Some(weak) = &eval.weak {
                    let _ = writeln!(out, "  weak criteria: {}", single_line(&weak.why));
                    for s in &weak.suggest {
                        let _ = writeln!(out, "    suggest: {}", single_line(s));
                    }
                }
            }
        }
        CloseOutcome::Unverifiable => {
            let awaiting = res.pending_attestation.is_some();
            let state_label = if awaiting {
                "awaiting attestation"
            } else {
                "standing failure holds (attestation not armed)"
            };
            let _ = writeln!(
                out,
                "Close refused for {}: unverifiable — {} (status={}, event={})",
                res.task_id,
                state_label,
                res.status,
                res.event_id.as_deref().unwrap_or("-")
            );
            if let Some(eval) = &res.evaluation {
                if !eval.passed_criteria.is_empty() {
                    let _ = writeln!(out, "  passed (credited):");
                    for p in &eval.passed_criteria {
                        let _ = writeln!(
                            out,
                            "    ✓ {} — {} [{}]",
                            single_line(&p.criterion),
                            single_line(&p.evidence),
                            single_line(&p.source)
                        );
                    }
                }
                if !eval.blocked_criteria.is_empty() {
                    let _ = writeln!(out, "  blocked:");
                    for b in &eval.blocked_criteria {
                        let _ = writeln!(
                            out,
                            "    ? {} [blocked: {}]",
                            single_line(&b.criterion),
                            single_line(&b.blocked_by)
                        );
                    }
                }
            }
        }
        CloseOutcome::Weak => {
            let _ = writeln!(
                out,
                "Close refused for {}: weak acceptance criteria (status={}, event={})",
                res.task_id,
                res.status,
                res.event_id.as_deref().unwrap_or("-")
            );
            if let Some(weak) = res.evaluation.as_ref().and_then(|e| e.weak.as_ref()) {
                let _ = writeln!(out, "  why: {}", single_line(&weak.why));
                if !weak.suggest.is_empty() {
                    let _ = writeln!(out, "  suggested criteria:");
                    for s in &weak.suggest {
                        let _ = writeln!(out, "    - {}", single_line(s));
                    }
                }
            }
        }
    }
    if res.closed && !res.unblocked_task_ids.is_empty() {
        let noun = if res.unblocked_task_ids.len() == 1 {
            "task"
        } else {
            "tasks"
        };
        let _ = writeln!(
            out,
            "Unblocked {} {noun}: {}",
            res.unblocked_task_ids.len(),
            res.unblocked_task_ids.join(", ")
        );
    }
    if res.closed && !res.open_child_ids.is_empty() {
        let noun = if res.open_child_ids.len() == 1 {
            "child"
        } else {
            "children"
        };
        let _ = writeln!(
            out,
            "Warning: {} open {noun} still active under {}: {}",
            res.open_child_ids.len(),
            res.task_id,
            res.open_child_ids.join(", ")
        );
    }
    out
}

pub fn render_decision(dec: &qm_store::Decision) -> String {
    let mut out = String::new();
    let task_part = match (&dec.task_id, dec.task_status) {
        (Some(tid), Some(st)) => format!("  task={tid} ({st})"),
        (Some(tid), None) => format!("  task={tid}"),
        (None, _) => String::new(),
    };
    let _ = writeln!(
        out,
        "{}  [{}]  state={}{task_part}",
        dec.id, dec.kind, dec.state
    );
    if !dec.subject.is_empty() {
        let _ = writeln!(out, "  subject:  {}", single_line(&dec.subject));
    }
    if !dec.question.is_empty() {
        let _ = writeln!(out, "  question: {}", single_line(&dec.question));
    }
    if !dec.answer.is_empty() {
        let label = if dec.state == qm_store::DecisionState::Withdrawn {
            "reason"
        } else {
            "answer"
        };
        let _ = writeln!(out, "  {label:<8}: {}", single_line(&dec.answer));
    }
    if !dec.answered_by.is_empty() {
        let via = if dec.via.is_empty() {
            String::new()
        } else {
            format!(" via {}", dec.via)
        };
        let _ = writeln!(out, "  by:       {}{via}", dec.answered_by);
    }
    let _ = writeln!(out, "  opened:   {}", dec.opened_at);
    if let Some(ref resolved) = dec.resolved_at {
        let _ = writeln!(out, "  resolved: {resolved}");
    }
    out
}

pub fn render_decisions_list(decisions: &[qm_store::Decision]) -> String {
    if decisions.is_empty() {
        return "No decisions found.\n".to_string();
    }
    let mut out = String::new();
    for dec in decisions {
        let task = dec.task_id.as_deref().unwrap_or("-");
        let summary = if !dec.question.is_empty() {
            truncate(&single_line(&dec.question), 90)
        } else {
            truncate(&single_line(&dec.subject), 90)
        };
        let _ = writeln!(
            out,
            "{}  {:<9}  [{:<8}]  task={:<10}  {}",
            dec.id, dec.state, dec.kind, task, summary
        );
    }
    let _ = writeln!(out, "\n{} decision(s)", decisions.len());
    out
}

pub fn render_verification_state(state: &TaskVerificationState) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "{}  (status={})", state.task_id, state.status);

    let derived_tag = if state.criteria.derived {
        " [derived]"
    } else {
        ""
    };
    let _ = writeln!(
        out,
        "\nCriteria ({}){derived_tag}:",
        state.criteria.criteria.len()
    );
    for c in &state.criteria.criteria {
        let _ = writeln!(out, "  - {}", single_line(c));
    }

    if let Some(pa) = &state.pending_attestation {
        let _ = writeln!(
            out,
            "\nPending attestation ({}, recorded {}):",
            pa.event_id, pa.recorded_at
        );
        if !pa.passed_criteria.is_empty() {
            let _ = writeln!(out, "  Passed (credited):");
            for p in &pa.passed_criteria {
                let _ = writeln!(
                    out,
                    "    ✓ {} — {} [{}]",
                    single_line(&p.criterion),
                    single_line(&p.evidence),
                    single_line(&p.source)
                );
            }
        }
        let _ = writeln!(out, "  Blocked (requires attestation):");
        for b in &pa.blocked_criteria {
            let _ = writeln!(
                out,
                "    ? {} [blocked: {}]",
                single_line(&b.criterion),
                single_line(&b.blocked_by)
            );
        }
    }

    let _ = writeln!(out, "\nClose verdicts ({}):", state.verdicts.len());
    if state.verdicts.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        for v in &state.verdicts {
            let active = state.close_verdict.as_ref().is_some_and(|cv| cv.id == v.id);
            let active_tag = if active { " [active]" } else { "" };
            let _ = writeln!(
                out,
                "  {}  {}  by={}  {}{active_tag}",
                v.id,
                close_kind_label(v.kind.as_str()),
                non_empty_or(&v.actor, "-"),
                v.verified_at
            );
            if !v.reason.trim().is_empty() {
                let _ = writeln!(out, "    reason: {}", single_line(&v.reason));
            }
            if v.kind == VERDICT_KIND_ATTESTED {
                if let Some(items) = v
                    .evidence
                    .get("attested_criteria")
                    .and_then(|c| c.as_array())
                {
                    for item in items {
                        let _ = writeln!(
                            out,
                            "    ✓ (attested) {} — {} [{}]",
                            single_line(item["criterion"].as_str().unwrap_or("")),
                            single_line(item["evidence"].as_str().unwrap_or("")),
                            single_line(item["source"].as_str().unwrap_or(""))
                        );
                    }
                }
            } else if let Some(items) = v.evidence.get("criteria").and_then(|c| c.as_array()) {
                for item in items {
                    let _ = writeln!(
                        out,
                        "    ✓ {} — {} [{}]",
                        single_line(item["criterion"].as_str().unwrap_or("")),
                        single_line(item["evidence"].as_str().unwrap_or("")),
                        single_line(item["source"].as_str().unwrap_or(""))
                    );
                }
            }
        }
    }

    let _ = writeln!(
        out,
        "\nEvaluation history ({}, newest first):",
        state.evaluation_history.len()
    );
    if state.evaluation_history.is_empty() {
        let _ = writeln!(out, "  (none)");
    } else {
        for ev in &state.evaluation_history {
            let _ = writeln!(
                out,
                "  #{}  {}  {}  by={}  {}",
                ev.seq,
                ev.created_at,
                evaluation_outcome_label(ev.record.outcome),
                non_empty_or(&ev.actor, "-"),
                ev.event_id
            );
            if let Some(weak) = &ev.record.weak {
                let _ = writeln!(out, "    weak: {}", single_line(&weak.why));
            }
            for f in &ev.record.failed_criteria {
                let _ = writeln!(
                    out,
                    "    ✗ {} — {} [{}]",
                    single_line(&f.criterion),
                    single_line(&f.evidence),
                    single_line(&f.source)
                );
            }
            for b in &ev.record.blocked_criteria {
                let _ = writeln!(
                    out,
                    "    ? {} [blocked: {}]",
                    single_line(&b.criterion),
                    single_line(&b.blocked_by)
                );
            }
        }
    }

    out
}

fn close_kind_label(kind: &str) -> &str {
    match kind {
        VERDICT_KIND_ATTESTED => "closed on attestation",
        other => other,
    }
}

fn evaluation_outcome_label(outcome: EvaluationOutcome) -> &'static str {
    match outcome {
        EvaluationOutcome::Passed => "passed",
        EvaluationOutcome::Failed => "failed",
        EvaluationOutcome::Unverifiable => "unverifiable",
        EvaluationOutcome::Weak => "weak",
    }
}

fn format_close_kind_tag(kind: Option<&str>) -> String {
    match kind {
        Some(k) => format!("[{}]", close_kind_label(k)),
        None => "[-]".to_string(),
    }
}

fn non_empty_or<'a>(val: &'a str, fallback: &'a str) -> &'a str {
    if val.trim().is_empty() {
        fallback
    } else {
        val
    }
}

fn single_line(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn truncate(s: &str, max_chars: usize) -> String {
    let mut chars = s.chars();
    let prefix: String = chars.by_ref().take(max_chars).collect();
    if chars.next().is_some() {
        format!("{prefix}…")
    } else {
        prefix
    }
}

#[derive(Debug, Serialize)]
pub struct WorkflowPrimeOutput {
    pub task_id: Option<String>,
    pub worker: WorkerIdentity,
    pub workflow: Vec<String>,
}

pub fn build_workflow_prime(worker: WorkerIdentity) -> WorkflowPrimeOutput {
    WorkflowPrimeOutput {
        task_id: None,
        worker,
        workflow: vec![
            "Inspect tasks: `quartermaster-rs tasks`, `quartermaster-rs task <id>`, `quartermaster-rs prime <id>`, `quartermaster-rs catchup`.".to_string(),
            "Claim and work: `quartermaster-rs claim <id>`, `quartermaster-rs note <id> \"<text>\"`, `quartermaster-rs status <id> <status>`.".to_string(),
            "Record evidence pointers in notes so the Phase 3 context digest tracks them: PR URLs (`PR: https://github.com/<owner>/<repo>/pull/<n>`), Actions run URLs, and `RAN: <command> -> <result>` lines.".to_string(),
            "Verify and close: `quartermaster-rs prime <id> --verify` emits the 1:1 evaluation skeleton; fill it and submit `quartermaster-rs close <id> --eval <file|->`.".to_string(),
            format!("Attestation fence: any session with {QM_WORKER_TASK_ENV} set is a worker and can NEVER attest a close (`close --attest` is coordinator/operator-only)."),
        ],
    }
}

pub fn render_workflow_prime(out_data: &WorkflowPrimeOutput) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "# Quartermaster session prime (no active task)");
    let _ = writeln!(
        out,
        "\nNo task ID was passed and {QM_WORKER_TASK_ENV} is unset."
    );
    let _ = writeln!(out, "Worker fence: {}", out_data.worker.fence_notice);
    let _ = writeln!(out, "\n## Workflow");
    for line in &out_data.workflow {
        let _ = writeln!(out, "- {line}");
    }
    let _ = writeln!(
        out,
        "\nRun `quartermaster-rs prime <id>` for a task's full brief, or `quartermaster-rs prime <id> --verify` for its evaluation skeleton."
    );
    out
}

/// Renders a task priming brief using the default progressive token budget
/// ([`DEFAULT_PRIME_BUDGET_CHARS`]).
pub fn render_prime(data: &PrimeData) -> String {
    render_prime_with_budget(data, DEFAULT_PRIME_BUDGET_CHARS)
}

/// Token-budgeted progressive-disclosure `prime` renderer (T2.3):
/// - **L0 (always inline):** Task identity, status/claim/fence, compact
///   `## Operational status` rendered from projections, live `## Git worktree state`
///   snapshot, Goal/Description, enumerated Acceptance Criteria + digests,
///   unresolved blockers, Evidence pointers, urgent sibling inbox, and workflow
///   instructions (including `quartermaster-rs submit`).
/// - **L1 (budget-filled, newest-first):** High-signal engineering notes from
///   `qm.task_notes` (deprioritizing legacy operational chatter), each soft-capped
///   at [`PRIME_NOTE_SOFT_CAP_CHARS`] with a `quartermaster-rs notes <id> --seq <N>`
///   pointer, plus active review details, non-urgent sibling inbox, and children.
/// - **L2 (pointers only):** Explicit pointers when notes/children/history are
///   omitted to stay within `budget_chars`.
pub fn render_prime_with_budget(data: &PrimeData, budget_chars: usize) -> String {
    let budget = budget_chars.max(1024);

    // 1. Build L0 core header & immutable operational/criteria sections.
    let mut header = String::new();
    let _ = writeln!(
        header,
        "# Task prime: {} — {}",
        data.id,
        single_line(&data.title)
    );
    let _ = writeln!(
        header,
        "Status:    {}  (P{}, {}, {})",
        data.status, data.priority, data.issue_type, data.task_kind
    );
    if let Some(repo) = &data.repo {
        let _ = writeln!(header, "Repo:      {repo}");
    }
    if !data.labels.is_empty() {
        let _ = writeln!(header, "Labels:    {}", data.labels.join(", "));
    }
    if let Some(parent) = &data.parent {
        let _ = writeln!(
            header,
            "Parent:    {}  [{} P{}]  {}",
            parent.id,
            parent.status,
            parent.priority,
            single_line(&parent.title)
        );
    }

    // Claim state
    if !data.claim.claimed_by.is_empty() {
        let mut claim_line = format!("{} (fencing {}", data.claim.claimed_by, data.claim.fencing);
        if let Some(at) = &data.claim.claimed_at {
            let _ = write!(claim_line, ", since {at}");
        }
        if let Some(exp) = &data.claim.expires_at {
            if data.claim_expired {
                let _ = write!(claim_line, ", EXPIRED at {exp}");
            } else {
                let _ = write!(claim_line, ", expires {exp}");
            }
        } else {
            claim_line.push_str(", no TTL");
        }
        claim_line.push(')');
        let _ = writeln!(header, "Claim:     {claim_line}");
    } else {
        let _ = writeln!(
            header,
            "Claim:     unclaimed (fencing {})",
            data.claim.fencing
        );
    }

    // Hold state
    if let Some(hold) = &data.hold {
        let state = if data.hold_active {
            "ACTIVE"
        } else {
            "expired"
        };
        let by = non_empty_or(&hold.by_actor, "unknown");
        let mut hold_line = format!("{state} by {by} at {}", hold.held_at);
        if let Some(until) = &hold.until {
            let _ = write!(hold_line, " until {until}");
        }
        if !hold.reason.trim().is_empty() {
            let _ = write!(hold_line, " — {}", single_line(&hold.reason));
        }
        let _ = writeln!(header, "Hold:      {hold_line}");
    }

    // Recorded dispatch state (kept inline for backward compatibility)
    if let Some(disp) = &data.latest_dispatch {
        let model_part = disp
            .model
            .as_deref()
            .map(|m| format!(" model={m}"))
            .unwrap_or_default();
        let retries_part = if disp.retries.is_empty() {
            String::new()
        } else {
            format!(
                "  retries={}({})",
                disp.retries.count,
                disp.retries.format_breakdown()
            )
        };
        let _ = writeln!(
            header,
            "Dispatch:  {} ({}){}  workspace={}  pane={}  worktree={}  branch={}{retries_part}",
            disp.agent_kind,
            disp.mode.as_str(),
            model_part,
            disp.workspace_id,
            disp.pane_id,
            disp.worktree_path,
            non_empty_or(&disp.branch, "-")
        );
    }

    // Compact operational status header rendered from materialized projections (T2.3)
    render_operational_status_section(&mut header, data);

    // Live git worktree state snapshot (T2.3)
    if let Some(ref gs) = data.git_state {
        render_git_state_section(&mut header, gs);
    }

    // Worker identity & Phase 3 attestation fence
    let _ = writeln!(header, "\n## Worker identity & attestation fence");
    let _ = writeln!(header, "- {}", data.worker.fence_notice);

    // Footer (always included in L0)
    let mut footer = String::new();
    let _ = writeln!(footer, "\n## How to work this task");
    let _ = writeln!(
        footer,
        "- When work is ready for independent review, submit via `quartermaster-rs submit {} --summary \"<summary>\"`.",
        data.id
    );
    let _ = writeln!(
        footer,
        "- Every acceptance criterion above will be evaluated strictly on observed evidence via `quartermaster-rs close {} --eval <file|->`.",
        data.id
    );
    let _ = writeln!(
        footer,
        "- Evidence pointers hashed into the verification context digest are extracted from engineering task notes:"
    );
    let _ = writeln!(
        footer,
        "  - GitHub PR URLs: `quartermaster-rs note {} \"PR: https://github.com/<owner>/<repo>/pull/<n>\"`",
        data.id
    );
    let _ = writeln!(
        footer,
        "  - GitHub Actions run URLs: `quartermaster-rs note {} \"RUN: https://github.com/<owner>/<repo>/actions/runs/<n>\"`",
        data.id
    );
    let _ = writeln!(
        footer,
        "  - Command/test receipts (`RAN:` lines): `quartermaster-rs note {} \"RAN: <command> -> <observed result>\"`",
        data.id
    );
    let _ = writeln!(
        footer,
        "- Adding or changing criteria or evidence pointers changes `context_digest` and invalidates any pending attestation hand-off."
    );
    let _ = writeln!(
        footer,
        "- To prepare a verification evaluation, run `quartermaster-rs prime {} --verify` (or `--verify --skeleton`), fill every criterion's `status`/`evidence`/`source` (or `blocked_by`), and pass it to `quartermaster-rs close {} --eval <file|->`.",
        data.id, data.id
    );
    let _ = writeln!(
        footer,
        "- Worker fence: a session with `{QM_WORKER_TASK_ENV}` set can NEVER attest a close (`close --attest` is refused); attestation is coordinator/operator-only."
    );

    // Acceptance criteria & digests (always L0)
    let mut criteria_sec = String::new();
    let derived_tag = if data.criteria.derived {
        " [derived from goal/description]"
    } else {
        ""
    };
    let _ = writeln!(
        criteria_sec,
        "\n## Acceptance criteria ({}){derived_tag}",
        data.criteria.criteria.len()
    );
    for (idx, crit) in data.criteria.criteria.iter().enumerate() {
        let _ = writeln!(criteria_sec, "{}. {}", idx + 1, crit);
    }
    let _ = writeln!(criteria_sec, "Criteria digest: {}", data.criteria_digest);
    let _ = writeln!(criteria_sec, "Context digest:  {}", data.context_digest);

    // Dependencies (always L0 — blockers first)
    let mut deps_sec = String::new();
    let _ = writeln!(
        deps_sec,
        "\n## Dependencies ({}, blockers first)",
        data.dependencies.len()
    );
    if data.dependencies.is_empty() {
        let _ = writeln!(deps_sec, "(none)");
    } else {
        for dep in &data.dependencies {
            let tag = if dep.unresolved_blocker {
                "[UNRESOLVED BLOCKER] "
            } else {
                ""
            };
            let status = if dep.is_external {
                " [external]".to_string()
            } else if let Some(st) = &dep.depends_on_status {
                format!(" ({st})")
            } else {
                String::new()
            };
            let title = dep
                .depends_on_title
                .as_deref()
                .map(|t| format!(" — {}", single_line(t)))
                .unwrap_or_default();
            let _ = writeln!(
                deps_sec,
                "- {tag}{} -> {}{}{}",
                dep.dep_type, dep.depends_on, status, title
            );
        }
    }

    // Evidence pointers & verification summary (always L0)
    let mut evidence_sec = String::new();
    render_evidence_and_verification_section(&mut evidence_sec, data);

    // Compute remaining budget for Description/Design + L1 sections.
    let fixed_len = header.chars().count()
        + criteria_sec.chars().count()
        + deps_sec.chars().count()
        + evidence_sec.chars().count()
        + footer.chars().count();
    let mut remaining = budget.saturating_sub(fixed_len);

    // Goal / Description / Design (soft-capped only if huge relative to remaining budget)
    let mut desc_sec = String::new();
    let _ = writeln!(desc_sec, "\n## Goal / Description");
    let desc_cap = (remaining * 2 / 3).max(400);
    if data.description.trim().is_empty() {
        let _ = writeln!(desc_sec, "(no description)");
    } else {
        let trimmed = data.description.trim_end();
        let d_chars = trimmed.chars().count();
        if d_chars > desc_cap {
            let prefix: String = trimmed.chars().take(desc_cap).collect();
            let _ = writeln!(
                desc_sec,
                "{prefix}\n[description truncated to {desc_cap} of {d_chars} chars — run `quartermaster-rs task {}` for full text]",
                data.id
            );
        } else {
            let _ = writeln!(desc_sec, "{trimmed}");
        }
    }
    if !data.design.trim().is_empty() {
        let _ = writeln!(desc_sec, "\n## Design");
        let trimmed = data.design.trim_end();
        let design_cap = (remaining / 3).max(200);
        let d_chars = trimmed.chars().count();
        if d_chars > design_cap {
            let prefix: String = trimmed.chars().take(design_cap).collect();
            let _ = writeln!(
                desc_sec,
                "{prefix}\n[design truncated to {design_cap} of {d_chars} chars — run `quartermaster-rs task {}` for full text]",
                data.id
            );
        } else {
            let _ = writeln!(desc_sec, "{trimmed}");
        }
    }
    remaining = remaining.saturating_sub(desc_sec.chars().count());

    // L1 sections: Children, Review loop, Siblings, Engineering Notes — all
    // progressively filled within `remaining`, falling back to L2 pointers.
    let mut children_sec = String::new();
    if data.total_children > 0 {
        let mut full_children = String::new();
        let trunc = if data.children_truncated {
            format!(
                " (showing {} of {}; truncated)",
                data.children.len(),
                data.total_children
            )
        } else {
            format!(" ({})", data.total_children)
        };
        let _ = writeln!(full_children, "\n## Children{trunc}");
        for child in &data.children {
            let _ = writeln!(
                full_children,
                "- {}  [{} P{}]  {}",
                child.id,
                child.status,
                child.priority,
                single_line(&child.title)
            );
        }
        if full_children.chars().count() <= remaining {
            remaining = remaining.saturating_sub(full_children.chars().count());
            children_sec = full_children;
        } else {
            let open_cnt = data
                .children
                .iter()
                .filter(|c| c.status != qm_store::TaskStatus::Closed)
                .count();
            let pointer = format!(
                "\n## Children ({} total, {} open shown; omitted for token budget — run `quartermaster-rs task {}`)\n",
                data.total_children, open_cnt, data.id
            );
            remaining = remaining.saturating_sub(pointer.chars().count());
            children_sec = pointer;
        }
    }

    let mut review_sec = String::new();
    if let Some(ref lp) = data.review_loop {
        let mut full_rev = String::new();
        render_prime_review_section(&mut full_rev, lp);
        if full_rev.chars().count() <= remaining {
            remaining = remaining.saturating_sub(full_rev.chars().count());
            review_sec = full_rev;
        } else {
            let pointer = format!(
                "\n## Review loop ({}, round {}, omitted for token budget — run `quartermaster-rs review status {}`)\n",
                lp.state,
                format_round_progress(lp.current_round, lp.max_rounds),
                data.id
            );
            remaining = remaining.saturating_sub(pointer.chars().count());
            review_sec = pointer;
        }
    }

    let mut siblings_sec = String::new();
    if !data.siblings.is_empty() {
        let mut full_sib = String::new();
        render_prime_siblings_section(&mut full_sib, &data.siblings);
        let has_urgent = data
            .siblings
            .pending_tells
            .iter()
            .chain(data.siblings.open_questions.iter())
            .chain(data.siblings.active_broadcasts.iter())
            .any(|m| {
                m.metadata
                    .get("urgent")
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false)
            });
        let pending_msg_count = data.siblings.pending_tells.len()
            + data.siblings.open_questions.len()
            + data.siblings.active_broadcasts.len()
            + data.siblings.pending_handoffs.len();
        if full_sib.chars().count() <= remaining || has_urgent {
            remaining = remaining.saturating_sub(full_sib.chars().count());
            siblings_sec = full_sib;
        } else {
            let pointer = format!(
                "\n## Sibling inbox ({} pending message(s), {} file claim(s); omitted for token budget — run `quartermaster-rs msg list --task {}`)\n",
                pending_msg_count,
                data.siblings.active_file_claims.len(),
                data.id
            );
            remaining = remaining.saturating_sub(pointer.chars().count());
            siblings_sec = pointer;
        }
    }

    // L1/L2 Engineering notes (budget-bounded, prioritizing non-legacy-operational notes)
    let mut notes_sec = String::new();
    render_budgeted_notes_section(&mut notes_sec, data, remaining);

    let mut out = String::with_capacity(budget.min(32_768));
    out.push_str(&header);
    out.push_str(&desc_sec);
    out.push_str(&criteria_sec);
    out.push_str(&deps_sec);
    out.push_str(&children_sec);
    out.push_str(&evidence_sec);
    out.push_str(&review_sec);
    out.push_str(&siblings_sec);
    out.push_str(&notes_sec);
    out.push_str(&footer);
    out
}

fn render_operational_status_section(out: &mut String, data: &PrimeData) {
    let has_any = data.latest_dispatch_failure.is_some()
        || data.latest_submission.is_some()
        || data.latest_cleanup.is_some()
        || data.active_schedule_alert.is_some()
        || !data.recent_gate_artifacts.is_empty();
    if !has_any {
        return;
    }
    let _ = writeln!(out, "\n## Operational status");
    if let Some(ref sub) = data.latest_submission {
        let short_sha: String = sub.head_sha.chars().take(10).collect();
        let _ = writeln!(
            out,
            "- Submission: {} at head {} by {} ({}) — {}",
            sub.submission_id,
            short_sha,
            non_empty_or(&sub.submitted_by, "unknown"),
            sub.submitted_at,
            truncate(&single_line(&sub.summary), 120)
        );
    }
    if let Some(ref fail) = data.latest_dispatch_failure {
        let _ = writeln!(
            out,
            "- Last dispatch failure: {} ({}, stage={}, attempts={}) — {}",
            fail.event_id,
            fail.failed_at,
            non_empty_or(&fail.stage, "unknown"),
            fail.attempts,
            truncate(&single_line(&fail.error), 120)
        );
    }
    if let Some(ref alert) = data.active_schedule_alert {
        let _ = writeln!(
            out,
            "- Active schedule alert: [{}] {} — {}",
            alert.schedule_name,
            alert.reason_code,
            truncate(&single_line(&alert.summary), 120)
        );
    }
    if let Some(ref cl) = data.latest_cleanup {
        let _ = writeln!(
            out,
            "- Cleanup: {} at {} (by {}, {})",
            cl.outcome.as_str(),
            cl.cleaned_at,
            non_empty_or(&cl.actor, "unknown"),
            cl.event_id
        );
    }
    if !data.recent_gate_artifacts.is_empty() {
        let passed = data
            .recent_gate_artifacts
            .iter()
            .filter(|a| a.passed)
            .count();
        let total = data.recent_gate_artifacts.len();
        let latest = &data.recent_gate_artifacts[0];
        let _ = writeln!(
            out,
            "- Pre-review gates: {passed}/{total} passed (latest: {} exit={} {})",
            non_empty_or(&latest.gate_name, &latest.command),
            latest.exit_code,
            latest.artifact_id
        );
    }
}

fn render_git_state_section(out: &mut String, gs: &GitWorktreeState) {
    let _ = writeln!(out, "\n## Git worktree state");
    let branch_label = gs
        .branch
        .as_deref()
        .map(|b| format!("branch {b}"))
        .unwrap_or_else(|| "detached HEAD".to_string());
    let sync_part = if let Some(ref base) = gs.base_ref {
        format!("  ({} ahead / {} behind {})", gs.ahead, gs.behind, base)
    } else {
        String::new()
    };
    let _ = writeln!(
        out,
        "- {branch_label} @ {}{sync_part}  ({})",
        gs.head_short, gs.worktree_path
    );
    if gs.is_dirty() {
        let _ = writeln!(
            out,
            "- Working tree: dirty ({} staged, {} modified, {} untracked)",
            gs.staged, gs.unstaged, gs.untracked
        );
        for f in gs.dirty_files.iter().take(6) {
            let _ = writeln!(out, "  {f}");
        }
        if gs.dirty_files.len() > 6 {
            let _ = writeln!(out, "  ... (+{} more)", gs.dirty_files.len() - 6);
        }
    } else {
        let _ = writeln!(out, "- Working tree: clean");
    }
    if !gs.recent_commits.is_empty() {
        let _ = writeln!(out, "- Recent commits:");
        for c in &gs.recent_commits {
            let _ = writeln!(out, "  - {c}");
        }
    }
}

fn render_budgeted_notes_section(out: &mut String, data: &PrimeData, mut budget: usize) {
    // Separate high-signal engineering notes from any legacy operational notes
    // in pre-Sprint-3 databases so operational chatter never evicts real notes.
    let (eng_notes, legacy_op_count): (Vec<&TaskNote>, usize) = {
        let mut eng = Vec::new();
        let mut legacy = 0usize;
        for n in &data.notes {
            if is_legacy_operational_note(&n.body) {
                legacy += 1;
            } else {
                eng.push(n);
            }
        }
        (eng, legacy)
    };

    let mut rendered_entries: Vec<String> = Vec::new();
    let mut budget_omitted = 0usize;
    let note_cap = PRIME_NOTE_SOFT_CAP_CHARS.min(MAX_PRIME_NOTE_CHARS);

    for note in &eng_notes {
        let actor = non_empty_or(&note.actor, "unknown");
        let trimmed = note.body.trim_end();
        let char_count = trimmed.chars().count();
        let body_display = if char_count > note_cap {
            let prefix: String = trimmed.chars().take(note_cap).collect();
            format!(
                "{prefix}\n[note truncated to {note_cap} of {char_count} chars — run `quartermaster-rs notes {} --seq {}`]",
                data.id, note.seq
            )
        } else {
            trimmed.to_string()
        };
        let mut entry = format!("- #{}  {}  {}\n", note.seq, note.created_at, actor);
        for line in body_display.lines() {
            let _ = writeln!(entry, "    {line}");
        }
        let entry_len = entry.chars().count();
        if entry_len <= budget {
            budget = budget.saturating_sub(entry_len);
            rendered_entries.push(entry);
        } else {
            budget_omitted += 1;
        }
    }

    let total_omitted = data.notes_omitted as usize + budget_omitted;
    let legacy_suffix = if legacy_op_count > 0 {
        format!("; {legacy_op_count} legacy operational note(s) hidden")
    } else {
        String::new()
    };
    if total_omitted > 0 || data.notes_truncated {
        if budget_omitted > 0 {
            let _ = writeln!(
                out,
                "\n## Recent notes (showing {} of {}; {} older/budget-omitted note(s){legacy_suffix}, newest first — run `quartermaster-rs notes {}`)",
                rendered_entries.len(),
                data.total_notes,
                total_omitted,
                data.id
            );
        } else {
            let _ = writeln!(
                out,
                "\n## Recent notes (showing {} of {}; {} older note(s) omitted, limit={}{legacy_suffix}, newest first — run `quartermaster-rs notes {}`)",
                rendered_entries.len(),
                data.total_notes,
                data.notes_omitted,
                data.notes_limit,
                data.id
            );
        }
    } else {
        let _ = writeln!(
            out,
            "\n## Recent notes ({} of {}{legacy_suffix}, newest first)",
            rendered_entries.len(),
            data.total_notes
        );
    }

    if rendered_entries.is_empty() {
        if total_omitted > 0 {
            let _ = writeln!(
                out,
                "(notes omitted to fit token budget — run `quartermaster-rs notes {}`)",
                data.id
            );
        } else {
            let _ = writeln!(out, "(none)");
        }
    } else {
        for entry in rendered_entries {
            out.push_str(&entry);
        }
    }
}

pub fn render_submission(sub: &TaskSubmission) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Submitted {} for independent review ({})",
        sub.task_id, sub.submission_id
    );
    let _ = writeln!(out, "  head:            {}", sub.head_sha);
    let _ = writeln!(out, "  submitted_by:    {}", sub.submitted_by);
    let _ = writeln!(out, "  submitted_at:    {}", sub.submitted_at);
    let _ = writeln!(out, "  criteria_digest: {}", sub.criteria_digest);
    let _ = writeln!(out, "  context_digest:  {}", sub.context_digest);
    let _ = writeln!(out, "  summary:         {}", single_line(&sub.summary));
    out
}

pub fn render_notes_list(task_id: &str, notes: &[TaskNote]) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "Notes for {task_id} ({}):", notes.len());
    if notes.is_empty() {
        let _ = writeln!(out, "(none)");
        return out;
    }
    for note in notes {
        let actor = non_empty_or(&note.actor, "unknown");
        let _ = writeln!(out, "- #{}  {}  {}", note.seq, note.created_at, actor);
        for line in note.body.trim_end().lines() {
            let _ = writeln!(out, "    {line}");
        }
    }
    out
}

pub fn render_verify_prime(data: &PrimeData) -> String {
    let skeleton = build_evaluation_skeleton(&data.criteria);
    let skeleton_json =
        serde_json::to_string_pretty(&skeleton).unwrap_or_else(|_| "{}".to_string());

    let mut out = String::new();
    let _ = writeln!(
        out,
        "# Verification prime: {} — {}",
        data.id,
        single_line(&data.title)
    );
    let _ = writeln!(
        out,
        "Status:          {}  (P{}, {}, {})",
        data.status, data.priority, data.issue_type, data.task_kind
    );
    if let Some(repo) = &data.repo {
        let _ = writeln!(out, "Repo:            {repo}");
    }
    let _ = writeln!(out, "Criteria digest: {}", data.criteria_digest);
    let _ = writeln!(out, "Context digest:  {}", data.context_digest);

    let _ = writeln!(out, "\n## Worker identity & attestation fence");
    let _ = writeln!(out, "- {}", data.worker.fence_notice);
    let _ = writeln!(
        out,
        "- You may run `quartermaster-rs close {} --eval <file|->` to record your verification evaluation; if criteria are blocked, the store records `unverifiable` for coordinator/operator attestation.",
        data.id
    );

    let _ = writeln!(out, "\n## Goal / Description");
    if data.description.trim().is_empty() {
        let _ = writeln!(out, "(no description)");
    } else {
        let _ = writeln!(out, "{}", data.description.trim_end());
    }

    let derived_tag = if data.criteria.derived {
        " [derived from goal/description]"
    } else {
        ""
    };
    let _ = writeln!(
        out,
        "\n## Acceptance criteria ({}){derived_tag}",
        data.criteria.criteria.len()
    );
    for (idx, crit) in data.criteria.criteria.iter().enumerate() {
        let _ = writeln!(out, "{}. {}", idx + 1, crit);
    }

    render_evidence_and_verification_section(&mut out, data);
    if let Some(ref lp) = data.review_loop {
        render_prime_review_section(&mut out, lp);
    }
    if !data.siblings.is_empty() {
        render_prime_siblings_section(&mut out, &data.siblings);
    }
    render_bounded_notes_section(&mut out, data);

    let _ = writeln!(
        out,
        "\n## Evaluation skeleton (1:1 input for `close --eval`)"
    );
    let _ = writeln!(out, "```json\n{skeleton_json}\n```");

    let _ = writeln!(out, "\n## Verification hand-off instructions");
    let _ = writeln!(
        out,
        "1. Verify each criterion independently from observed evidence (files, commands, PRs, Actions runs, notes)."
    );
    let _ = writeln!(
        out,
        "2. Populate the skeleton above keeping every `criterion` string verbatim, exactly once:"
    );
    let _ = writeln!(
        out,
        "   - `status`: `\"passed\"`, `\"failed\"`, or `\"blocked\"`."
    );
    let _ = writeln!(
        out,
        "   - For `passed` / `failed`: set non-empty `evidence` and `source`, and leave `blocked_by` empty (`\"\"`)."
    );
    let _ = writeln!(
        out,
        "   - For `blocked`: set non-empty `blocked_by` explaining why it could not be observed."
    );
    let _ = writeln!(
        out,
        "   - Optional (explicit criteria only): add `\"weak\": {{\"why\": \"...\", \"suggest\": [\"...\"]}}` if the criteria set itself is too weak."
    );
    let _ = writeln!(
        out,
        "3. Submit the filled JSON to `quartermaster-rs close {} --eval <file|-> --actor verifier` (do NOT call `close --attest` from a worker context).",
        data.id
    );

    out
}

pub fn render_dispatch_brief(
    mode: DispatchMode,
    data: &PrimeData,
    worktree_path: &str,
    branch: &str,
    fencing: i64,
) -> String {
    let mut out = String::new();
    match mode {
        DispatchMode::Work => {
            let _ = writeln!(
                out,
                "You have been dispatched to work on task {}: {}",
                data.id,
                single_line(&data.title)
            );
            let _ = writeln!(
                out,
                "Claimed for you (fencing {fencing}). Worktree: {worktree_path} (branch {branch})."
            );
            let _ = writeln!(
                out,
                "{QM_WORKER_TASK_ENV}={} is set in this pane's environment (worker attestation fence armed).\n",
                data.id
            );
            out.push_str(&render_prime(data));
        }
        DispatchMode::Verify => {
            let _ = writeln!(
                out,
                "You have been dispatched to VERIFY task {}: {}",
                data.id,
                single_line(&data.title)
            );
            let _ = writeln!(
                out,
                "Claimed for verification (fencing {fencing}). Worktree: {worktree_path} (branch {branch})."
            );
            let _ = writeln!(
                out,
                "{QM_WORKER_TASK_ENV}={} is set in this pane's environment: submit `close {} --eval <file|->`, never `close --attest`.\n",
                data.id, data.id
            );
            out.push_str(&render_verify_prime(data));
        }
    }
    out
}

pub fn render_dispatch_output(out_data: &DispatchOutput) -> String {
    let mut out = String::new();
    if out_data.attached {
        let focus_note = if out_data.focused { " (focused)" } else { "" };
        let _ = writeln!(
            out,
            "Attached {} ({}, {} as {}, fencing {}){focus_note}",
            out_data.task_id,
            out_data.mode.as_str(),
            out_data.agent_kind,
            out_data.agent_name,
            out_data.claim_fencing
        );
    } else if out_data.already_running {
        let focus_note = if out_data.focused { " (focused)" } else { "" };
        let _ = writeln!(
            out,
            "Task {} is already running as {} ({}){focus_note}",
            out_data.task_id,
            out_data.agent_name,
            non_empty_or(&out_data.agent_kind, "unknown")
        );
    } else {
        let _ = writeln!(
            out,
            "Dispatched {} ({}, {} as {}, fencing {})",
            out_data.task_id,
            out_data.mode.as_str(),
            out_data.agent_kind,
            out_data.agent_name,
            out_data.claim_fencing
        );
    }
    let _ = writeln!(out, "  workspace: {}", out_data.workspace_id);
    let _ = writeln!(out, "  pane:      {}", out_data.pane_id);
    if let Some(tab) = &out_data.tab_id {
        let _ = writeln!(out, "  tab:       {tab}");
    }
    if !out_data.worktree_path.is_empty() {
        let reused = if out_data.worktree_reused && !out_data.attached {
            " (reused)"
        } else {
            ""
        };
        let _ = writeln!(out, "  worktree:  {}{reused}", out_data.worktree_path);
    }
    if !out_data.branch.is_empty() {
        let _ = writeln!(out, "  branch:    {}", out_data.branch);
    }
    if let Some(model) = &out_data.model {
        let _ = writeln!(out, "  model:     {model}");
    }
    if let Some(ev) = &out_data.event_id {
        let _ = writeln!(out, "  event:     {ev}");
    }
    if !out_data.retries.is_empty() {
        let _ = writeln!(
            out,
            "  retries:   {} ({})",
            out_data.retries.count,
            out_data.retries.format_breakdown()
        );
    }
    if let Some(attach_ev) = &out_data.attach_event_id {
        let _ = writeln!(out, "  attach:    {attach_ev}");
    }
    if let Some(fence) = &out_data.fence {
        if fence.armed {
            let _ = writeln!(
                out,
                "  fence:     {} ({})",
                fence.status.as_str(),
                single_line(&fence.detail)
            );
        } else {
            let _ = writeln!(
                out,
                "  fence:     {} — WARNING: {}",
                fence.status.as_str(),
                single_line(&fence.detail)
            );
        }
    }
    if let Some(ho) = &out_data.handoff {
        let patch_tag = if ho.wip_patch_applied {
            "wip_patch=applied"
        } else if !ho.wip_patch_note.is_empty() {
            "wip_patch=skipped"
        } else {
            "wip_patch=none"
        };
        let _ = writeln!(
            out,
            "  handoff:   {} (picked_up={}, {patch_tag})",
            ho.handoff_message_id, ho.picked_up
        );
    }
    out
}

pub fn render_focus_output(out_data: &FocusOutput) -> String {
    let Some(disp) = &out_data.dispatch else {
        return format!("No dispatch recorded for {}.\n", out_data.task_id);
    };
    let mut out = String::new();
    let via = out_data
        .focus_target
        .as_deref()
        .map(|t| format!(" via {t}"))
        .unwrap_or_default();
    let _ = writeln!(out, "Focused {}{via}", out_data.task_id);
    let _ = writeln!(out, "  workspace: {}", disp.workspace_id);
    let _ = writeln!(out, "  pane:      {}", disp.pane_id);
    if !disp.worktree_path.is_empty() {
        let _ = writeln!(out, "  worktree:  {}", disp.worktree_path);
    }
    if !disp.branch.is_empty() {
        let _ = writeln!(out, "  branch:    {}", disp.branch);
    }
    out
}

fn render_evidence_and_verification_section(out: &mut String, data: &PrimeData) {
    let ptrs = &data.evidence_pointers;
    let total_ptrs =
        ptrs.pr_urls.len() + ptrs.run_urls.len() + ptrs.ran_lines.len() + ptrs.artifact_ids.len();
    let _ = writeln!(out, "\n## Evidence pointers ({total_ptrs})");
    if total_ptrs == 0 {
        let _ = writeln!(out, "(none recorded yet)");
    } else {
        for url in &ptrs.pr_urls {
            let _ = writeln!(out, "- PR:  {url}");
        }
        for url in &ptrs.run_urls {
            let _ = writeln!(out, "- RUN: {url}");
        }
        for ran in &ptrs.ran_lines {
            let _ = writeln!(out, "- {ran}");
        }
        for art_id in &ptrs.artifact_ids {
            if let Some(art) = data
                .recent_gate_artifacts
                .iter()
                .find(|a| a.artifact_id == *art_id)
            {
                let _ = writeln!(
                    out,
                    "- RECEIPT: {} ({}, exit={}, cmd={})",
                    art.artifact_id,
                    if art.passed { "pass" } else { "fail" },
                    art.exit_code,
                    single_line(&art.command)
                );
            } else {
                let _ = writeln!(out, "- RECEIPT: {art_id}");
            }
        }
    }

    if let Some(v) = &data.close_verdict {
        let _ = writeln!(
            out,
            "\nClose verdict: {} ({}, by {}, {})",
            v.id,
            close_kind_label(v.kind.as_str()),
            non_empty_or(&v.actor, "unknown"),
            v.verified_at
        );
    } else if let Some(pa) = &data.pending_attestation {
        let _ = writeln!(
            out,
            "\nPending attestation ({}, recorded {}): {} passed, {} blocked",
            pa.event_id,
            pa.recorded_at,
            pa.passed_criteria.len(),
            pa.blocked_criteria.len()
        );
        for b in &pa.blocked_criteria {
            let _ = writeln!(
                out,
                "  ? {} [blocked: {}]",
                single_line(&b.criterion),
                single_line(&b.blocked_by)
            );
        }
    } else if let Some(ev) = &data.latest_evaluation {
        let _ = writeln!(
            out,
            "\nLatest evaluation: {} (by {}, {}, {})",
            evaluation_outcome_label(ev.record.outcome),
            non_empty_or(&ev.actor, "verifier"),
            ev.created_at,
            ev.event_id
        );
    }
}

fn render_bounded_notes_section(out: &mut String, data: &PrimeData) {
    if data.notes_truncated {
        let _ = writeln!(
            out,
            "\n## Recent notes (showing {} of {}; {} older note(s) omitted, limit={}, newest first)",
            data.notes.len(),
            data.total_notes,
            data.notes_omitted,
            data.notes_limit
        );
    } else {
        let _ = writeln!(
            out,
            "\n## Recent notes ({} of {}, newest first)",
            data.notes.len(),
            data.total_notes
        );
    }
    if data.notes.is_empty() {
        let _ = writeln!(out, "(none)");
    } else {
        for note in &data.notes {
            let actor = non_empty_or(&note.actor, "unknown");
            let _ = writeln!(out, "- #{}  {}  {}", note.seq, note.created_at, actor);
            let trimmed = note.body.trim_end();
            let char_count = trimmed.chars().count();
            let body_display = if char_count > MAX_PRIME_NOTE_CHARS {
                let prefix: String = trimmed.chars().take(MAX_PRIME_NOTE_CHARS).collect();
                format!(
                    "{prefix}\n[note body truncated to {MAX_PRIME_NOTE_CHARS} of {char_count} chars]"
                )
            } else {
                trimmed.to_string()
            };
            for line in body_display.lines() {
                let _ = writeln!(out, "    {line}");
            }
        }
    }
}

fn render_prime_review_section(out: &mut String, lp: &ReviewLoop) {
    let round_str = format_round_progress(lp.current_round, lp.max_rounds);
    let _ = writeln!(
        out,
        "\n## Review loop (state={}, round {}, last_head={})",
        lp.state,
        round_str,
        non_empty_or(&lp.last_head_sha, "-")
    );
    if !lp.escalated_why.is_empty() {
        let _ = writeln!(out, "- Escalated: {}", single_line(&lp.escalated_why));
    }
    for r in lp.rounds.iter().rev().take(3) {
        let v = non_empty_or(r.verdict.as_str(), "pending");
        let route = if r.route_result.is_empty() {
            String::new()
        } else {
            format!(" [{}]", r.route_result)
        };
        let _ = writeln!(
            out,
            "- Round {}  head={}  verdict={v}{route}  by={}",
            r.round,
            r.head_sha,
            non_empty_or(&r.verdict_by, "-")
        );
        if !r.summary.trim().is_empty() {
            let _ = writeln!(out, "    summary: {}", single_line(&r.summary));
        }
        if let Some(ref q) = r.question {
            let _ = writeln!(
                out,
                "    question {} [{}]: {}",
                q.id,
                q.effective_state,
                truncate(&single_line(&q.body), 140)
            );
            if !q.answer_body.trim().is_empty() {
                let _ = writeln!(
                    out,
                    "      answer: {}",
                    truncate(&single_line(&q.answer_body), 140)
                );
            } else if q.effective_state == "defaulted" {
                let _ = writeln!(
                    out,
                    "      defaulted: {}",
                    truncate(&single_line(&q.default_action), 140)
                );
            }
        }
    }
}

fn render_prime_siblings_section(out: &mut String, sib: &PrimeSiblingInbox) {
    let _ = writeln!(out, "\n## Sibling inbox & activity (store-and-forward)");
    let _ = writeln!(
        out,
        "Note: sibling messages and broadcasts are store records; your task remains the authority."
    );

    if !sib.active_broadcasts.is_empty() {
        let _ = writeln!(
            out,
            "\n### Active plan broadcasts ({})",
            sib.active_broadcasts.len()
        );
        for bc in &sib.active_broadcasts {
            let _ = writeln!(
                out,
                "- {} [plan {}, by {}, expires {}]: {}",
                bc.id,
                bc.to_task_id,
                non_empty_or(&bc.from_actor, "operator"),
                bc.deadline_at.as_deref().unwrap_or("-"),
                single_line(&bc.body)
            );
        }
    }

    if !sib.open_questions.is_empty() {
        let _ = writeln!(
            out,
            "\n### Open questions for this task ({})",
            sib.open_questions.len()
        );
        for q in &sib.open_questions {
            let from = q
                .from_task_id
                .as_deref()
                .unwrap_or(non_empty_or(&q.from_actor, "sibling"));
            let _ = writeln!(
                out,
                "- {} [{}] from={} due={} (default: {}): {}",
                q.id,
                q.kind,
                from,
                q.deadline_at.as_deref().unwrap_or("-"),
                single_line(&q.default_action),
                single_line(&q.body)
            );
            if let Some(flagging) = q.metadata.get("flagging").and_then(|v| v.as_str()) {
                let _ = writeln!(out, "    about to flag: {}", single_line(flagging));
            }
            let _ = writeln!(
                out,
                "    answer via: `quartermaster-rs msg answer {} \"<answer>\"`",
                q.id
            );
        }
    }

    if !sib.pending_tells.is_empty() {
        let _ = writeln!(out, "\n### Pending messages ({})", sib.pending_tells.len());
        for m in &sib.pending_tells {
            let from = m
                .from_task_id
                .as_deref()
                .unwrap_or(non_empty_or(&m.from_actor, "sibling"));
            let _ = writeln!(
                out,
                "- {} from={} ({}): {}",
                m.id,
                from,
                m.created_at,
                single_line(&m.body)
            );
            let _ = writeln!(out, "    ack via: `quartermaster-rs msg ack {}`", m.id);
        }
    }

    if !sib.question_outcomes.is_empty() {
        let _ = writeln!(
            out,
            "\n### Answered / defaulted questions ({})",
            sib.question_outcomes.len()
        );
        for q in &sib.question_outcomes {
            let lazy = if q.lazily_settled { " (lazy)" } else { "" };
            let _ = writeln!(
                out,
                "- {} [{} -> {}{lazy}] {}: {}",
                q.id,
                q.kind,
                q.effective_state,
                q.to_task_id,
                truncate(&single_line(&q.body), 120)
            );
            if !q.answer_body.trim().is_empty() {
                let _ = writeln!(
                    out,
                    "    answer (by {}): {}",
                    non_empty_or(&q.answered_by, "-"),
                    single_line(&q.answer_body)
                );
            } else if q.effective_state == "defaulted" {
                let _ = writeln!(
                    out,
                    "    default stands: {}",
                    single_line(&q.default_action)
                );
                if !q.late_answer_body.trim().is_empty() {
                    let _ = writeln!(
                        out,
                        "    LATE answer (by {}): {}",
                        non_empty_or(&q.late_answered_by, "-"),
                        single_line(&q.late_answer_body)
                    );
                }
            }
        }
    }

    if !sib.pending_handoffs.is_empty() {
        let _ = writeln!(
            out,
            "\n### Pending partial-work handoffs ({})",
            sib.pending_handoffs.len()
        );
        for h in &sib.pending_handoffs {
            let from = h
                .from_task_id
                .as_deref()
                .unwrap_or(non_empty_or(&h.from_actor, "sibling"));
            let _ = writeln!(
                out,
                "- {} [{}] from={} target={} due={}: {}",
                h.id,
                h.effective_state,
                from,
                h.to_task_id,
                h.deadline_at.as_deref().unwrap_or("-"),
                single_line(&h.body)
            );
            if let Some(p) = h.metadata.get("proven").and_then(|v| v.as_str()) {
                let _ = writeln!(out, "    proven (sender claim, verify): {}", single_line(p));
            }
            if let Some(u) = h.metadata.get("unproven").and_then(|v| v.as_str()) {
                let _ = writeln!(out, "    unproven: {}", single_line(u));
            }
            if let Some(s) = h.metadata.get("stopped_at").and_then(|v| v.as_str()) {
                let _ = writeln!(out, "    stopped at: {}", single_line(s));
            }
            if let Some(br) = h.metadata.get("branch").and_then(|v| v.as_str()) {
                let head = h
                    .metadata
                    .get("head_sha")
                    .and_then(|v| v.as_str())
                    .unwrap_or("-");
                let _ = writeln!(out, "    branch: {br} (head {head})");
            }
            let _ = writeln!(
                out,
                "    claim via: `quartermaster-rs msg pickup {} --task <your-task-id>`",
                h.id
            );
        }
    }

    if !sib.active_file_claims.is_empty() {
        let _ = writeln!(
            out,
            "\n### Active sibling file claims ({})",
            sib.active_file_claims.len()
        );
        for fc in &sib.active_file_claims {
            let _ = writeln!(
                out,
                "- {}  holder={}  lease={} (fencing {}, expires {})  {}",
                fc.path,
                fc.holder_task_id,
                fc.lease_id,
                fc.fencing,
                fc.expires_at,
                single_line(&fc.why)
            );
        }
    }

    if !sib.sibling_activity.is_empty() {
        let _ = writeln!(
            out,
            "\n### Recent sibling activity ({})",
            sib.sibling_activity.len()
        );
        for ev in &sib.sibling_activity {
            let _ = writeln!(
                out,
                "- {}  {}  {} — {}",
                ev.created_at,
                ev.task_id,
                single_line(&ev.summary),
                truncate(&single_line(&ev.task_title), 80)
            );
        }
    }
}

pub struct ReviewDispatchBrief<'a> {
    pub data: &'a PrimeData,
    pub round: i32,
    pub max_rounds: i32,
    pub head_sha: &'a str,
    pub reviewer_actor: &'a str,
    pub reviewer_role: &'a str,
    pub role_instructions: Option<&'a str>,
    pub workdir: &'a str,
    pub branch: &'a str,
}

pub fn render_review_dispatch_brief(b: ReviewDispatchBrief<'_>) -> String {
    let round_str = format_round_progress(b.round, b.max_rounds);
    let mut out = String::new();
    let _ = writeln!(
        out,
        "You are a FRESH independent reviewer for task {}: {}",
        b.data.id,
        single_line(&b.data.title)
    );
    let _ = writeln!(
        out,
        "Review round {round_str} at head {}. Reviewer actor: {} (role: {}).",
        b.head_sha, b.reviewer_actor, b.reviewer_role
    );
    if !b.branch.is_empty() {
        let _ = writeln!(
            out,
            "Working directory (read-only inspection): {} (branch {}).",
            b.workdir, b.branch
        );
    } else {
        let _ = writeln!(out, "Working directory: {}.", b.workdir);
    }
    let _ = writeln!(
        out,
        "{QM_WORKER_TASK_ENV}={} and QUARTERMASTER_ACTOR={} are set in this pane's environment.",
        b.data.id, b.reviewer_actor
    );
    if let Some(instr) = b.role_instructions.filter(|s| !s.trim().is_empty()) {
        let _ = writeln!(
            out,
            "\n## Role instructions ({})\n{}",
            b.reviewer_role,
            instr.trim_end()
        );
    }
    let _ = writeln!(out, "\n## Review loop rules");
    let _ = writeln!(
        out,
        "- Produce an evidence-backed evaluation using the 1:1 evaluation skeleton below (never self-report; never modify code or create branches)."
    );
    let _ = writeln!(
        out,
        "- Something looks deliberate? Ask the worker at most ONCE before flagging: `quartermaster-rs review ask {} \"<question>\" --flagging \"<finding>\" --actor {}`.",
        b.data.id, b.reviewer_actor
    );
    let _ = writeln!(
        out,
        "- Submit your filled evaluation JSON via `quartermaster-rs review verdict {} --eval <file|-> --head {} --actor {}` (which runs Phase 3's exact `close --eval` path).",
        b.data.id, b.head_sha, b.reviewer_actor
    );
    let _ = writeln!(
        out,
        "- Attestation is operator-only: mark any unobservable criterion `\"blocked\"` with `blocked_by` — it will route to the operator in `catchup`, never to the worker. Never call `close --attest`.\n"
    );
    out.push_str(&render_verify_prime(b.data));
    out
}

pub fn render_review_start_output(out_data: &ReviewStartOutput) -> String {
    let mut out = String::new();
    match out_data.outcome {
        ReviewStartOutcome::WorkerRunning => {
            let _ = writeln!(
                out,
                "Observed live worker on {} — review NOT started (no intervention taken).",
                out_data.task_id
            );
            if let Some(ref w) = out_data.live_worker {
                let _ = writeln!(
                    out,
                    "  worker:    {} ({}, status={})",
                    w.name,
                    non_empty_or(&w.agent_kind, "unknown"),
                    non_empty_or(&w.status, "running")
                );
                let _ = writeln!(out, "  workspace: {}", w.workspace_id);
                let _ = writeln!(out, "  pane:      {}", w.pane_id);
                if let Some(ref cwd) = w.cwd {
                    let _ = writeln!(out, "  cwd:       {cwd}");
                }
            }
            if let Some(ref claimed) = out_data.claimed_by {
                let _ = writeln!(out, "  claimed:   {claimed}");
            }
        }
        ReviewStartOutcome::ReviewerAlreadyRunning => {
            let focus_note = if out_data.focused { " (focused)" } else { "" };
            let _ = writeln!(
                out,
                "Fresh reviewer is already running for {} (round {}){focus_note}",
                out_data.task_id,
                out_data.round.unwrap_or(1)
            );
            if let Some(ref r) = out_data.live_reviewer {
                let _ = writeln!(
                    out,
                    "  reviewer:  {} ({}, status={})",
                    r.name,
                    non_empty_or(&r.agent_kind, "unknown"),
                    non_empty_or(&r.status, "running")
                );
                let _ = writeln!(out, "  workspace: {}", r.workspace_id);
                let _ = writeln!(out, "  pane:      {}", r.pane_id);
            }
        }
        ReviewStartOutcome::AlreadyPassed => {
            let _ = writeln!(
                out,
                "Task {} already passed review at head {} (round {}).",
                out_data.task_id,
                out_data.head_sha.as_deref().unwrap_or("-"),
                out_data.round.unwrap_or(1)
            );
        }
        ReviewStartOutcome::Dispatched => {
            let _ = writeln!(
                out,
                "Started fresh review round {} for {} (head {}, reviewer={})",
                out_data.round.unwrap_or(1),
                out_data.task_id,
                out_data.head_sha.as_deref().unwrap_or("-"),
                out_data.reviewer_actor.as_deref().unwrap_or("-")
            );
            if let Some(ref agent) = out_data.agent_name {
                let _ = writeln!(
                    out,
                    "  session:   {} ({})",
                    agent,
                    out_data.agent_kind.as_deref().unwrap_or("-")
                );
            }
            if let Some(ref ws) = out_data.workspace_id {
                let _ = writeln!(out, "  workspace: {ws}");
            }
            if let Some(ref pane) = out_data.pane_id {
                let _ = writeln!(out, "  pane:      {pane}");
            }
            if let Some(ref wd) = out_data.workdir {
                let ro = if out_data.readonly_worktree {
                    " (detached read-only)"
                } else {
                    ""
                };
                let _ = writeln!(out, "  workdir:   {wd}{ro}");
            }
            if let Some(ref ev) = out_data.dispatch_event_id {
                let _ = writeln!(out, "  event:     {ev}");
            }
            if !out_data.retries.is_empty() {
                let _ = writeln!(
                    out,
                    "  retries:   {} ({})",
                    out_data.retries.count,
                    out_data.retries.format_breakdown()
                );
            }
        }
        ReviewStartOutcome::Recorded => {
            let _ = writeln!(
                out,
                "Recorded pending review round {} for {} (head {}, reviewer={}; --no-dispatch)",
                out_data.round.unwrap_or(1),
                out_data.task_id,
                out_data.head_sha.as_deref().unwrap_or("-"),
                out_data.reviewer_actor.as_deref().unwrap_or("-")
            );
        }
        ReviewStartOutcome::GateFailed => {
            let _ = writeln!(
                out,
                "Pre-review deterministic conformance gate(s) FAILED for {} at head {} (LLM reviewer NOT dispatched):",
                out_data.task_id,
                out_data.head_sha.as_deref().unwrap_or("-")
            );
            if let Some(ref gates) = out_data.gate_results {
                for g in &gates.failed_gates {
                    let _ = writeln!(out, "  - {g}");
                }
            }
            if let Some(ref msg) = out_data.gate_feedback_message {
                let _ = writeln!(out, "  feedback:  {} (queued for worker)", msg.id);
            }
        }
    }
    out
}

pub fn render_review_ask_output(out_data: &ReviewAskOutput) -> String {
    let m = &out_data.ask.message;
    let mut out = format!(
        "Recorded review question {} on {} (round {}, head {}, due {}, default: {})\n",
        m.id,
        m.to_task_id,
        out_data.ask.round,
        out_data.ask.head_sha,
        m.deadline_at.as_deref().unwrap_or("-"),
        single_line(&m.default_action)
    );
    append_doorbell_line(&mut out, &out_data.doorbell);
    out
}

pub fn render_review_verdict_output(out_data: &ReviewVerdictOutput) -> String {
    let mut out = render_close_result(&out_data.verdict.close);
    if let Some(ref r) = out_data.verdict.round {
        let _ = writeln!(
            out,
            "Review round {}: verdict={} route={}",
            r.round,
            non_empty_or(r.verdict.as_str(), "-"),
            non_empty_or(&r.route_result, "-")
        );
    }
    if let Some(ref q) = out_data.verdict.question {
        let _ = writeln!(
            out,
            "  round question {} [{}]: {}",
            q.id,
            q.effective_state,
            truncate(&single_line(&q.body), 120)
        );
    }
    if out_data.verdict.routed_to_operator {
        let _ = writeln!(
            out,
            "  routed to OPERATOR for attestation (surfaces in `catchup`; never sent to worker or auto-attested)"
        );
    } else if let Some(ref fb) = out_data.verdict.feedback_message {
        let _ = writeln!(out, "  feedback message recorded: {}", fb.id);
        append_doorbell_line(&mut out, &out_data.doorbell);
    }
    if let Some(ref cleanup) = out_data.cleanup {
        out.push_str(&render_post_close_cleanup(cleanup));
    }
    out
}

pub fn render_review_loop_detail(task_id: &str, lp: Option<&ReviewLoop>) -> String {
    let Some(lp) = lp else {
        return format!("No review loop recorded for {task_id}.\n");
    };
    let round_str = format_round_progress(lp.current_round, lp.max_rounds);
    let mut out = String::new();
    let _ = writeln!(
        out,
        "{}  state={}  round={}  role={}",
        lp.task_id,
        non_empty_or(lp.state.as_str(), "-"),
        round_str,
        non_empty_or(&lp.reviewer_role, "-")
    );
    if !lp.last_head_sha.is_empty() {
        let _ = writeln!(out, "Last head:   {}", lp.last_head_sha);
    }
    if !lp.passed_head_sha.is_empty() {
        let _ = writeln!(out, "Passed head: {}", lp.passed_head_sha);
    }
    if !lp.escalated_why.is_empty() {
        let _ = writeln!(
            out,
            "Escalated:   {} ({})",
            single_line(&lp.escalated_why),
            lp.escalated_at.as_deref().unwrap_or("-")
        );
    }
    let _ = writeln!(out, "\nRounds ({}):", lp.rounds.len());
    for r in &lp.rounds {
        let _ = writeln!(
            out,
            "  #{}  head={}  verdict={}  route={}  by={}  requested={}",
            r.round,
            r.head_sha,
            non_empty_or(r.verdict.as_str(), "pending"),
            non_empty_or(&r.route_result, "-"),
            non_empty_or(&r.verdict_by, "-"),
            r.requested_at
        );
        if !r.summary.trim().is_empty() {
            let _ = writeln!(out, "      summary: {}", single_line(&r.summary));
        }
        for f in &r.findings {
            let _ = writeln!(out, "      finding: {}", f.format_line());
        }
        if let Some(ref q) = r.question {
            let _ = writeln!(
                out,
                "      question {} [{}]: {}",
                q.id,
                q.effective_state,
                single_line(&q.body)
            );
            if let Some(fl) = q.metadata.get("flagging").and_then(|v| v.as_str()) {
                let _ = writeln!(out, "        flagging: {}", single_line(fl));
            }
            if !q.answer_body.trim().is_empty() {
                let _ = writeln!(
                    out,
                    "        answer (by {}): {}",
                    non_empty_or(&q.answered_by, "-"),
                    single_line(&q.answer_body)
                );
            } else if q.effective_state == "defaulted" {
                let _ = writeln!(out, "        defaulted: {}", single_line(&q.default_action));
                if !q.late_answer_body.trim().is_empty() {
                    let _ = writeln!(
                        out,
                        "        LATE answer (by {}): {}",
                        non_empty_or(&q.late_answered_by, "-"),
                        single_line(&q.late_answer_body)
                    );
                }
            }
        }
    }
    out
}

pub fn render_review_loop_summaries(loops: &[ReviewLoopSummary]) -> String {
    if loops.is_empty() {
        return "No review loops found.\n".to_string();
    }
    let id_w = loops
        .iter()
        .map(|l| l.task_id.len())
        .max()
        .unwrap_or(4)
        .max("TASK".len());
    let state_w = loops
        .iter()
        .map(|l| l.state.as_str().len())
        .max()
        .unwrap_or(5)
        .max("STATE".len());
    let mut out = String::new();
    let _ = writeln!(
        out,
        "{:<id_w$}  {:<state_w$}  ROUND  HEAD          TITLE",
        "TASK", "STATE"
    );
    for l in loops {
        let round_str = format_round_progress(l.current_round, l.max_rounds);
        let head = if l.last_head_sha.len() >= 12 {
            &l.last_head_sha[..12]
        } else {
            non_empty_or(&l.last_head_sha, "-")
        };
        let suffix = if l.awaiting_attestation {
            " [awaiting operator attestation]"
        } else {
            ""
        };
        let _ = writeln!(
            out,
            "{:<id_w$}  {:<state_w$}  {:<5}  {:<12}  {}{suffix}",
            l.task_id,
            non_empty_or(l.state.as_str(), "-"),
            round_str,
            head,
            single_line(&l.task_title)
        );
    }
    out
}

pub fn render_message_output(out_data: &MessageOutput) -> String {
    let mut out = render_message_detail(&out_data.message);
    append_doorbell_line(&mut out, &out_data.doorbell);
    out
}

pub fn render_message_detail(m: &Message) -> String {
    let mut out = String::new();
    let lazy = if m.lazily_settled { " (lazy)" } else { "" };
    let urgent = if m.urgent { " [URGENT]" } else { "" };
    let _ = writeln!(
        out,
        "{}  [{}]{urgent}  state={}{lazy}",
        m.id, m.kind, m.effective_state
    );
    let from = match (&m.from_task_id, m.from_actor.trim()) {
        (Some(t), "") => t.clone(),
        (Some(t), a) => format!("{t} ({a})"),
        (None, "") => "-".to_string(),
        (None, a) => a.to_string(),
    };
    let _ = writeln!(out, "From:     {from}");
    let _ = writeln!(out, "To:       {}", m.to_task_id);
    let _ = writeln!(out, "Created:  {}", m.created_at);
    if let Some(ref dl) = m.deadline_at {
        let _ = writeln!(out, "Deadline: {dl}");
    }
    if !m.default_action.is_empty() {
        let _ = writeln!(out, "Default:  {}", single_line(&m.default_action));
    }
    if m.kind == MSG_KIND_REVIEW_QUESTION {
        if let Some(fl) = m.metadata.get("flagging").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "Flagging: {}", single_line(fl));
        }
    }
    if m.kind == MSG_KIND_INTERFACE_PROPOSAL {
        if let Some(loc) = m.metadata.get("location").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "At:       {}", single_line(loc));
        }
    }
    if m.kind == MSG_KIND_FILE_CLAIM {
        if let Some(path) = m.metadata.get("path").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "Path:     {path}");
        }
        if !m.lease_id.is_empty() {
            let _ = writeln!(out, "Lease:    {} ({})", m.lease_id, m.lease_resource);
        }
    }
    if m.kind == MSG_KIND_HANDOFF {
        if let Some(p) = m.metadata.get("proven").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "Proven:   {}", single_line(p));
        }
        if let Some(u) = m.metadata.get("unproven").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "Unproven: {}", single_line(u));
        }
        if let Some(s) = m.metadata.get("stopped_at").and_then(|v| v.as_str()) {
            let _ = writeln!(out, "Stopped:  {}", single_line(s));
        }
        if let Some(cp) = qm_store::HandoffCheckpoint::from_message(m) {
            if let Some(ref br) = cp.branch {
                let _ = writeln!(out, "Branch:   {br}");
            }
            if let Some(ref sha) = cp.head_sha {
                let _ = writeln!(out, "Head SHA: {sha}");
            }
            if let Some(ref wt) = cp.worktree_path {
                let _ = writeln!(out, "Worktree: {wt}");
            }
            if !cp.failing_tests.is_empty() {
                let _ = writeln!(out, "Failing:  {}", cp.failing_tests.join(", "));
            }
            if !cp.receipt_ids.is_empty() {
                let _ = writeln!(out, "Receipts: {}", cp.receipt_ids.join(", "));
            }
            if !cp.untracked_files.is_empty() {
                let _ = writeln!(out, "Untracked: {}", cp.untracked_files.join(", "));
            }
            if let Some(ref sha) = cp.wip_patch_sha256 {
                let trunc = if cp.wip_patch_truncated {
                    " (truncated)"
                } else {
                    ""
                };
                let _ = writeln!(out, "WIP Patch: sha256={sha}{trunc}");
            }
            if let Some(ref ds) = cp.diffstat {
                let _ = writeln!(out, "Diffstat:\n{}", ds.trim_end());
            }
        }
        if let Some(ref by_t) = m.picked_up_by_task {
            let _ = writeln!(
                out,
                "PickedUp: {by_t} (by {}, {})",
                non_empty_or(&m.picked_up_by_actor, "-"),
                m.picked_up_at.as_deref().unwrap_or("-")
            );
        }
    }
    let _ = writeln!(out, "\nBody:\n{}", m.body.trim_end());
    if !m.answer_body.is_empty() {
        let _ = writeln!(
            out,
            "\nAnswer (by {}, {}):\n{}",
            non_empty_or(&m.answered_by, "-"),
            m.answered_at.as_deref().unwrap_or("-"),
            m.answer_body.trim_end()
        );
    }
    if !m.late_answer_body.is_empty() {
        let _ = writeln!(
            out,
            "\nLATE Answer (by {}, {}):\n{}",
            non_empty_or(&m.late_answered_by, "-"),
            m.late_answered_at.as_deref().unwrap_or("-"),
            m.late_answer_body.trim_end()
        );
    }
    if m.kind == MSG_KIND_QUESTION
        || m.kind == MSG_KIND_REVIEW_QUESTION
        || m.kind == MSG_KIND_INTERFACE_PROPOSAL
    {
        if m.effective_state == "open" {
            let _ = writeln!(
                out,
                "\nReply via: `quartermaster-rs msg answer {} \"<answer>\"`",
                m.id
            );
        }
    } else if m.kind == MSG_KIND_BROADCAST && m.effective_state == "open" {
        let _ = writeln!(
            out,
            "\nWithdraw via: `quartermaster-rs msg withdraw {}`",
            m.id
        );
    }
    out
}

pub fn render_messages_list(messages: &[Message]) -> String {
    if messages.is_empty() {
        return "No messages found.\n".to_string();
    }
    let mut out = String::new();
    for m in messages {
        let from = m
            .from_task_id
            .as_deref()
            .unwrap_or(non_empty_or(&m.from_actor, "-"));
        let urgent = if m.urgent { "[URGENT] " } else { "" };
        let _ = writeln!(
            out,
            "{}  {:<18}  {:<12}  {} -> {}  {urgent}{}",
            m.id,
            m.kind,
            m.effective_state,
            from,
            m.to_task_id,
            truncate(&single_line(&m.body), 90)
        );
    }
    out
}

pub fn render_steer_drain_result(res: &qm_store::SteerDrainResult) -> String {
    if res.items.is_empty() {
        return format!("No undelivered mid-turn messages for {}.\n", res.task_id);
    }
    format!("{}\n", qm_store::render_steer_context(&res.items))
}

pub fn render_file_claim_result(res: &FileClaimResult, released: bool) -> String {
    if released {
        format!(
            "Released file claim {} on {} (lease {}, resource {})\n",
            res.message.id, res.path, res.lease.lease.lease_id, res.lease.lease.resource
        )
    } else {
        format!(
            "Claimed file {} for {} ({}, lease {}, fencing {}, expires {})\n",
            res.path,
            res.lease.lease.holder_task_id,
            res.message.id,
            res.lease.lease.lease_id,
            res.lease.lease.fencing,
            res.lease.lease.expires_at
        )
    }
}

pub fn render_settle_report(report: &SettleMessagesReport) -> String {
    format!(
        "Settled {} overdue message(s): {} defaulted, {} expired\n",
        report.total(),
        report.defaulted_ids.len(),
        report.expired_ids.len()
    )
}

fn append_doorbell_line(out: &mut String, db: &DoorbellOutcome) {
    if db.rung {
        let _ = writeln!(
            out,
            "Doorbell: rung {} (one-line pointer; payload stays in store)",
            db.target.as_deref().unwrap_or("-")
        );
    } else if db.attempted {
        let _ = writeln!(
            out,
            "Doorbell: not rung ({})",
            db.skipped_reason.as_deref().unwrap_or("skipped")
        );
    }
}

pub fn render_post_close_cleanup(report: &TaskCleanupReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Cleanup ({}{}):",
        report.outcome.as_str(),
        if report.noop { ", no-op" } else { "" }
    );
    append_cleanup_details(&mut out, report, "  ");
    out
}

pub fn render_cleanup_report(report: &TaskCleanupReport) -> String {
    let mut out = String::new();
    let mode = if report.dry_run { " [dry-run]" } else { "" };
    let noop = if report.noop { " (no-op)" } else { "" };
    let _ = writeln!(
        out,
        "Cleanup {}: {}{noop}{mode}",
        report.task_id,
        report.outcome.as_str()
    );
    if report.outcome == CleanupOverallOutcome::NoDispatch {
        let _ = writeln!(out, "  no recorded dispatch for this task.");
        return out;
    }
    append_cleanup_details(&mut out, report, "  ");
    out
}

pub fn render_cleanup_sweep_report(sweep: &CleanupSweepReport) -> String {
    let mut out = String::new();
    if sweep.skipped_locked {
        let _ = writeln!(
            out,
            "Cleanup sweep skipped: another cleanup --sweep currently holds the sweep lock."
        );
        return out;
    }
    let mode = if sweep.dry_run { " (dry-run)" } else { "" };
    let _ = writeln!(
        out,
        "Cleanup sweep{mode}: scanned={} closed dispatched task(s), candidates={}, already_clean={}",
        sweep.scanned_closed_tasks, sweep.candidates, sweep.already_clean
    );
    if !sweep.dry_run {
        let _ = writeln!(
            out,
            "  cleaned={}, preserved={}, skipped_live_worker={}, failed={}",
            sweep.cleaned, sweep.preserved, sweep.skipped_live_worker, sweep.failed
        );
    } else if sweep.candidates > 0 {
        let _ = writeln!(
            out,
            "  preview: preserved={}, skipped_live_worker={}, failed={}",
            sweep.preserved, sweep.skipped_live_worker, sweep.failed
        );
    }
    if sweep.tasks.is_empty() {
        let _ = writeln!(out, "No closed tasks with live dispatch machinery found.");
        return out;
    }
    let _ = writeln!(out);
    for task in &sweep.tasks {
        let title = task
            .task_title
            .as_deref()
            .map(|t| format!("  {}", single_line(t)))
            .unwrap_or_default();
        let _ = writeln!(out, "{}  [{}]{title}", task.task_id, task.outcome.as_str());
        append_cleanup_details(&mut out, task, "  ");
    }
    out
}

fn append_cleanup_details(out: &mut String, report: &TaskCleanupReport, indent: &str) {
    if let Some(ref disp_id) = report.dispatch_event_id {
        let _ = writeln!(
            out,
            "{indent}dispatch: {disp_id} ({} recorded dispatch(es))",
            report.dispatches_evaluated
        );
    }
    for h in &report.herdr {
        let target = match (&h.workspace_id, &h.pane_id) {
            (Some(ws), Some(p)) if !ws.is_empty() && !p.is_empty() => format!("ws={ws} pane={p}"),
            (Some(ws), _) if !ws.is_empty() => format!("ws={ws}"),
            (_, Some(p)) if !p.is_empty() => format!("pane={p}"),
            _ => "-".to_string(),
        };
        let reason = if h.reason.trim().is_empty() {
            String::new()
        } else {
            format!(" — {}", single_line(&h.reason))
        };
        let _ = writeln!(
            out,
            "{indent}herdr:    {} ({target}){reason}",
            h.action.as_str()
        );
    }
    let wt_path = report
        .worktree
        .path
        .as_deref()
        .map(|p| format!(" ({p})"))
        .unwrap_or_default();
    let wt_reason = if report.worktree.reason.trim().is_empty() {
        String::new()
    } else {
        format!(" — {}", single_line(&report.worktree.reason))
    };
    let _ = writeln!(
        out,
        "{indent}worktree: {}{wt_path}{wt_reason}",
        report.worktree.action.as_str()
    );

    let br_label = if !report.branch.deleted_branches.is_empty() {
        format!(" ({})", report.branch.deleted_branches.join(", "))
    } else if !report.branch.preserved_branches.is_empty() {
        format!(" ({})", report.branch.preserved_branches.join(", "))
    } else if let Some(ref b) = report.branch.branch {
        format!(" ({b})")
    } else {
        String::new()
    };
    let br_reason = if report.branch.reason.trim().is_empty() {
        String::new()
    } else {
        format!(" — {}", single_line(&report.branch.reason))
    };
    let _ = writeln!(
        out,
        "{indent}branch:   {}{br_label}{br_reason}",
        report.branch.action.as_str()
    );
    if let Some(ref ev) = report.event_id {
        let note_part = report
            .note_seq
            .map(|n| format!(", note #{n}"))
            .unwrap_or_default();
        let _ = writeln!(out, "{indent}recorded: {ev}{note_part}");
    } else if report.record_suppressed {
        let _ = writeln!(out, "{indent}recorded: unchanged (suppressed duplicate)");
    }
    for warn in &report.warnings {
        let _ = writeln!(out, "{indent}warning:  {}", single_line(warn));
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use qm_store::{
        CleanupEventSummary, CriteriaSet, EvidenceArtifact, EvidenceArtifactKind, EvidencePointers,
        TaskClaim, TaskKind, TaskStatus,
    };

    fn sample_prime_data() -> PrimeData {
        PrimeData {
            id: "t-bud001".to_string(),
            title: "Progressive prime test".to_string(),
            status: TaskStatus::InProgress,
            priority: 2,
            issue_type: "task".to_string(),
            task_kind: TaskKind::Task,
            repo: Some("herdr-quartermaster".to_string()),
            description: "Implement token-budgeted progressive prime.".to_string(),
            design: String::new(),
            labels: vec!["personal".to_string()],
            hold: None,
            hold_active: false,
            claim: TaskClaim {
                claimed_by: "claude".to_string(),
                fencing: 1,
                claimed_at: Some("2026-12-25T10:00:00Z".to_string()),
                expires_at: None,
            },
            claim_expired: false,
            parent: None,
            children: Vec::new(),
            total_children: 0,
            children_truncated: false,
            dependencies: Vec::new(),
            criteria: CriteriaSet {
                criteria: vec!["Token budget respected".to_string()],
                derived: false,
            },
            criteria_digest: "a".repeat(64),
            evidence_pointers: EvidencePointers::default(),
            context_digest: "b".repeat(64),
            notes: vec![
                TaskNote {
                    id: 3,
                    seq: 3,
                    actor: "claude".to_string(),
                    body: "DISPATCH: legacy operational note should be hidden".to_string(),
                    created_at: "2026-12-25T10:05:00Z".to_string(),
                },
                TaskNote {
                    id: 2,
                    seq: 2,
                    actor: "claude".to_string(),
                    body: format!("Engineering note #2: {}", "x".repeat(1500)),
                    created_at: "2026-12-25T10:04:00Z".to_string(),
                },
                TaskNote {
                    id: 1,
                    seq: 1,
                    actor: "claude".to_string(),
                    body: format!("Older engineering note #1: {}", "y".repeat(1000)),
                    created_at: "2026-12-25T10:03:00Z".to_string(),
                },
            ],
            total_notes: 3,
            notes_limit: 20,
            notes_truncated: false,
            notes_omitted: 0,
            latest_dispatch: None,
            latest_dispatch_failure: None,
            latest_cleanup: Some(CleanupEventSummary {
                event_id: "evt-0123456789ab".to_string(),
                cleaned_at: "2026-12-25T10:06:00Z".to_string(),
                actor: "cleanup".to_string(),
                dispatch_event_id: None,
                outcome: CleanupOverallOutcome::Preserved,
                fingerprint: None,
            }),
            active_schedule_alert: None,
            latest_submission: Some(TaskSubmission {
                submission_id: "sub-0123456789ab".to_string(),
                task_id: "t-bud001".to_string(),
                submitted_by: "claude".to_string(),
                head_sha: "c".repeat(40),
                summary: "All tests pass".to_string(),
                criteria_digest: "a".repeat(64),
                context_digest: "b".repeat(64),
                claim_fencing: 1,
                event_id: "evt-abcdef012345".to_string(),
                submitted_at: "2026-12-25T10:07:00Z".to_string(),
            }),
            recent_gate_artifacts: vec![EvidenceArtifact {
                artifact_id: "art-0123456789ab".to_string(),
                task_id: "t-bud001".to_string(),
                kind: EvidenceArtifactKind::ReviewGate,
                gate_name: "cargo-test".to_string(),
                head_sha: "c".repeat(40),
                command: "cargo test".to_string(),
                argv: vec!["sh".to_string(), "-c".to_string(), "cargo test".to_string()],
                exit_code: 0,
                passed: true,
                stdout_sha256: "d".repeat(64),
                stderr_sha256: "e".repeat(64),
                output_snippet: "ok".to_string(),
                duration_ms: 120,
                actor: "review-gate".to_string(),
                review_round: Some(1),
                cwd: String::new(),
                receipt_sha256: String::new(),
                event_id: "evt-111122223333".to_string(),
                recorded_at: "2026-12-25T10:08:00Z".to_string(),
            }],
            git_state: Some(GitWorktreeState {
                worktree_path: "/data/worktrees/demo/t-bud001".to_string(),
                branch: Some("feat/progressive-prime".to_string()),
                head_sha: "c".repeat(40),
                head_short: "cccccccccc".to_string(),
                base_ref: Some("origin/main".to_string()),
                ahead: 2,
                behind: 0,
                staged: 0,
                unstaged: 1,
                untracked: 0,
                dirty_files: vec![" M src/lib.rs".to_string()],
                recent_commits: vec!["cccccccccc Add progressive prime".to_string()],
            }),
            close_verdict: None,
            latest_evaluation: None,
            pending_attestation: None,
            review_loop: None,
            siblings: PrimeSiblingInbox::default(),
            worker: WorkerIdentity::from_env_value(Some("t-bud001"), Some("t-bud001")),
            created_at: "2026-12-25T10:00:00Z".to_string(),
            updated_at: "2026-12-25T10:08:00Z".to_string(),
        }
    }

    #[test]
    fn progressive_prime_renders_git_header_operational_status_and_enforces_budget() {
        let data = sample_prime_data();

        // Standard budget: renders L0 git header + operational status + soft-capped note #2,
        // hides legacy operational note #3.
        let full = render_prime_with_budget(&data, 16_000);
        assert!(full.contains("## Operational status"));
        assert!(full.contains("Submission: sub-0123456789ab"));
        assert!(full.contains("Pre-review gates: 1/1 passed"));
        assert!(full.contains("## Git worktree state"));
        assert!(full.contains("branch feat/progressive-prime @ cccccccccc"));
        assert!(full.contains("2 ahead / 0 behind origin/main"));
        assert!(full.contains(" M src/lib.rs"));
        assert!(full.contains("cccccccccc Add progressive prime"));
        assert!(!full.contains("DISPATCH: legacy operational note should be hidden"));
        assert!(full.contains("1 legacy operational note(s) hidden"));
        assert!(full.contains("quartermaster-rs notes t-bud001 --seq 2"));
        assert!(full.contains("quartermaster-rs submit t-bud001"));

        // Tight budget: keeps L0 headers & criteria, omits bulky L1 notes with L2 pointer.
        let tight = render_prime_with_budget(&data, 2_400);
        assert!(tight.contains("## Operational status"));
        assert!(tight.contains("## Git worktree state"));
        assert!(tight.contains("## Acceptance criteria"));
        assert!(tight.contains("quartermaster-rs notes t-bud001"));
        assert!(tight.len() < full.len());
    }

    #[test]
    fn render_close_result_reports_unblocked_tasks_and_open_children() {
        let res = CloseResult {
            task_id: "t-done01".to_string(),
            closed: true,
            outcome: CloseOutcome::Operator,
            status: TaskStatus::Closed,
            verdict: None,
            evaluation: None,
            pending_attestation: None,
            event_id: Some("evt-0123456789ab".to_string()),
            note_seq: None,
            unblocked_task_ids: vec!["t-abc123".to_string(), "t-def456".to_string()],
            open_child_ids: vec!["t-ch0001".to_string()],
        };
        let rendered = render_close_result(&res);
        assert!(rendered.contains("Unblocked 2 tasks: t-abc123, t-def456"));
        assert!(rendered.contains("Warning: 1 open child still active under t-done01: t-ch0001"));
    }

    #[test]
    fn render_tasks_shows_dag_critical_path_hints_and_render_decision_formats_resolved() {
        let task = TaskSummary {
            id: "t-blk001".to_string(),
            title: "Unblock critical path".to_string(),
            status: TaskStatus::Open,
            priority: 3,
            repo: Some("demo".to_string()),
            parent_id: None,
            claimed_by: String::new(),
            claim_fencing: 0,
            held: false,
            hold_until: None,
            created_at: "2026-12-25T10:00:00Z".to_string(),
            updated_at: "2026-12-25T10:00:00Z".to_string(),
            closed_at: None,
            close_verdict_kind: None,
            effective_priority: Some(0),
            critical_path_depth: Some(4),
            unblocks_count: Some(2),
        };
        let tasks_out = render_tasks(&[task]);
        assert!(tasks_out.contains("[eff=P0, cp=4, unblocks=2]"));

        let dec = qm_store::Decision {
            id: "dec-0123456789ab".to_string(),
            kind: "decide".to_string(),
            task_id: Some("t-blk001".to_string()),
            task_status: Some(TaskStatus::Open),
            subject: "Schema choice".to_string(),
            class: 1,
            state: qm_store::DecisionState::Answered,
            question: "Proceed?".to_string(),
            answer: "Yes, proceed".to_string(),
            answered_by: "tj".to_string(),
            via: "cli".to_string(),
            opened_at: "2026-12-25T10:00:00Z".to_string(),
            resolved_at: Some("2026-12-25T10:05:00Z".to_string()),
            deadline_fired_at: None,
            deadline_outcome: String::new(),
            deadline_canceled_at: None,
            deadline_canceled_by: String::new(),
        };
        let dec_out = render_decision(&dec);
        assert!(dec_out.contains("dec-0123456789ab"));
        assert!(dec_out.contains("state=answered"));
        assert!(dec_out.contains("Yes, proceed"));
        assert!(dec_out.contains("tj via cli"));
    }
}
