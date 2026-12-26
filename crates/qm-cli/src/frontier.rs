//! Renderers and brief builders for Sprint 5 Frontier capabilities:
//! - T3.1: Cryptographic command receipts (`exec --receipt`, `receipts`)
//! - T3.2: Speculative multi-candidate dispatch (`dispatch --candidates N`, `candidates`)
//! - T3.3: Structured OTel/JSONL task traces (`trace`) & offline replay evals (`eval`)
//! - T3.4: Rich checkpoint/resume handoff briefs (`dispatch --from-handoff <msg-id>`)

use std::fmt::Write as _;

use qm_orchestrator::{
    CandidateEvaluateReport, CandidateGateOutcome, CandidateSelectReport, ExecReceiptOutput,
    MultiCandidateDispatchReport, PreparedWorkdir,
};
use qm_store::{
    verify_evidence_artifact_receipt, CandidateRun, CandidateSlotSpec, EvidenceArtifact,
    HandoffCheckpoint, HandoffResumeStatus, Message, PrimeData, ReplayEvalReport, TaskTrace,
    QM_WORKER_TASK_ENV,
};

use crate::render::{render_prime, render_verify_prime};

// ---------------------------------------------------------------------------
// T3.1: Command receipts & evidence artifacts
// ---------------------------------------------------------------------------

pub fn render_exec_receipt_output(out_data: &ExecReceiptOutput) -> String {
    let mut out = String::new();
    let status = if out_data.passed {
        "PASS"
    } else if out_data.timed_out {
        "TIMEOUT"
    } else {
        "FAIL"
    };
    let _ = writeln!(
        out,
        "[{status}] exit={} ({}ms)  cmd: {}",
        out_data.exit_code, out_data.duration_ms, out_data.command
    );
    if !out_data.head_sha.is_empty() {
        let _ = writeln!(out, "  head:        {}", out_data.head_sha);
    }
    let _ = writeln!(out, "  cwd:         {}", out_data.cwd);
    let _ = writeln!(out, "  stdout_sha:  {}", out_data.stdout_sha256);
    let _ = writeln!(out, "  stderr_sha:  {}", out_data.stderr_sha256);
    if let Some(ref art) = out_data.artifact {
        let _ = writeln!(out, "  receipt_id:  {}", art.artifact_id);
        if !art.receipt_sha256.is_empty() {
            let _ = writeln!(out, "  receipt_sha: {}", art.receipt_sha256);
        }
        let _ = writeln!(
            out,
            "  bind source: set CriterionEvaluation.source = {:?} in `close --eval`",
            art.artifact_id
        );
    }
    out
}

pub fn render_evidence_artifacts_list(task_id: &str, artifacts: &[EvidenceArtifact]) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Evidence artifacts for {task_id} ({}):",
        artifacts.len()
    );
    if artifacts.is_empty() {
        let _ = writeln!(out, "  (none recorded)");
        return out;
    }
    for a in artifacts {
        let status = if a.passed { "pass" } else { "fail" };
        let valid = verify_evidence_artifact_receipt(a).unwrap_or(false);
        let integrity = if valid { "ok" } else { "INVALID" };
        let head_short: String = a.head_sha.chars().take(10).collect();
        let gate_tag = if a.gate_name.is_empty() {
            String::new()
        } else {
            format!(" [{}]", a.gate_name)
        };
        let _ = writeln!(
            out,
            "- {}  [{}]{}  {} exit={}  {}ms  head={}  sig={}  cmd={}",
            a.artifact_id,
            a.kind.as_str(),
            gate_tag,
            status,
            a.exit_code,
            a.duration_ms,
            if head_short.is_empty() {
                "-"
            } else {
                &head_short
            },
            integrity,
            a.command
        );
    }
    out
}

pub fn render_evidence_artifact_detail(a: &EvidenceArtifact) -> String {
    let valid = verify_evidence_artifact_receipt(a).unwrap_or(false);
    let mut out = String::new();
    let _ = writeln!(
        out,
        "{}  [{}]  task={}  status={} (exit={})",
        a.artifact_id,
        a.kind.as_str(),
        a.task_id,
        if a.passed { "pass" } else { "fail" },
        a.exit_code
    );
    let _ = writeln!(out, "Command:     {}", a.command);
    if !a.argv.is_empty() {
        let _ = writeln!(out, "Argv:        {:?}", a.argv);
    }
    if !a.gate_name.is_empty() {
        let _ = writeln!(out, "Gate:        {}", a.gate_name);
    }
    if !a.head_sha.is_empty() {
        let _ = writeln!(out, "Head SHA:    {}", a.head_sha);
    }
    if !a.cwd.is_empty() {
        let _ = writeln!(out, "CWD:         {}", a.cwd);
    }
    let _ = writeln!(out, "Stdout SHA:  {}", a.stdout_sha256);
    let _ = writeln!(out, "Stderr SHA:  {}", a.stderr_sha256);
    if !a.receipt_sha256.is_empty() {
        let _ = writeln!(
            out,
            "Receipt SHA: {} ({})",
            a.receipt_sha256,
            if valid {
                "VERIFIED"
            } else {
                "INTEGRITY MISMATCH"
            }
        );
    }
    let _ = writeln!(out, "Duration:    {}ms", a.duration_ms);
    let _ = writeln!(out, "Actor:       {}", a.actor);
    let _ = writeln!(out, "Recorded:    {}", a.recorded_at);
    if !a.output_snippet.trim().is_empty() {
        let _ = writeln!(out, "\nOutput snippet:\n{}", a.output_snippet.trim_end());
    }
    out
}

// ---------------------------------------------------------------------------
// T3.2: Speculative multi-candidate dispatch & comparative review
// ---------------------------------------------------------------------------

pub fn render_candidate_dispatch_brief(
    data: &PrimeData,
    slot: &CandidateSlotSpec,
    total_candidates: usize,
    worktree_path: &str,
    branch: &str,
    fencing: i64,
) -> String {
    let mut out = String::new();
    let model_note = slot
        .model
        .as_deref()
        .map(|m| format!(" model={m}"))
        .unwrap_or_default();
    let _ = writeln!(
        out,
        "You are speculative candidate {}/{total_candidates} ({}{model_note}) working on task {}: {}",
        slot.index,
        slot.agent_kind,
        data.id,
        data.title.trim()
    );
    let _ = writeln!(
        out,
        "Isolated candidate worktree: {worktree_path} (branch {branch}, claim fencing {fencing})."
    );
    let _ = writeln!(
        out,
        "{QM_WORKER_TASK_ENV}={} is set. Work independently on your own branch; when finished, commit all changes cleanly and run `quartermaster-rs exec --receipt -- <test-cmd>` to record verifiable evidence.",
        data.id
    );
    let _ = writeln!(
        out,
        "All candidates will be filtered by deterministic conformance gates and compared by an independent reviewer; only the winning candidate will be kept.\n"
    );
    out.push_str(&render_prime(data));
    out
}

pub fn render_comparative_review_brief(
    data: &PrimeData,
    run: &CandidateRun,
    passing: &[CandidateGateOutcome],
    prepared: &PreparedWorkdir,
) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "You are the independent COMPARATIVE REVIEWER for multi-candidate run {} on task {}: {}",
        run.run_id,
        data.id,
        data.title.trim()
    );
    let _ = writeln!(
        out,
        "Repository directory: {}. {} candidate(s) passed deterministic conformance gates out of {} launched.",
        prepared.path_str,
        passing.len(),
        run.candidates.len()
    );
    let _ = writeln!(out, "\n## Passing candidates to compare");
    for c in passing {
        let model = c.model.as_deref().unwrap_or("default");
        let short_sha: String = c.head_sha.chars().take(12).collect();
        let _ = writeln!(
            out,
            "\n### Candidate #{} — {} ({} / {})",
            c.candidate_index, c.candidate_id, c.agent_kind, model
        );
        let _ = writeln!(out, "- Branch:   {}", c.branch);
        let _ = writeln!(out, "- Worktree: {}", c.worktree_path);
        let _ = writeln!(
            out,
            "- Head SHA: {}",
            if short_sha.is_empty() {
                "-"
            } else {
                &c.head_sha
            }
        );
        if !c.gate_report.artifacts.is_empty() {
            let ids: Vec<&str> = c
                .gate_report
                .artifacts
                .iter()
                .map(|a| a.artifact_id.as_str())
                .collect();
            let _ = writeln!(out, "- Gate receipts: {}", ids.join(", "));
        }
        if let Some(ref ds) = c.diffstat {
            let _ = writeln!(out, "- Diffstat vs base:\n```text\n{ds}\n```");
        }
    }
    let _ = writeln!(out, "\n## Comparative selection instructions");
    let _ = writeln!(
        out,
        "1. Inspect the commits/diffs across all passing candidates (`git diff <base>...<head_sha>`)."
    );
    let _ = writeln!(
        out,
        "2. Compare correctness, simplicity, test coverage, and adherence to acceptance criteria."
    );
    let _ = writeln!(
        out,
        "3. Select the single best winner and automatically clean up losers via:\n   `quartermaster-rs candidates select {} <candidate_id> --reason \"<why this candidate won>\"`\n",
        data.id
    );
    out.push_str(&render_verify_prime(data));
    out
}

pub fn render_multi_candidate_report(rep: &MultiCandidateDispatchReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Multi-candidate dispatch {} for {} (state={}, launched={}, failed={}, fencing={})",
        rep.run.run_id,
        rep.run.task_id,
        rep.run.state.as_str(),
        rep.launched,
        rep.failed,
        rep.claim_fencing
    );
    for c in &rep.run.candidates {
        let model = c.model.as_deref().unwrap_or("default");
        let _ = writeln!(
            out,
            "  c{} {}  [{}]  {}/{}  pane={}  branch={}  worktree={}",
            c.candidate_index,
            c.candidate_id,
            c.state.as_str(),
            c.agent_kind,
            model,
            if c.pane_id.is_empty() {
                "-"
            } else {
                &c.pane_id
            },
            if c.branch.is_empty() { "-" } else { &c.branch },
            if c.worktree_path.is_empty() {
                "-"
            } else {
                &c.worktree_path
            }
        );
    }
    out
}

pub fn render_candidate_evaluate_report(rep: &CandidateEvaluateReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Candidate gate evaluation for {} ({}): {} passed, {} failed (run state={})",
        rep.run.task_id,
        rep.run.run_id,
        rep.passing_count,
        rep.failed_count,
        rep.run.state.as_str()
    );
    for c in &rep.evaluated {
        let short_sha: String = c.head_sha.chars().take(10).collect();
        let _ = writeln!(
            out,
            "  c{} {}  [{}]  head={}  branch={}",
            c.candidate_index,
            c.candidate_id,
            if c.passed { "GATE_PASS" } else { "GATE_FAIL" },
            if short_sha.is_empty() {
                "-"
            } else {
                &short_sha
            },
            c.branch
        );
        for fg in &c.gate_report.failed_gates {
            let _ = writeln!(out, "      failed gate: {fg}");
        }
    }
    if rep.reviewer_dispatched {
        let _ = writeln!(
            out,
            "Comparative reviewer dispatched: {} (pane={}, workspace={})",
            rep.reviewer_agent_name.as_deref().unwrap_or("-"),
            rep.reviewer_pane_id.as_deref().unwrap_or("-"),
            rep.reviewer_workspace_id.as_deref().unwrap_or("-")
        );
    }
    out
}

pub fn render_candidate_select_report(rep: &CandidateSelectReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Selected winner {} (c{}, branch={}) for {} ({})",
        rep.winner.candidate_id,
        rep.winner.candidate_index,
        rep.winner.branch,
        rep.run.task_id,
        rep.run.run_id
    );
    if !rep.cleaned_losers.is_empty() {
        let _ = writeln!(
            out,
            "Cleaned {} losing candidate(s):",
            rep.cleaned_losers.len()
        );
        for cl in &rep.cleaned_losers {
            let _ = writeln!(
                out,
                "  c{} {} ({})  cleaned={}  {}",
                cl.candidate_index, cl.candidate_id, cl.agent_name, cl.cleaned, cl.detail
            );
        }
    }
    out
}

pub fn render_candidate_run_detail(run: &CandidateRun) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Candidate run {}  task={}  state={}  count={}",
        run.run_id,
        run.task_id,
        run.state.as_str(),
        run.candidate_count
    );
    if let Some(ref w) = run.winner_candidate_id {
        let _ = writeln!(out, "  winner:   {w}");
    }
    if !run.reviewer_agent_name.is_empty() {
        let _ = writeln!(
            out,
            "  reviewer: {} (pane={})",
            run.reviewer_agent_name, run.reviewer_pane_id
        );
    }
    for c in &run.candidates {
        let gate = match c.gate_passed {
            Some(true) => "pass",
            Some(false) => "fail",
            None => "-",
        };
        let model = c.model.as_deref().unwrap_or("default");
        let _ = writeln!(
            out,
            "  c{} {}  [{}]  {}/{}  gate={}  branch={}  pane={}",
            c.candidate_index,
            c.candidate_id,
            c.state.as_str(),
            c.agent_kind,
            model,
            gate,
            if c.branch.is_empty() { "-" } else { &c.branch },
            if c.pane_id.is_empty() {
                "-"
            } else {
                &c.pane_id
            }
        );
    }
    out
}

pub fn render_candidate_runs_list(runs: &[CandidateRun]) -> String {
    if runs.is_empty() {
        return "No candidate runs found.\n".to_string();
    }
    let mut out = String::new();
    for run in runs {
        out.push_str(&render_candidate_run_detail(run));
    }
    out
}

// ---------------------------------------------------------------------------
// T3.3: Structured task traces & offline replay eval reports
// ---------------------------------------------------------------------------

pub fn render_task_trace_text(trace: &TaskTrace) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "Task trace: {}  trace_id={}  status={}  spans={}",
        trace.task_id, trace.trace_id, trace.status, trace.span_count
    );
    for span in &trace.spans {
        let indent = if span.parent_span_id.is_none() {
            ""
        } else if span.kind == "tool_call" {
            "    "
        } else {
            "  "
        };
        let _ = writeln!(
            out,
            "{indent}- [{}] {}  span={}  status={:?}  dur={}ms",
            span.kind, span.name, span.span_id, span.status, span.duration_ms
        );
    }
    out
}

pub fn render_replay_eval_report_text(rep: &ReplayEvalReport) -> String {
    let mut out = String::new();
    let _ = writeln!(
        out,
        "# Quartermaster Offline Replay Evaluation ({})",
        rep.generated_at
    );
    let _ = writeln!(
        out,
        "Tasks: {} total, {} closed (verified={}, attested={}, operator={})",
        rep.tasks_total,
        rep.tasks_closed,
        rep.verified_closes,
        rep.attested_closes,
        rep.operator_closes
    );
    let _ = writeln!(
        out,
        "First-pass review rate: {:.1}% ({}/{})  |  Avg review rounds: {:.2}  |  Escalation rate: {:.1}%",
        rep.first_pass_rate * 100.0,
        rep.first_pass_accepted,
        rep.first_pass_evaluated,
        rep.avg_review_rounds,
        rep.escalation_rate * 100.0
    );
    let _ = writeln!(
        out,
        "Gate first-pass rate:   {:.1}% ({} eval)  |  Thrash rate: {:.1}% ({} tasks)",
        rep.gate_first_pass_rate * 100.0,
        rep.gate_evaluated,
        rep.thrash_rate * 100.0,
        rep.thrash_count
    );
    let _ = writeln!(
        out,
        "Dispatch retry rate:    {:.1}%  |  Dispatch failure rate: {:.1}% ({} attempts)",
        rep.dispatch_retry_rate * 100.0,
        rep.dispatch_failure_rate * 100.0,
        rep.dispatch_attempts_total
    );
    let med = rep
        .median_time_to_verify_secs
        .map(|s| format!("{s}s"))
        .unwrap_or_else(|| "-".to_string());
    let p90 = rep
        .p90_time_to_verify_secs
        .map(|s| format!("{s}s"))
        .unwrap_or_else(|| "-".to_string());
    let _ = writeln!(
        out,
        "Time to verify:         median={med}, p90={p90}  |  Command receipts: {}  |  Multi-candidate tasks: {}",
        rep.total_command_receipts, rep.multi_candidate_tasks
    );

    if !rep.by_agent_model.is_empty() {
        let _ = writeln!(out, "\n## Harness / Model ROI");
        for row in &rep.by_agent_model {
            let m_med = row
                .median_time_to_verify_secs
                .map(|s| format!("{s}s"))
                .unwrap_or_else(|| "-".to_string());
            let _ = writeln!(
                out,
                "- {}/{}: roi={:.3}  tasks={}/{} closed  first_pass={:.1}%  thrash={:.1}%  retries={:.1}%  avg_rounds={:.2}  med_ttv={m_med}",
                row.agent_kind,
                row.model,
                row.roi_score,
                row.tasks_closed,
                row.tasks_worked,
                row.first_pass_rate * 100.0,
                row.thrash_rate * 100.0,
                row.dispatch_retry_rate * 100.0,
                row.avg_review_rounds
            );
        }
    }

    if !rep.by_repo.is_empty() {
        let _ = writeln!(out, "\n## By Repository");
        for r in &rep.by_repo {
            let r_med = r
                .median_time_to_verify_secs
                .map(|s| format!("{s}s"))
                .unwrap_or_else(|| "-".to_string());
            let _ = writeln!(
                out,
                "- {}: {}/{} closed  first_pass={:.1}%  thrash={:.1}%  med_ttv={r_med}",
                r.repo,
                r.tasks_closed,
                r.tasks_total,
                r.first_pass_rate * 100.0,
                r.thrash_rate * 100.0
            );
        }
    }

    if let Some(ref am) = rep.assistant_metrics {
        let med_ms = am
            .median_turn_latency_ms
            .map(|v| format!("{v}ms"))
            .unwrap_or_else(|| "-".to_string());
        let p95_ms = am
            .p95_turn_latency_ms
            .map(|v| format!("{v}ms"))
            .unwrap_or_else(|| "-".to_string());
        let p95_tok = am
            .p95_tokens_per_model_turn
            .map(|v| v.to_string())
            .unwrap_or_else(|| "-".to_string());
        let med_app = am
            .median_approval_latency_secs
            .map(|v| format!("{v}s"))
            .unwrap_or_else(|| "-".to_string());
        let _ = writeln!(out, "\n## Assistant Replay Metrics");
        let _ = writeln!(
            out,
            "Inputs: {} total (operator={}, automated={}, uncertain={})  |  Turns: {} (fast_path={} / {:.1}%)",
            am.inputs_total,
            am.operator_inputs,
            am.automated_inputs,
            am.uncertain_inputs,
            am.turns_total,
            am.fast_path_turns,
            am.fast_path_hit_rate * 100.0
        );
        let _ = writeln!(
            out,
            "Turn latency: median={med_ms}, p95={p95_ms}  |  Tokens: in={} out={} (avg/model_turn={:.1}, p95={p95_tok})",
            am.total_input_tokens,
            am.total_output_tokens,
            am.avg_tokens_per_model_turn
        );
        let _ = writeln!(
            out,
            "Drafts: {} total (approved/sent={}, rejected={}, expired={}, pending={})  |  Approval rate: {:.1}%  |  Friction: {:.1}%  |  Med approval latency: {med_app}",
            am.drafts_total,
            am.drafts_approved_or_sent,
            am.drafts_rejected,
            am.drafts_expired,
            am.drafts_pending,
            am.draft_approval_rate * 100.0,
            am.approval_friction_rate * 100.0
        );
        let _ = writeln!(
            out,
            "Watches triggered: {}  |  Memory proposals: {}/{} approved",
            am.watches_triggered, am.memory_proposals_approved, am.memory_proposals_total
        );
    }
    out
}

// ---------------------------------------------------------------------------
// T3.4: Rich checkpoint/resume handoff brief section
// ---------------------------------------------------------------------------

pub fn render_handoff_resume_section(
    handoff: &Message,
    checkpoint: Option<&HandoffCheckpoint>,
    status: &HandoffResumeStatus,
) -> String {
    let mut out = String::new();
    let _ = writeln!(out, "## Resuming from Handoff ({})", handoff.id);
    let from = match (&handoff.from_task_id, handoff.from_actor.trim()) {
        (Some(t), "") => t.clone(),
        (Some(t), a) => format!("{t} ({a})"),
        (None, "") => "previous worker".to_string(),
        (None, a) => a.to_string(),
    };
    let _ = writeln!(out, "- From:      {from} at {}", handoff.created_at);
    let _ = writeln!(out, "- Summary:   {}", handoff.body.trim());
    if let Some(p) = handoff.metadata.get("proven").and_then(|v| v.as_str()) {
        let _ = writeln!(out, "- Proven:    {}", p.trim());
    }
    if let Some(u) = handoff.metadata.get("unproven").and_then(|v| v.as_str()) {
        let _ = writeln!(out, "- Unproven:  {}", u.trim());
    }
    if let Some(s) = handoff.metadata.get("stopped_at").and_then(|v| v.as_str()) {
        let _ = writeln!(out, "- Stopped:   {}", s.trim());
    }
    if let Some(cp) = checkpoint {
        if let Some(ref br) = cp.branch {
            let _ = writeln!(out, "- Branch:    {br}");
        }
        if let Some(ref sha) = cp.head_sha {
            let _ = writeln!(out, "- Head SHA:  {sha}");
        }
        if !cp.failing_tests.is_empty() {
            let _ = writeln!(out, "- Failing tests: {}", cp.failing_tests.join(", "));
        }
        if !cp.receipt_ids.is_empty() {
            let _ = writeln!(out, "- Evidence receipts: {}", cp.receipt_ids.join(", "));
        }
        if !cp.untracked_files.is_empty() {
            let _ = writeln!(out, "- Untracked files: {}", cp.untracked_files.join(", "));
        }
        if let Some(ref ds) = cp.diffstat {
            let _ = writeln!(out, "- Diffstat:\n```text\n{}\n```", ds.trim_end());
        }
    }
    if !status.wip_patch_note.is_empty() {
        let _ = writeln!(
            out,
            "- WIP patch: applied={} ({})",
            status.wip_patch_applied, status.wip_patch_note
        );
    }
    let _ = writeln!(
        out,
        "- Full handoff record: `quartermaster-rs msg show {}`\n",
        handoff.id
    );
    out
}
