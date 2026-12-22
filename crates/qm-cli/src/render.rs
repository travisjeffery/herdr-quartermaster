use std::fmt::Write as _;

use qm_store::{
    CatchupData, CloseOutcome, CloseResult, ConfigCheck, CriterionStatus, EvaluationOutcome, Event,
    ImportReport, Lease, LeaseResult, ScheduleEntry, SchemaStatus, TableCounts, TaskDetail,
    TaskHold, TaskNote, TaskSummary, TaskVerificationState, LEASE_STATE_HELD,
    VERDICT_KIND_ATTESTED,
};
use serde::Serialize;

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
        let _ = writeln!(
            out,
            "{:<id_w$}  P{:<2}  {:<status_w$}  {:<repo_w$}  {:<claim_w$}  {}",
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

fn format_task_status_col(t: &TaskSummary) -> String {
    if t.held {
        format!("{}[held]", t.status)
    } else {
        t.status.clone()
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
            close_kind_label(&verdict.kind),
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

    if !data.other_open_decisions.is_empty() {
        let _ = writeln!(
            out,
            "\nOther open decisions ({}):",
            data.other_open_decisions_count
        );
        for dec in &data.other_open_decisions {
            let task = dec.task_id.as_deref().unwrap_or("-");
            let status = dec
                .task_status
                .as_deref()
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
            .map(|t| format_close_kind_tag(t.close_verdict_kind.as_deref()).len())
            .max()
            .unwrap_or(3);
        for task in &data.recently_closed {
            let closed = task.closed_at.as_deref().unwrap_or("-");
            let kind_tag = format_close_kind_tag(task.close_verdict_kind.as_deref());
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
        "Counts:     tasks={}, notes={}, labels={}, deps={}, leases={}, events={}, decisions={}, verdicts={}, review_loops={}, schedules={}",
        report.counts.tasks,
        report.counts.notes,
        report.counts.labels,
        report.counts.dependencies,
        report.counts.leases,
        report.counts.events,
        report.counts.decisions,
        report.counts.close_verdicts,
        report.counts.review_loops,
        report.counts.schedule_runs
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
                close_kind_label(&v.kind),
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
