//! Structured OpenTelemetry / JSONL task traces and offline replay evaluation
//! harness (T3.3).
//!
//! Pure zero-I/O synthesis over canonical `qm.events`, `qm.task_dispatches`,
//! `qm.review_rounds`, `qm.close_verdicts`, `qm.evidence_artifacts`,
//! `qm.candidate_runs`, and local hook telemetry (`TaskTelemetryState`).

use std::collections::BTreeMap;
use std::time::{SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::assistant::{DeskInput, DeskTurn, InputSource, RunnerKind, TurnState};
use crate::candidates::{
    CandidateRun, EVENT_CANDIDATE_CLEANED, EVENT_CANDIDATE_DISPATCHED, EVENT_CANDIDATE_GATED,
    EVENT_CANDIDATE_REVIEW_STARTED, EVENT_CANDIDATE_RUN_FAILED, EVENT_CANDIDATE_RUN_STARTED,
    EVENT_CANDIDATE_SELECTED,
};
use crate::close::{
    EVENT_TASK_CLOSED, EVENT_VERIFY_FAILED, EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK,
    VERDICT_KIND_ATTESTED, VERDICT_KIND_OPERATOR, VERDICT_KIND_VERIFIED,
};
use crate::decisions::Decision;
use crate::drafts::{DraftAction, DraftState};
use crate::envelope::sha256_hex;
use crate::messages::{EVENT_MESSAGE_PICKED_UP, EVENT_MESSAGE_SENT, MSG_KIND_HANDOFF};
use crate::models::{CloseVerdict, Event};
use crate::prime::{
    DispatchRecord, EVENT_TASK_DISPATCHED, EVENT_TASK_DISPATCH_ATTACHED, EVENT_TASK_DISPATCH_FAILED,
};
use crate::redact::{redact_json_secrets, redact_secrets, redact_trace_attributes};
use crate::review::{
    ReviewRound, EVENT_REVIEW_ESCALATED, EVENT_REVIEW_REQUESTED, EVENT_REVIEW_VERDICT,
    REVIEW_VERDICT_CAN_MERGE,
};
use crate::state::TaskStatus;
use crate::submit::{
    EvidenceArtifact, EvidenceArtifactKind, EVENT_COMMAND_RECEIPT, EVENT_REVIEW_GATE_FAILED,
    EVENT_REVIEW_GATE_PASSED, EVENT_TASK_SUBMITTED,
};
use crate::telemetry::{TaskTelemetryState, EVENT_TASK_THRASHING};
use crate::time::{format_system_time_rfc3339, parse_rfc3339_utc};
use crate::watches::{WatchEvalOutcome, WatchEvaluationRecord, WatchRecord};

/// OpenTelemetry-aligned span status code.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SpanStatus {
    Unset,
    Ok,
    Error,
}

impl SpanStatus {
    fn otlp_code(self) -> i32 {
        match self {
            Self::Unset => 0,
            Self::Ok => 1,
            Self::Error => 2,
        }
    }
}

/// One structured span in a task's unified execution trace.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TraceSpan {
    pub trace_id: String,
    pub span_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_span_id: Option<String>,
    pub name: String,
    pub kind: String,
    pub start_time_unix_nano: u64,
    pub end_time_unix_nano: u64,
    pub duration_ms: u64,
    pub status: SpanStatus,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub attributes: BTreeMap<String, Value>,
}

/// Complete trace emitted for one task.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TaskTrace {
    pub task_id: String,
    pub trace_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub status: TaskStatus,
    pub span_count: usize,
    pub spans: Vec<TraceSpan>,
}

/// Minimal task header needed to build traces and offline replay evaluations.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct TraceTaskInfo {
    pub id: String,
    pub title: String,
    pub status: TaskStatus,
    pub priority: i32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub created_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub closed_at: Option<String>,
}

/// Self-contained input bundle for building a single task's trace and replay metrics.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TaskTraceInput {
    pub task: TraceTaskInfo,
    #[serde(default)]
    pub events: Vec<Event>,
    #[serde(default)]
    pub dispatches: Vec<DispatchRecord>,
    #[serde(default)]
    pub review_rounds: Vec<ReviewRound>,
    #[serde(default)]
    pub close_verdicts: Vec<CloseVerdict>,
    #[serde(default)]
    pub evidence_artifacts: Vec<EvidenceArtifact>,
    #[serde(default)]
    pub candidate_runs: Vec<CandidateRun>,
    #[serde(default)]
    pub hook_telemetry: Option<TaskTelemetryState>,
}

/// Deterministic 32-char lowercase hex W3C Trace ID derived from `task_id`.
pub fn deterministic_trace_id(task_id: &str) -> String {
    let digest = sha256_hex(format!("qm-trace:v1:{task_id}").as_bytes());
    digest[..32].to_string()
}

/// Deterministic 16-char lowercase hex W3C Span ID derived from `seed`.
pub fn deterministic_span_id(seed: &str) -> String {
    let digest = sha256_hex(format!("qm-span:v1:{seed}").as_bytes());
    digest[..16].to_string()
}

fn rfc3339_to_unix_nanos(ts: &str) -> Option<u64> {
    let st = parse_rfc3339_utc(ts).ok()?;
    let dur = st.duration_since(UNIX_EPOCH).ok()?;
    u64::try_from(dur.as_nanos()).ok()
}

fn duration_ms_between(start_ns: u64, end_ns: u64) -> u64 {
    end_ns.saturating_sub(start_ns) / 1_000_000
}

/// Synthesizes a unified hierarchical [`TaskTrace`] from canonical `qm.events`,
/// structured evidence artifacts, review rounds, close verdicts, candidate runs,
/// and optional local hook telemetry.
pub fn build_task_trace(input: &TaskTraceInput) -> TaskTrace {
    let task_id = &input.task.id;
    let trace_id = deterministic_trace_id(task_id);
    let root_span_id = deterministic_span_id(&format!("root:{task_id}"));

    let created_ns = rfc3339_to_unix_nanos(&input.task.created_at).unwrap_or(0);
    let mut max_ns = input
        .task
        .closed_at
        .as_deref()
        .and_then(rfc3339_to_unix_nanos)
        .unwrap_or(created_ns);

    let mut events_sorted = input.events.clone();
    events_sorted.sort_by_key(|e| e.seq);
    for ev in &events_sorted {
        if let Some(ns) = rfc3339_to_unix_nanos(&ev.created_at) {
            if ns > max_ns {
                max_ns = ns;
            }
        }
    }
    if let Some(ref tel) = input.hook_telemetry {
        if let Some(ns) = rfc3339_to_unix_nanos(&tel.updated_at) {
            if ns > max_ns {
                max_ns = ns;
            }
        }
    }

    let mut children: Vec<TraceSpan> = Vec::new();

    // 1. Dispatch spans from events (covers work, verify, attached, failed).
    let mut dispatch_spans_by_seq: Vec<(usize, u64)> = Vec::new();
    for ev in &events_sorted {
        let start_ns = rfc3339_to_unix_nanos(&ev.created_at).unwrap_or(created_ns);
        match ev.kind.as_str() {
            EVENT_TASK_DISPATCHED | EVENT_TASK_DISPATCH_ATTACHED => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                for k in [
                    "agent_name",
                    "agent_kind",
                    "model",
                    "mode",
                    "pane_id",
                    "workspace_id",
                    "branch",
                    "claim_fencing",
                ] {
                    if let Some(v) = ev.payload.get(k) {
                        if !v.is_null() {
                            attrs.insert(k.into(), v.clone());
                        }
                    }
                }
                if let Some(retries) = ev.payload.get("retries") {
                    attrs.insert("retries".into(), retries.clone());
                }
                let mode = ev
                    .payload
                    .get("mode")
                    .and_then(Value::as_str)
                    .unwrap_or("work");
                let idx = children.len();
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: format!("dispatch.{mode}"),
                    kind: "dispatch".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status: SpanStatus::Ok,
                    attributes: attrs,
                });
                dispatch_spans_by_seq.push((idx, start_ns));
            }
            EVENT_TASK_DISPATCH_FAILED => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                for k in [
                    "agent_name",
                    "agent_kind",
                    "model",
                    "stage",
                    "attempts",
                    "error",
                ] {
                    if let Some(v) = ev.payload.get(k) {
                        if !v.is_null() {
                            attrs.insert(k.into(), v.clone());
                        }
                    }
                }
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: "dispatch.failed".to_string(),
                    kind: "dispatch".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status: SpanStatus::Error,
                    attributes: attrs,
                });
            }
            EVENT_TASK_THRASHING => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                for k in [
                    "reason_code",
                    "summary",
                    "tool_calls_total",
                    "consecutive_failures",
                ] {
                    if let Some(v) = ev.payload.get(k) {
                        if !v.is_null() {
                            attrs.insert(k.into(), v.clone());
                        }
                    }
                }
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: "hook.thrashing".to_string(),
                    kind: "telemetry".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status: SpanStatus::Error,
                    attributes: attrs,
                });
            }
            EVENT_TASK_SUBMITTED => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                for k in ["submission_id", "head_sha", "summary", "context_digest"] {
                    if let Some(v) = ev.payload.get(k) {
                        if !v.is_null() {
                            attrs.insert(k.into(), v.clone());
                        }
                    }
                }
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: "task.submit".to_string(),
                    kind: "submission".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status: SpanStatus::Ok,
                    attributes: attrs,
                });
            }
            EVENT_VERIFY_FAILED
            | EVENT_VERIFY_UNVERIFIABLE
            | EVENT_VERIFY_WEAK
            | EVENT_TASK_CLOSED => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                attrs.insert("event_kind".into(), json!(ev.kind));
                for k in ["verdict_id", "kind", "outcome", "reason", "context_digest"] {
                    if let Some(v) = ev.payload.get(k) {
                        if !v.is_null() {
                            attrs.insert(k.into(), v.clone());
                        }
                    }
                }
                let status = if ev.kind == EVENT_TASK_CLOSED {
                    SpanStatus::Ok
                } else {
                    SpanStatus::Error
                };
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: format!("close.{}", ev.kind.trim_start_matches("task.")),
                    kind: "close".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status,
                    attributes: attrs,
                });
            }
            EVENT_CANDIDATE_RUN_STARTED
            | EVENT_CANDIDATE_DISPATCHED
            | EVENT_CANDIDATE_GATED
            | EVENT_CANDIDATE_REVIEW_STARTED
            | EVENT_CANDIDATE_SELECTED
            | EVENT_CANDIDATE_CLEANED
            | EVENT_CANDIDATE_RUN_FAILED => {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                if let Some(obj) = ev.payload.as_object() {
                    for (k, v) in obj {
                        attrs.insert(k.clone(), v.clone());
                    }
                }
                let status = if ev.kind == EVENT_CANDIDATE_RUN_FAILED
                    || (ev.kind == EVENT_CANDIDATE_GATED
                        && ev.payload.get("passed").and_then(Value::as_bool) == Some(false))
                {
                    SpanStatus::Error
                } else {
                    SpanStatus::Ok
                };
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: ev.kind.clone(),
                    kind: "candidate".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status,
                    attributes: attrs,
                });
            }
            EVENT_MESSAGE_SENT | EVENT_MESSAGE_PICKED_UP
                if ev.payload.get("kind").and_then(Value::as_str) == Some(MSG_KIND_HANDOFF)
                    || ev.kind == EVENT_MESSAGE_PICKED_UP =>
            {
                let mut attrs = BTreeMap::new();
                attrs.insert("event_id".into(), json!(ev.event_id));
                attrs.insert("actor".into(), json!(ev.actor));
                attrs.insert("message_id".into(), json!(ev.entity_id));
                if let Some(obj) = ev.payload.as_object() {
                    for (k, v) in obj {
                        attrs.insert(k.clone(), v.clone());
                    }
                }
                children.push(TraceSpan {
                    trace_id: trace_id.clone(),
                    span_id: deterministic_span_id(&format!("evt:{}", ev.event_id)),
                    parent_span_id: Some(root_span_id.clone()),
                    name: if ev.kind == EVENT_MESSAGE_PICKED_UP {
                        "handoff.pickup".to_string()
                    } else {
                        "handoff.create".to_string()
                    },
                    kind: "handoff".to_string(),
                    start_time_unix_nano: start_ns,
                    end_time_unix_nano: start_ns,
                    duration_ms: 0,
                    status: SpanStatus::Ok,
                    attributes: attrs,
                });
            }
            _ => {}
        }
    }

    // Refine dispatch span end times using the next dispatch or task end time.
    for w in 0..dispatch_spans_by_seq.len() {
        let (idx, start_ns) = dispatch_spans_by_seq[w];
        let end_ns = dispatch_spans_by_seq
            .get(w + 1)
            .map(|(_, next_ns)| *next_ns)
            .unwrap_or(max_ns)
            .max(start_ns);
        children[idx].end_time_unix_nano = end_ns;
        children[idx].duration_ms = duration_ms_between(start_ns, end_ns);
    }

    // 2. Evidence artifact spans (command receipts + deterministic pre-review gates).
    for art in &input.evidence_artifacts {
        let end_ns = rfc3339_to_unix_nanos(&art.recorded_at).unwrap_or(created_ns);
        let dur_ms = art.duration_ms.max(0) as u64;
        let start_ns = end_ns.saturating_sub(dur_ms.saturating_mul(1_000_000));
        if end_ns > max_ns {
            max_ns = end_ns;
        }
        let mut attrs = BTreeMap::new();
        attrs.insert("artifact_id".into(), json!(art.artifact_id));
        attrs.insert("artifact_kind".into(), json!(art.kind.as_str()));
        if !art.gate_name.is_empty() {
            attrs.insert("gate_name".into(), json!(art.gate_name));
        }
        if !art.head_sha.is_empty() {
            attrs.insert("head_sha".into(), json!(art.head_sha));
        }
        attrs.insert("command".into(), json!(redact_secrets(&art.command)));
        attrs.insert("exit_code".into(), json!(art.exit_code));
        attrs.insert("passed".into(), json!(art.passed));
        attrs.insert("stdout_sha256".into(), json!(art.stdout_sha256));
        attrs.insert("stderr_sha256".into(), json!(art.stderr_sha256));
        if !art.receipt_sha256.is_empty() {
            attrs.insert("receipt_sha256".into(), json!(art.receipt_sha256));
        }
        if let Some(rr) = art.review_round {
            attrs.insert("review_round".into(), json!(rr));
        }
        let name = match art.kind {
            EvidenceArtifactKind::ReviewGate => {
                if art.gate_name.is_empty() {
                    "evidence.review_gate".to_string()
                } else {
                    format!("evidence.gate.{}", art.gate_name)
                }
            }
            EvidenceArtifactKind::CommandReceipt => "evidence.command_receipt".to_string(),
            EvidenceArtifactKind::ExternalDelivery => "evidence.external_delivery".to_string(),
            EvidenceArtifactKind::WatchProbe => "evidence.watch_probe".to_string(),
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("art:{}", art.artifact_id)),
            parent_span_id: Some(root_span_id.clone()),
            name,
            kind: "evidence".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: dur_ms,
            status: if art.passed {
                SpanStatus::Ok
            } else {
                SpanStatus::Error
            },
            attributes: attrs,
        });
    }

    // 3. Review round spans (combining requested_at -> verdict_at).
    for round in &input.review_rounds {
        let start_ns = rfc3339_to_unix_nanos(&round.requested_at).unwrap_or(created_ns);
        let end_ns = round
            .verdict_at
            .as_deref()
            .and_then(rfc3339_to_unix_nanos)
            .unwrap_or(start_ns)
            .max(start_ns);
        if end_ns > max_ns {
            max_ns = end_ns;
        }
        let mut attrs = BTreeMap::new();
        attrs.insert("round".into(), json!(round.round));
        attrs.insert("head_sha".into(), json!(round.head_sha));
        attrs.insert("reviewer_role".into(), json!(round.reviewer_role));
        if !round.verdict_by.is_empty() {
            attrs.insert("verdict_by".into(), json!(round.verdict_by));
        }
        attrs.insert("verdict".into(), json!(round.verdict.as_str()));
        if !round.route_result.is_empty() {
            attrs.insert("route_result".into(), json!(round.route_result));
        }
        if !round.summary.is_empty() {
            attrs.insert("summary".into(), json!(round.summary));
        }
        let status = match round.verdict.as_str() {
            REVIEW_VERDICT_CAN_MERGE => SpanStatus::Ok,
            "cannot_merge" => SpanStatus::Error,
            _ => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("rev:{task_id}:r{}", round.round)),
            parent_span_id: Some(root_span_id.clone()),
            name: format!("review.round.{}", round.round),
            kind: "review".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status,
            attributes: attrs,
        });
    }

    // 4. Hook telemetry summary + sliding-window tool-call spans when present.
    if let Some(ref tel) = input.hook_telemetry {
        let end_ns = rfc3339_to_unix_nanos(&tel.updated_at).unwrap_or(max_ns);
        let start_ns = rfc3339_to_unix_nanos(&tel.last_progress_at)
            .unwrap_or(created_ns)
            .min(end_ns);
        let tel_span_id = deterministic_span_id(&format!("telemetry:{task_id}"));
        let mut attrs = BTreeMap::new();
        attrs.insert("tool_calls_total".into(), json!(tel.tool_calls_total));
        attrs.insert(
            "consecutive_failures".into(),
            json!(tel.consecutive_failures),
        );
        attrs.insert(
            "calls_since_progress".into(),
            json!(tel.calls_since_progress),
        );
        if let Some(ref fp) = tel.last_git_fingerprint {
            attrs.insert("last_git_fingerprint".into(), json!(fp));
        }
        if let Some(ref reason) = tel.thrash_alert_reason {
            attrs.insert("thrash_alert_reason".into(), json!(reason));
        }
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: tel_span_id.clone(),
            parent_span_id: Some(root_span_id.clone()),
            name: "hook.telemetry".to_string(),
            kind: "telemetry".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status: if tel.thrash_alert_emitted_at.is_some() {
                SpanStatus::Error
            } else {
                SpanStatus::Ok
            },
            attributes: attrs,
        });

        for (i, fp) in tel.sliding_window.iter().enumerate() {
            let mut tc_attrs = BTreeMap::new();
            tc_attrs.insert("tool".into(), json!(fp.tool));
            tc_attrs.insert("target".into(), json!(fp.target));
            tc_attrs.insert("failed".into(), json!(fp.failed));
            tc_attrs.insert("fingerprint".into(), json!(format!("{:016x}", fp.hash)));
            children.push(TraceSpan {
                trace_id: trace_id.clone(),
                span_id: deterministic_span_id(&format!("tool:{task_id}:{i}:{}", fp.hash)),
                parent_span_id: Some(tel_span_id.clone()),
                name: format!("hook.tool.{}", fp.tool),
                kind: "tool_call".to_string(),
                start_time_unix_nano: end_ns,
                end_time_unix_nano: end_ns,
                duration_ms: 0,
                status: if fp.failed {
                    SpanStatus::Error
                } else {
                    SpanStatus::Ok
                },
                attributes: tc_attrs,
            });
        }
    }

    children.sort_by_key(|s| (s.start_time_unix_nano, s.span_id.clone()));

    let mut root_attrs = BTreeMap::new();
    root_attrs.insert("task.id".into(), json!(input.task.id));
    root_attrs.insert("task.title".into(), json!(input.task.title));
    root_attrs.insert("task.status".into(), json!(input.task.status.as_str()));
    root_attrs.insert("task.priority".into(), json!(input.task.priority));
    if let Some(ref repo) = input.task.repo {
        root_attrs.insert("task.repo".into(), json!(repo));
    }
    root_attrs.insert("event_count".into(), json!(input.events.len()));
    root_attrs.insert(
        "review_round_count".into(),
        json!(input.review_rounds.len()),
    );
    root_attrs.insert(
        "evidence_artifact_count".into(),
        json!(input.evidence_artifacts.len()),
    );

    let root_status = if input.task.status == TaskStatus::Closed {
        SpanStatus::Ok
    } else if events_sorted.iter().any(|e| {
        matches!(
            e.kind.as_str(),
            EVENT_TASK_DISPATCH_FAILED | EVENT_VERIFY_FAILED | EVENT_TASK_THRASHING
        )
    }) {
        SpanStatus::Error
    } else {
        SpanStatus::Unset
    };

    let root_end = max_ns.max(created_ns);
    let root = TraceSpan {
        trace_id: trace_id.clone(),
        span_id: root_span_id,
        parent_span_id: None,
        name: "task.lifecycle".to_string(),
        kind: "task".to_string(),
        start_time_unix_nano: created_ns,
        end_time_unix_nano: root_end,
        duration_ms: duration_ms_between(created_ns, root_end),
        status: root_status,
        attributes: root_attrs,
    };

    let mut spans = Vec::with_capacity(children.len() + 1);
    spans.push(root);
    spans.extend(children);
    for span in &mut spans {
        redact_trace_attributes(&mut span.attributes);
    }
    let span_count = spans.len();

    TaskTrace {
        task_id: task_id.clone(),
        trace_id,
        repo: input.task.repo.clone(),
        status: input.task.status,
        span_count,
        spans,
    }
}

/// Renders a [`TaskTrace`] as newline-delimited JSON (one span object per line).
pub fn render_trace_jsonl(trace: &TaskTrace) -> String {
    let mut out = String::new();
    for span in &trace.spans {
        if let Ok(line) = serde_json::to_string(span) {
            out.push_str(&line);
            out.push('\n');
        }
    }
    out
}

/// Renders a [`TaskTrace`] in standard OpenTelemetry OTLP/JSON format
/// (`resourceSpans -> scopeSpans -> spans`).
pub fn render_trace_otel_json(trace: &TaskTrace) -> Value {
    let mut resource_attrs = vec![
        otel_kv("service.name", &json!("quartermaster")),
        otel_kv("qm.task.id", &json!(trace.task_id)),
        otel_kv("qm.task.status", &json!(trace.status.as_str())),
    ];
    if let Some(ref repo) = trace.repo {
        resource_attrs.push(otel_kv("qm.task.repo", &json!(repo)));
    }

    let otlp_spans: Vec<Value> = trace
        .spans
        .iter()
        .map(|s| {
            let attrs: Vec<Value> = s.attributes.iter().map(|(k, v)| otel_kv(k, v)).collect();
            let mut obj = json!({
                "traceId": s.trace_id,
                "spanId": s.span_id,
                "name": s.name,
                "kind": 1,
                "startTimeUnixNano": s.start_time_unix_nano.to_string(),
                "endTimeUnixNano": s.end_time_unix_nano.to_string(),
                "attributes": attrs,
                "status": { "code": s.status.otlp_code() }
            });
            if let Some(ref parent) = s.parent_span_id {
                obj["parentSpanId"] = json!(parent);
            }
            obj
        })
        .collect();

    json!({
        "resourceSpans": [{
            "resource": {
                "attributes": resource_attrs
            },
            "scopeSpans": [{
                "scope": {
                    "name": "quartermaster.trace",
                    "version": "1.0.0"
                },
                "spans": otlp_spans
            }]
        }]
    })
}

fn otel_kv(key: &str, value: &Value) -> Value {
    let any_val = match value {
        Value::String(s) => json!({ "stringValue": s }),
        Value::Bool(b) => json!({ "boolValue": b }),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                json!({ "intValue": i.to_string() })
            } else if let Some(u) = n.as_u64() {
                json!({ "intValue": u.to_string() })
            } else {
                json!({ "doubleValue": n.as_f64().unwrap_or(0.0) })
            }
        }
        other => json!({ "stringValue": other.to_string() }),
    };
    json!({
        "key": key,
        "value": any_val
    })
}

// ---------------------------------------------------------------------------
// Offline Replay Evaluation Harness (T3.3)
// ---------------------------------------------------------------------------

/// Per-task metrics derived by replaying canonical events, review rounds,
/// verdicts, evidence artifacts, and hook telemetry.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TaskReplayMetrics {
    pub task_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    pub status: TaskStatus,
    pub primary_agent_kind: String,
    pub primary_model: String,
    pub closed: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub verdict_kind: Option<String>,
    pub review_rounds: usize,
    /// `Some(true)` if round 1 passed review (`can_merge` / verified close),
    /// `Some(false)` if round 1 failed or a verify_failed occurred before close,
    /// `None` if never evaluated/reviewed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub first_pass_accepted: Option<bool>,
    pub gate_runs: usize,
    pub gate_passes: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate_first_pass: Option<bool>,
    pub receipt_count: usize,
    pub thrash_events: usize,
    pub thrashed: bool,
    pub dispatch_attempts: usize,
    pub dispatch_retries: u32,
    pub dispatch_failures: usize,
    pub escalated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub time_to_verify_secs: Option<i64>,
    pub candidate_count: usize,
}

/// Aggregated ROI and reliability metrics grouped by `(agent_kind, model)`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AgentModelRoi {
    pub agent_kind: String,
    pub model: String,
    pub tasks_worked: usize,
    pub tasks_closed: usize,
    pub verified_closes: usize,
    pub first_pass_evaluated: usize,
    pub first_pass_accepted: usize,
    pub first_pass_rate: f64,
    pub thrash_count: usize,
    pub thrash_rate: f64,
    pub dispatch_retry_rate: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub median_time_to_verify_secs: Option<i64>,
    pub avg_review_rounds: f64,
    /// Composite ROI score in `[0.0, 1.0]`:
    /// `first_pass_rate * completion_rate / (1.0 + thrash_rate + avg_extra_rounds)`.
    pub roi_score: f64,
}

/// Aggregated replay metrics grouped by repository.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RepoEvalSummary {
    pub repo: String,
    pub tasks_total: usize,
    pub tasks_closed: usize,
    pub first_pass_rate: f64,
    pub thrash_rate: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub median_time_to_verify_secs: Option<i64>,
}

/// Complete offline replay evaluation report across a corpus of tasks.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ReplayEvalReport {
    pub generated_at: String,
    pub tasks_total: usize,
    pub tasks_closed: usize,
    pub verified_closes: usize,
    pub attested_closes: usize,
    pub operator_closes: usize,
    pub first_pass_evaluated: usize,
    pub first_pass_accepted: usize,
    pub first_pass_rate: f64,
    pub gate_evaluated: usize,
    pub gate_first_pass_rate: f64,
    pub thrash_count: usize,
    pub thrash_rate: f64,
    pub dispatch_attempts_total: usize,
    pub dispatch_retry_rate: f64,
    pub dispatch_failure_rate: f64,
    pub escalation_rate: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub median_time_to_verify_secs: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub p90_time_to_verify_secs: Option<i64>,
    pub avg_review_rounds: f64,
    pub total_command_receipts: usize,
    pub multi_candidate_tasks: usize,
    pub by_agent_model: Vec<AgentModelRoi>,
    pub by_repo: Vec<RepoEvalSummary>,
    pub tasks: Vec<TaskReplayMetrics>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assistant_metrics: Option<AssistantReplayMetrics>,
}

/// Input bundle for assistant replay evaluation (`quartermaster-rs eval`).
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AssistantReplayInput {
    #[serde(default)]
    pub inputs: Vec<DeskInput>,
    #[serde(default)]
    pub turns: Vec<DeskTurn>,
    #[serde(default)]
    pub drafts: Vec<DraftAction>,
    #[serde(default)]
    pub watches_triggered: usize,
    #[serde(default)]
    pub memory_proposals_total: usize,
    #[serde(default)]
    pub memory_proposals_approved: usize,
}

/// Offline replay evaluation metrics for the assistant coordinator:
/// latency, token budget, fast-path hit rate, and approval friction.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AssistantReplayMetrics {
    pub inputs_total: usize,
    pub operator_inputs: usize,
    pub automated_inputs: usize,
    pub uncertain_inputs: usize,
    pub turns_total: usize,
    pub fast_path_turns: usize,
    pub fast_path_hit_rate: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub median_turn_latency_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub p95_turn_latency_ms: Option<i64>,
    pub total_input_tokens: i64,
    pub total_output_tokens: i64,
    pub avg_tokens_per_model_turn: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub p95_tokens_per_model_turn: Option<i64>,
    pub drafts_total: usize,
    pub drafts_approved_or_sent: usize,
    pub drafts_rejected: usize,
    pub drafts_expired: usize,
    pub drafts_pending: usize,
    pub draft_approval_rate: f64,
    /// Fraction of resolved drafts that were rejected, expired, or canceled (`0.0` = zero friction).
    pub approval_friction_rate: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub median_approval_latency_secs: Option<i64>,
    pub watches_triggered: usize,
    pub memory_proposals_total: usize,
    pub memory_proposals_approved: usize,
}

/// Summary row for listing recent causal correlation roots in the Trace Explorer.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CausalCorrelationSummary {
    pub root_correlation_id: String,
    pub started_at: String,
    pub last_activity_at: String,
    pub turn_count: usize,
    pub draft_count: usize,
    pub watch_count: usize,
    pub task_count: usize,
    #[serde(default)]
    pub preview: String,
}

/// Self-contained input bundle for building a unified [`CausalTrace`] across
/// assistant inputs, turns, draft actions, watches, decisions, tasks, and
/// evidence artifacts sharing a `root_correlation_id`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct CausalTraceInput {
    pub root_correlation_id: String,
    #[serde(default)]
    pub inputs: Vec<DeskInput>,
    #[serde(default)]
    pub turns: Vec<DeskTurn>,
    #[serde(default)]
    pub drafts: Vec<DraftAction>,
    #[serde(default)]
    pub watches: Vec<WatchRecord>,
    #[serde(default)]
    pub watch_evaluations: Vec<WatchEvaluationRecord>,
    #[serde(default)]
    pub decisions: Vec<Decision>,
    #[serde(default)]
    pub tasks: Vec<TaskTraceInput>,
    #[serde(default)]
    pub artifacts: Vec<EvidenceArtifact>,
    #[serde(default)]
    pub events: Vec<Event>,
}

/// Unified causal provenance trace rooted at `root_correlation_id` (Graph 2).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CausalTrace {
    pub root_correlation_id: String,
    pub trace_id: String,
    pub span_count: usize,
    pub max_causal_depth: i32,
    pub turn_count: usize,
    pub draft_count: usize,
    pub watch_count: usize,
    pub task_count: usize,
    pub spans: Vec<TraceSpan>,
}

/// Synthesizes a unified [`CausalTrace`] across `desk_inputs`, `desk_turns`,
/// `draft_actions`, `watches`, `decisions`, `tasks`, and `evidence_artifacts`
/// rooted at `root_correlation_id`.
pub fn build_causal_trace(input: &CausalTraceInput) -> CausalTrace {
    let corr = input.root_correlation_id.trim();
    let trace_id = deterministic_trace_id(&format!("corr:{corr}"));
    let root_span_id = deterministic_span_id(&format!("corr-root:{corr}"));

    let mut min_ns: Option<u64> = None;
    let mut max_ns: u64 = 0;
    let mut bump = |ns: u64| {
        if ns > 0 {
            min_ns = Some(min_ns.map_or(ns, |cur| cur.min(ns)));
            if ns > max_ns {
                max_ns = ns;
            }
        }
    };

    let mut max_depth = 0i32;
    let mut children: Vec<TraceSpan> = Vec::new();
    let mut input_span_by_turn: BTreeMap<String, String> = BTreeMap::new();
    let mut turn_span_by_id: BTreeMap<String, String> = BTreeMap::new();

    // 1. Desk inputs.
    for inp in &input.inputs {
        max_depth = max_depth.max(inp.causal_depth);
        let start_ns = rfc3339_to_unix_nanos(&inp.admitted_at).unwrap_or(0);
        let end_ns = inp
            .ended_at
            .as_deref()
            .and_then(rfc3339_to_unix_nanos)
            .or_else(|| inp.started_at.as_deref().and_then(rfc3339_to_unix_nanos))
            .unwrap_or(start_ns)
            .max(start_ns);
        bump(start_ns);
        bump(end_ns);

        let span_id = deterministic_span_id(&format!("inp:{}", inp.input_id));
        if let Some(ref tid) = inp.turn_id {
            input_span_by_turn.insert(tid.clone(), span_id.clone());
        }

        let mut attrs = BTreeMap::new();
        attrs.insert("input_id".into(), json!(inp.input_id));
        attrs.insert("source".into(), json!(inp.source.as_str()));
        attrs.insert("mode".into(), json!(inp.mode.as_str()));
        attrs.insert("lane".into(), json!(inp.lane));
        attrs.insert("state".into(), json!(inp.state.as_str()));
        attrs.insert("causal_depth".into(), json!(inp.causal_depth));
        if let Some(ref cev) = inp.causation_event_id {
            attrs.insert("causation_event_id".into(), json!(cev));
        }
        attrs.insert(
            "preview".into(),
            json!(redact_secrets(&inp.text_body)
                .chars()
                .take(120)
                .collect::<String>()),
        );

        let status = match inp.state.as_str() {
            "completed" | "reconciled" => SpanStatus::Ok,
            "uncertain" | "canceled" => SpanStatus::Error,
            _ => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id,
            parent_span_id: Some(root_span_id.clone()),
            name: format!("input.{}", inp.source.as_str()),
            kind: "desk_input".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status,
            attributes: attrs,
        });
    }

    // 2. Desk turns.
    for turn in &input.turns {
        max_depth = max_depth.max(turn.causal_depth);
        let start_ns = rfc3339_to_unix_nanos(&turn.started_at).unwrap_or(0);
        let end_ns = turn
            .ended_at
            .as_deref()
            .and_then(rfc3339_to_unix_nanos)
            .unwrap_or(start_ns)
            .max(start_ns);
        bump(start_ns);
        bump(end_ns);

        let span_id = deterministic_span_id(&format!("trn:{}", turn.turn_id));
        turn_span_by_id.insert(turn.turn_id.clone(), span_id.clone());
        let parent_id = input_span_by_turn
            .get(&turn.turn_id)
            .cloned()
            .unwrap_or_else(|| root_span_id.clone());

        let mut attrs = BTreeMap::new();
        attrs.insert("turn_id".into(), json!(turn.turn_id));
        attrs.insert("lane".into(), json!(turn.lane));
        attrs.insert("runner_kind".into(), json!(turn.runner_kind.as_str()));
        attrs.insert("model".into(), json!(turn.model));
        attrs.insert("state".into(), json!(turn.state.as_str()));
        attrs.insert("causal_depth".into(), json!(turn.causal_depth));
        attrs.insert("input_tokens".into(), json!(turn.input_tokens));
        attrs.insert("output_tokens".into(), json!(turn.output_tokens));
        if let Some(ref cev) = turn.causation_event_id {
            attrs.insert("causation_event_id".into(), json!(cev));
        }

        let status = match turn.state {
            TurnState::Completed => SpanStatus::Ok,
            TurnState::Aborted | TurnState::Uncertain => SpanStatus::Error,
            _ => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id,
            parent_span_id: Some(parent_id),
            name: format!("turn.{}", turn.runner_kind.as_str()),
            kind: "desk_turn".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status,
            attributes: attrs,
        });
    }

    // 3. Draft-before-send action cards.
    for draft in &input.drafts {
        let start_ns = rfc3339_to_unix_nanos(&draft.created_at).unwrap_or(0);
        let end_ns = rfc3339_to_unix_nanos(&draft.updated_at)
            .unwrap_or(start_ns)
            .max(start_ns);
        bump(start_ns);
        bump(end_ns);

        let parent_id = draft
            .source_turn_id
            .as_deref()
            .and_then(|tid| turn_span_by_id.get(tid))
            .cloned()
            .unwrap_or_else(|| root_span_id.clone());
        let span_id = deterministic_span_id(&format!("drf:{}", draft.draft_id));

        let mut attrs = BTreeMap::new();
        attrs.insert("draft_id".into(), json!(draft.draft_id));
        attrs.insert("connector".into(), json!(draft.connector.as_str()));
        attrs.insert("action_kind".into(), json!(draft.action_kind));
        attrs.insert("risk_class".into(), json!(draft.risk_class.as_u8()));
        attrs.insert("state".into(), json!(draft.state.as_str()));
        attrs.insert("revision".into(), json!(draft.revision));
        attrs.insert(
            "target_summary".into(),
            json!(redact_secrets(&draft.target_summary)),
        );
        if let Some(ref art) = draft.delivery_artifact_id {
            attrs.insert("delivery_artifact_id".into(), json!(art));
        }
        if let Some(ref tid) = draft.task_id {
            attrs.insert("task_id".into(), json!(tid));
        }

        let status = match draft.state {
            DraftState::Sent | DraftState::Approved => SpanStatus::Ok,
            DraftState::Failed | DraftState::SendUncertain | DraftState::Rejected => {
                SpanStatus::Error
            }
            _ => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id,
            parent_span_id: Some(parent_id),
            name: format!("draft.{}.{}", draft.connector.as_str(), draft.action_kind),
            kind: "draft_action".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status,
            attributes: attrs,
        });
    }

    // 4. Watches & watch evaluations.
    let mut watch_span_by_id: BTreeMap<String, String> = BTreeMap::new();
    for watch in &input.watches {
        max_depth = max_depth.max(watch.causal_depth);
        let start_ns = rfc3339_to_unix_nanos(&watch.created_at).unwrap_or(0);
        let end_ns = watch
            .last_triggered_at
            .as_deref()
            .and_then(rfc3339_to_unix_nanos)
            .or_else(|| {
                watch
                    .last_checked_at
                    .as_deref()
                    .and_then(rfc3339_to_unix_nanos)
            })
            .unwrap_or(start_ns)
            .max(start_ns);
        bump(start_ns);
        bump(end_ns);

        let parent_id = watch
            .source_turn_id
            .as_deref()
            .and_then(|tid| turn_span_by_id.get(tid))
            .cloned()
            .unwrap_or_else(|| root_span_id.clone());
        let span_id = deterministic_span_id(&format!("wtc:{}", watch.watch_id));
        watch_span_by_id.insert(watch.watch_id.clone(), span_id.clone());

        let mut attrs = BTreeMap::new();
        attrs.insert("watch_id".into(), json!(watch.watch_id));
        attrs.insert("label".into(), json!(redact_secrets(&watch.label)));
        attrs.insert("probe_kind".into(), json!(watch.probe_kind.as_str()));
        attrs.insert("state".into(), json!(watch.state.as_str()));
        attrs.insert("trigger_count".into(), json!(watch.trigger_count));
        attrs.insert("causal_depth".into(), json!(watch.causal_depth));
        if let Some(ref tid) = watch.task_id {
            attrs.insert("task_id".into(), json!(tid));
        }

        let status = match watch.state.as_str() {
            "triggered" | "armed" | "cooling_down" => SpanStatus::Ok,
            "failed_backoff" => SpanStatus::Error,
            _ => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id,
            parent_span_id: Some(parent_id),
            name: format!("watch.{}", watch.probe_kind.as_str()),
            kind: "watch".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status,
            attributes: attrs,
        });
    }

    for eval in &input.watch_evaluations {
        let end_ns = rfc3339_to_unix_nanos(&eval.evaluated_at).unwrap_or(0);
        let dur_ms = eval.duration_ms.max(0) as u64;
        let start_ns = end_ns.saturating_sub(dur_ms.saturating_mul(1_000_000));
        bump(start_ns);
        bump(end_ns);
        let parent_id = watch_span_by_id
            .get(&eval.watch_id)
            .cloned()
            .unwrap_or_else(|| root_span_id.clone());
        let mut attrs = BTreeMap::new();
        attrs.insert("watch_id".into(), json!(eval.watch_id));
        attrs.insert("outcome".into(), json!(eval.outcome.as_str()));
        if let Some(ref art) = eval.artifact_id {
            attrs.insert("artifact_id".into(), json!(art));
        }
        if let Some(ref tev) = eval.trigger_event_id {
            attrs.insert("trigger_event_id".into(), json!(tev));
        }
        let status = match eval.outcome {
            WatchEvalOutcome::Triggered | WatchEvalOutcome::NotMet | WatchEvalOutcome::Snoozed => {
                SpanStatus::Ok
            }
            WatchEvalOutcome::Error => SpanStatus::Error,
            WatchEvalOutcome::Expired => SpanStatus::Unset,
        };
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("wev:{}:{}", eval.watch_id, eval.eval_id)),
            parent_span_id: Some(parent_id),
            name: format!("watch.eval.{}", eval.outcome.as_str()),
            kind: "watch_evaluation".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: dur_ms,
            status,
            attributes: attrs,
        });
    }

    // 5. Decisions linked to correlated tasks.
    for dec in &input.decisions {
        let start_ns = rfc3339_to_unix_nanos(&dec.opened_at).unwrap_or(0);
        let end_ns = dec
            .resolved_at
            .as_deref()
            .and_then(rfc3339_to_unix_nanos)
            .unwrap_or(start_ns)
            .max(start_ns);
        bump(start_ns);
        bump(end_ns);
        let mut attrs = BTreeMap::new();
        attrs.insert("decision_id".into(), json!(dec.id));
        attrs.insert("kind".into(), json!(dec.kind));
        attrs.insert("class".into(), json!(dec.class));
        attrs.insert("state".into(), json!(dec.state.as_str()));
        if let Some(ref tid) = dec.task_id {
            attrs.insert("task_id".into(), json!(tid));
        }
        if !dec.answer.is_empty() {
            attrs.insert("answer".into(), json!(redact_secrets(&dec.answer)));
        }
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("dec:{}", dec.id)),
            parent_span_id: Some(root_span_id.clone()),
            name: format!("decision.{}", dec.kind),
            kind: "decision".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: duration_ms_between(start_ns, end_ns),
            status: if dec.state.as_str() == "answered" {
                SpanStatus::Ok
            } else {
                SpanStatus::Unset
            },
            attributes: attrs,
        });
    }

    // 6. Linked task sub-traces re-parented under this causal trace's trace_id.
    let mut seen_artifacts: std::collections::BTreeSet<String> = std::collections::BTreeSet::new();
    for task_in in &input.tasks {
        let sub = build_task_trace(task_in);
        for mut span in sub.spans {
            span.trace_id = trace_id.clone();
            if span.parent_span_id.is_none() {
                span.parent_span_id = Some(root_span_id.clone());
            }
            if let Some(art_id) = span.attributes.get("artifact_id").and_then(Value::as_str) {
                seen_artifacts.insert(art_id.to_string());
            }
            bump(span.start_time_unix_nano);
            bump(span.end_time_unix_nano);
            children.push(span);
        }
    }

    // 7. Standalone evidence artifacts (e.g. external_delivery or watch_probe receipts not on a task).
    for art in &input.artifacts {
        if seen_artifacts.contains(&art.artifact_id) {
            continue;
        }
        let end_ns = rfc3339_to_unix_nanos(&art.recorded_at).unwrap_or(0);
        let dur_ms = art.duration_ms.max(0) as u64;
        let start_ns = end_ns.saturating_sub(dur_ms.saturating_mul(1_000_000));
        bump(start_ns);
        bump(end_ns);
        let mut attrs = BTreeMap::new();
        attrs.insert("artifact_id".into(), json!(art.artifact_id));
        attrs.insert("artifact_kind".into(), json!(art.kind.as_str()));
        attrs.insert("command".into(), json!(redact_secrets(&art.command)));
        attrs.insert("passed".into(), json!(art.passed));
        attrs.insert("receipt_sha256".into(), json!(art.receipt_sha256));
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("art:{}", art.artifact_id)),
            parent_span_id: Some(root_span_id.clone()),
            name: format!("evidence.{}", art.kind.as_str()),
            kind: "evidence".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: end_ns,
            duration_ms: dur_ms,
            status: if art.passed {
                SpanStatus::Ok
            } else {
                SpanStatus::Error
            },
            attributes: attrs,
        });
    }

    // 8. Additional correlated events (e.g. skill.loaded, memory.proposal_created).
    for ev in &input.events {
        let start_ns = rfc3339_to_unix_nanos(&ev.created_at).unwrap_or(0);
        bump(start_ns);
        let mut attrs = BTreeMap::new();
        attrs.insert("event_id".into(), json!(ev.event_id));
        attrs.insert("entity_type".into(), json!(ev.entity_type));
        attrs.insert("entity_id".into(), json!(ev.entity_id));
        attrs.insert("actor".into(), json!(ev.actor));
        if let Some(obj) = redact_json_secrets(&ev.payload).as_object() {
            for (k, v) in obj {
                attrs.insert(k.clone(), v.clone());
            }
        }
        let parent_id = ev
            .payload
            .get("source_turn_id")
            .or_else(|| ev.payload.get("turn_id"))
            .and_then(Value::as_str)
            .and_then(|tid| turn_span_by_id.get(tid))
            .cloned()
            .unwrap_or_else(|| root_span_id.clone());
        children.push(TraceSpan {
            trace_id: trace_id.clone(),
            span_id: deterministic_span_id(&format!("cevt:{}", ev.event_id)),
            parent_span_id: Some(parent_id),
            name: ev.kind.clone(),
            kind: "event".to_string(),
            start_time_unix_nano: start_ns,
            end_time_unix_nano: start_ns,
            duration_ms: 0,
            status: SpanStatus::Ok,
            attributes: attrs,
        });
    }

    children.sort_by_key(|s| (s.start_time_unix_nano, s.span_id.clone()));

    let root_start = min_ns.unwrap_or(0);
    let root_end = max_ns.max(root_start);
    let has_error = children.iter().any(|s| s.status == SpanStatus::Error);
    let mut root_attrs = BTreeMap::new();
    root_attrs.insert("qm.root_correlation_id".into(), json!(corr));
    root_attrs.insert("qm.max_causal_depth".into(), json!(max_depth));
    root_attrs.insert("qm.turn_count".into(), json!(input.turns.len()));
    root_attrs.insert("qm.draft_count".into(), json!(input.drafts.len()));
    root_attrs.insert("qm.watch_count".into(), json!(input.watches.len()));
    root_attrs.insert("qm.task_count".into(), json!(input.tasks.len()));

    let root = TraceSpan {
        trace_id: trace_id.clone(),
        span_id: root_span_id,
        parent_span_id: None,
        name: "causal.root".to_string(),
        kind: "causal_root".to_string(),
        start_time_unix_nano: root_start,
        end_time_unix_nano: root_end,
        duration_ms: duration_ms_between(root_start, root_end),
        status: if has_error {
            SpanStatus::Error
        } else {
            SpanStatus::Ok
        },
        attributes: root_attrs,
    };

    let mut spans = Vec::with_capacity(children.len() + 1);
    spans.push(root);
    spans.extend(children);
    for span in &mut spans {
        redact_trace_attributes(&mut span.attributes);
    }
    let span_count = spans.len();

    CausalTrace {
        root_correlation_id: corr.to_string(),
        trace_id,
        span_count,
        max_causal_depth: max_depth,
        turn_count: input.turns.len(),
        draft_count: input.drafts.len(),
        watch_count: input.watches.len(),
        task_count: input.tasks.len(),
        spans,
    }
}

/// Renders a [`CausalTrace`] as newline-delimited JSON.
pub fn render_causal_trace_jsonl(trace: &CausalTrace) -> String {
    let mut out = String::new();
    for span in &trace.spans {
        if let Ok(line) = serde_json::to_string(span) {
            out.push_str(&line);
            out.push('\n');
        }
    }
    out
}

/// Renders a [`CausalTrace`] in OpenTelemetry OTLP/JSON format.
pub fn render_causal_trace_otel_json(trace: &CausalTrace) -> Value {
    let resource_attrs = vec![
        otel_kv("service.name", &json!("quartermaster.desk")),
        otel_kv("qm.root_correlation_id", &json!(trace.root_correlation_id)),
        otel_kv("qm.max_causal_depth", &json!(trace.max_causal_depth)),
    ];
    let otlp_spans: Vec<Value> = trace
        .spans
        .iter()
        .map(|s| {
            let attrs: Vec<Value> = s.attributes.iter().map(|(k, v)| otel_kv(k, v)).collect();
            let mut obj = json!({
                "traceId": s.trace_id,
                "spanId": s.span_id,
                "name": s.name,
                "kind": 1,
                "startTimeUnixNano": s.start_time_unix_nano.to_string(),
                "endTimeUnixNano": s.end_time_unix_nano.to_string(),
                "attributes": attrs,
                "status": { "code": s.status.otlp_code() }
            });
            if let Some(ref parent) = s.parent_span_id {
                obj["parentSpanId"] = json!(parent);
            }
            obj
        })
        .collect();

    json!({
        "resourceSpans": [{
            "resource": { "attributes": resource_attrs },
            "scopeSpans": [{
                "scope": {
                    "name": "quartermaster.causal_trace",
                    "version": "1.0.0"
                },
                "spans": otlp_spans
            }]
        }]
    })
}

/// Computes offline replay metrics for the desktop assistant (latency, token
/// budget, fast-path hit rate, and approval friction).
pub fn evaluate_assistant_replay(input: &AssistantReplayInput) -> AssistantReplayMetrics {
    let inputs_total = input.inputs.len();
    let operator_inputs = input
        .inputs
        .iter()
        .filter(|i| i.source == InputSource::Operator)
        .count();
    let automated_inputs = input
        .inputs
        .iter()
        .filter(|i| i.source == InputSource::Automated)
        .count();
    let uncertain_inputs = input
        .inputs
        .iter()
        .filter(|i| i.state.as_str() == "uncertain")
        .count();

    let turns_total = input.turns.len();
    let fast_path_turns = input
        .turns
        .iter()
        .filter(|t| t.runner_kind == RunnerKind::FastPath)
        .count();
    let fast_path_hit_rate = ratio(fast_path_turns, turns_total);

    let mut turn_latencies_ms: Vec<i64> = Vec::new();
    let mut model_turn_tokens: Vec<i64> = Vec::new();
    let mut total_input_tokens: i64 = 0;
    let mut total_output_tokens: i64 = 0;

    for turn in &input.turns {
        if let (Ok(s), Some(Ok(e))) = (
            parse_rfc3339_utc(&turn.started_at),
            turn.ended_at.as_deref().map(parse_rfc3339_utc),
        ) {
            if let Ok(dur) = e.duration_since(s) {
                turn_latencies_ms.push(dur.as_millis() as i64);
            }
        }
        total_input_tokens = total_input_tokens.saturating_add(turn.input_tokens.max(0));
        total_output_tokens = total_output_tokens.saturating_add(turn.output_tokens.max(0));
        if turn.runner_kind != RunnerKind::FastPath {
            let combined = turn
                .input_tokens
                .max(0)
                .saturating_add(turn.output_tokens.max(0));
            model_turn_tokens.push(combined);
        }
    }

    turn_latencies_ms.sort_unstable();
    model_turn_tokens.sort_unstable();
    let median_turn_latency_ms = percentile(&turn_latencies_ms, 50);
    let p95_turn_latency_ms = percentile(&turn_latencies_ms, 95);
    let avg_tokens_per_model_turn = if model_turn_tokens.is_empty() {
        0.0
    } else {
        let sum: i64 = model_turn_tokens.iter().sum();
        round4(sum as f64 / model_turn_tokens.len() as f64)
    };
    let p95_tokens_per_model_turn = percentile(&model_turn_tokens, 95);

    let drafts_total = input.drafts.len();
    let drafts_approved_or_sent = input
        .drafts
        .iter()
        .filter(|d| {
            matches!(
                d.state,
                DraftState::Approved | DraftState::Sending | DraftState::Sent
            )
        })
        .count();
    let drafts_rejected = input
        .drafts
        .iter()
        .filter(|d| d.state == DraftState::Rejected)
        .count();
    let drafts_expired = input
        .drafts
        .iter()
        .filter(|d| d.state == DraftState::Expired)
        .count();
    let drafts_pending = input
        .drafts
        .iter()
        .filter(|d| {
            matches!(
                d.state,
                DraftState::PendingReview | DraftState::SendUncertain
            )
        })
        .count();
    let drafts_canceled = input
        .drafts
        .iter()
        .filter(|d| d.state == DraftState::Canceled)
        .count();

    let resolved_drafts =
        drafts_approved_or_sent + drafts_rejected + drafts_expired + drafts_canceled;
    let draft_approval_rate = ratio(drafts_approved_or_sent, resolved_drafts);
    let approval_friction_rate = ratio(
        drafts_rejected + drafts_expired + drafts_canceled,
        resolved_drafts,
    );

    let mut approval_latencies: Vec<i64> = Vec::new();
    for d in &input.drafts {
        if let (Ok(c), Some(Ok(a))) = (
            parse_rfc3339_utc(&d.created_at),
            d.approved_at.as_deref().map(parse_rfc3339_utc),
        ) {
            if let Ok(dur) = a.duration_since(c) {
                approval_latencies.push(dur.as_secs() as i64);
            }
        }
    }
    approval_latencies.sort_unstable();
    let median_approval_latency_secs = percentile(&approval_latencies, 50);

    AssistantReplayMetrics {
        inputs_total,
        operator_inputs,
        automated_inputs,
        uncertain_inputs,
        turns_total,
        fast_path_turns,
        fast_path_hit_rate,
        median_turn_latency_ms,
        p95_turn_latency_ms,
        total_input_tokens,
        total_output_tokens,
        avg_tokens_per_model_turn,
        p95_tokens_per_model_turn,
        drafts_total,
        drafts_approved_or_sent,
        drafts_rejected,
        drafts_expired,
        drafts_pending,
        draft_approval_rate,
        approval_friction_rate,
        median_approval_latency_secs,
        watches_triggered: input.watches_triggered,
        memory_proposals_total: input.memory_proposals_total,
        memory_proposals_approved: input.memory_proposals_approved,
    }
}

/// Evaluates both the task corpus and assistant telemetry/turn/draft replay metrics.
pub fn evaluate_replay_corpus_with_assistant(
    inputs: &[TaskTraceInput],
    assistant: Option<&AssistantReplayInput>,
    generated_at: SystemTime,
) -> ReplayEvalReport {
    let mut report = evaluate_replay_corpus(inputs, generated_at);
    if let Some(a) = assistant {
        report.assistant_metrics = Some(evaluate_assistant_replay(a));
    }
    report
}

/// Replays one task's event/review/verdict/artifact/telemetry bundle into
/// structured metrics.
pub fn replay_task_metrics(input: &TaskTraceInput) -> TaskReplayMetrics {
    let mut events_sorted = input.events.clone();
    events_sorted.sort_by_key(|e| e.seq);

    // Determine primary worker (agent_kind, model) from earliest work dispatch,
    // falling back to any dispatch event or "unassigned".
    let work_dispatch = input
        .dispatches
        .iter()
        .find(|d| d.mode.as_str() == "work")
        .or_else(|| input.dispatches.first());
    let (primary_agent_kind, primary_model) = match work_dispatch {
        Some(d) => (
            if d.agent_kind.trim().is_empty() {
                "unknown".to_string()
            } else {
                d.agent_kind.clone()
            },
            d.model
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .unwrap_or("default")
                .to_string(),
        ),
        None => {
            // Fallback to first `task.dispatched` event if projection rows weren't passed.
            let from_ev = events_sorted
                .iter()
                .find(|e| e.kind == EVENT_TASK_DISPATCHED);
            match from_ev {
                Some(ev) => (
                    ev.payload
                        .get("agent_kind")
                        .and_then(Value::as_str)
                        .unwrap_or("unknown")
                        .to_string(),
                    ev.payload
                        .get("model")
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty())
                        .unwrap_or("default")
                        .to_string(),
                ),
                None => ("unassigned".to_string(), "default".to_string()),
            }
        }
    };

    let closed = input.task.status == TaskStatus::Closed;
    let verdict_kind = input
        .close_verdicts
        .first()
        .map(|v| v.kind.as_str().to_string())
        .or_else(|| {
            events_sorted
                .iter()
                .rev()
                .find(|e| e.kind == EVENT_TASK_CLOSED)
                .and_then(|e| e.payload.get("kind").and_then(Value::as_str))
                .map(ToString::to_string)
        });

    let mut rounds_sorted = input.review_rounds.clone();
    rounds_sorted.sort_by_key(|r| r.round);
    let review_rounds = rounds_sorted.len();

    let any_verify_failed = events_sorted.iter().any(|e| e.kind == EVENT_VERIFY_FAILED);
    let escalated = events_sorted
        .iter()
        .any(|e| e.kind == EVENT_REVIEW_ESCALATED);

    let first_pass_accepted = if let Some(r1) = rounds_sorted.first() {
        match r1.verdict.as_str() {
            REVIEW_VERDICT_CAN_MERGE => Some(true),
            "cannot_merge" => Some(false),
            _ => None,
        }
    } else if verdict_kind.as_deref() == Some(VERDICT_KIND_VERIFIED) {
        Some(!any_verify_failed)
    } else if any_verify_failed {
        Some(false)
    } else {
        None
    };

    // Gate and command receipt counts.
    let mut gate_runs = 0usize;
    let mut gate_passes = 0usize;
    let mut receipt_count = 0usize;
    let mut first_gate_passed: Option<bool> = None;

    if !input.evidence_artifacts.is_empty() {
        let mut arts = input.evidence_artifacts.clone();
        arts.sort_by(|a, b| a.recorded_at.cmp(&b.recorded_at));
        for a in &arts {
            match a.kind {
                EvidenceArtifactKind::ReviewGate => {
                    gate_runs += 1;
                    if a.passed {
                        gate_passes += 1;
                    }
                    if first_gate_passed.is_none() {
                        first_gate_passed = Some(a.passed);
                    }
                }
                EvidenceArtifactKind::CommandReceipt => {
                    receipt_count += 1;
                }
                EvidenceArtifactKind::ExternalDelivery | EvidenceArtifactKind::WatchProbe => {}
            }
        }
    } else {
        for ev in &events_sorted {
            match ev.kind.as_str() {
                EVENT_REVIEW_GATE_PASSED => {
                    gate_runs += 1;
                    gate_passes += 1;
                    if first_gate_passed.is_none() {
                        first_gate_passed = Some(true);
                    }
                }
                EVENT_REVIEW_GATE_FAILED => {
                    gate_runs += 1;
                    if first_gate_passed.is_none() {
                        first_gate_passed = Some(false);
                    }
                }
                EVENT_COMMAND_RECEIPT => {
                    receipt_count += 1;
                }
                _ => {}
            }
        }
    }

    let thrash_events_from_log = events_sorted
        .iter()
        .filter(|e| e.kind == EVENT_TASK_THRASHING)
        .count();
    let thrash_from_local = usize::from(
        input
            .hook_telemetry
            .as_ref()
            .is_some_and(|t| t.thrash_alert_emitted_at.is_some()),
    );
    let thrash_events = thrash_events_from_log.max(thrash_from_local);

    let mut dispatch_attempts = 0usize;
    let mut dispatch_retries = 0u32;
    let mut dispatch_failures = 0usize;
    for ev in &events_sorted {
        match ev.kind.as_str() {
            EVENT_TASK_DISPATCHED | EVENT_TASK_DISPATCH_ATTACHED => {
                dispatch_attempts += 1;
                if let Some(c) = ev
                    .payload
                    .get("retries")
                    .and_then(|r| r.get("count"))
                    .and_then(Value::as_u64)
                {
                    dispatch_retries = dispatch_retries.saturating_add(c as u32);
                }
            }
            EVENT_TASK_DISPATCH_FAILED => {
                dispatch_attempts += 1;
                dispatch_failures += 1;
                if let Some(c) = ev
                    .payload
                    .get("retries")
                    .and_then(|r| r.get("count"))
                    .and_then(Value::as_u64)
                {
                    dispatch_retries = dispatch_retries.saturating_add(c as u32);
                }
            }
            _ => {}
        }
    }
    if dispatch_attempts == 0 && !input.dispatches.is_empty() {
        dispatch_attempts = input.dispatches.len();
        dispatch_retries = input
            .dispatches
            .iter()
            .map(|d| d.retries.count)
            .fold(0u32, u32::saturating_add);
    }

    // Time to verify: earliest work dispatch (or created_at) -> closed_at (or verified verdict).
    let start_ts = events_sorted
        .iter()
        .find(|e| {
            e.kind == EVENT_TASK_DISPATCHED
                && e.payload.get("mode").and_then(Value::as_str) != Some("verify")
        })
        .and_then(|e| parse_rfc3339_utc(&e.created_at).ok())
        .or_else(|| parse_rfc3339_utc(&input.task.created_at).ok());
    let end_ts = input
        .close_verdicts
        .first()
        .and_then(|v| parse_rfc3339_utc(&v.verified_at).ok())
        .or_else(|| {
            input
                .task
                .closed_at
                .as_deref()
                .and_then(|s| parse_rfc3339_utc(s).ok())
        });
    let time_to_verify_secs = match (start_ts, end_ts) {
        (Some(s), Some(e)) => e.duration_since(s).ok().map(|d| d.as_secs() as i64),
        _ => None,
    };

    let candidate_count = input
        .candidate_runs
        .iter()
        .map(|r| r.candidate_count.max(0) as usize)
        .sum();

    // Suppress unused constant lint if EVENT_REVIEW_REQUESTED / EVENT_REVIEW_VERDICT are referenced later.
    let _ = (EVENT_REVIEW_REQUESTED, EVENT_REVIEW_VERDICT);

    TaskReplayMetrics {
        task_id: input.task.id.clone(),
        repo: input.task.repo.clone(),
        status: input.task.status,
        primary_agent_kind,
        primary_model,
        closed,
        verdict_kind,
        review_rounds,
        first_pass_accepted,
        gate_runs,
        gate_passes,
        gate_first_pass: first_gate_passed,
        receipt_count,
        thrash_events,
        thrashed: thrash_events > 0,
        dispatch_attempts,
        dispatch_retries,
        dispatch_failures,
        escalated,
        time_to_verify_secs,
        candidate_count,
    }
}

/// Evaluates an entire corpus of historical tasks into an aggregate
/// [`ReplayEvalReport`] with first-pass pass rates, thrash rates, latency
/// percentiles, and per-harness/model ROI tables.
pub fn evaluate_replay_corpus(
    inputs: &[TaskTraceInput],
    generated_at: SystemTime,
) -> ReplayEvalReport {
    let tasks: Vec<TaskReplayMetrics> = inputs.iter().map(replay_task_metrics).collect();
    let tasks_total = tasks.len();
    let tasks_closed = tasks.iter().filter(|t| t.closed).count();
    let verified_closes = tasks
        .iter()
        .filter(|t| t.verdict_kind.as_deref() == Some(VERDICT_KIND_VERIFIED))
        .count();
    let attested_closes = tasks
        .iter()
        .filter(|t| t.verdict_kind.as_deref() == Some(VERDICT_KIND_ATTESTED))
        .count();
    let operator_closes = tasks
        .iter()
        .filter(|t| t.verdict_kind.as_deref() == Some(VERDICT_KIND_OPERATOR))
        .count();

    let first_pass_evaluated = tasks
        .iter()
        .filter(|t| t.first_pass_accepted.is_some())
        .count();
    let first_pass_accepted = tasks
        .iter()
        .filter(|t| t.first_pass_accepted == Some(true))
        .count();
    let first_pass_rate = ratio(first_pass_accepted, first_pass_evaluated);

    let gate_evaluated = tasks.iter().filter(|t| t.gate_first_pass.is_some()).count();
    let gate_first_pass_ok = tasks
        .iter()
        .filter(|t| t.gate_first_pass == Some(true))
        .count();
    let gate_first_pass_rate = ratio(gate_first_pass_ok, gate_evaluated);

    let thrash_count = tasks.iter().filter(|t| t.thrashed).count();
    let thrash_rate = ratio(thrash_count, tasks_total);

    let dispatch_attempts_total: usize = tasks.iter().map(|t| t.dispatch_attempts).sum();
    let dispatch_with_retries: usize = tasks.iter().filter(|t| t.dispatch_retries > 0).count();
    let dispatch_failures_total: usize = tasks.iter().map(|t| t.dispatch_failures).sum();
    let dispatch_retry_rate = ratio(dispatch_with_retries, tasks_total);
    let dispatch_failure_rate = ratio(dispatch_failures_total, dispatch_attempts_total);

    let escalated_count = tasks.iter().filter(|t| t.escalated).count();
    let escalation_rate = ratio(escalated_count, first_pass_evaluated.max(tasks_total));

    let mut verify_durations: Vec<i64> =
        tasks.iter().filter_map(|t| t.time_to_verify_secs).collect();
    verify_durations.sort_unstable();
    let median_time_to_verify_secs = percentile(&verify_durations, 50);
    let p90_time_to_verify_secs = percentile(&verify_durations, 90);

    let reviewed_tasks: Vec<&TaskReplayMetrics> =
        tasks.iter().filter(|t| t.review_rounds > 0).collect();
    let avg_review_rounds = if reviewed_tasks.is_empty() {
        0.0
    } else {
        let sum: usize = reviewed_tasks.iter().map(|t| t.review_rounds).sum();
        round4(sum as f64 / reviewed_tasks.len() as f64)
    };

    let total_command_receipts = tasks.iter().map(|t| t.receipt_count).sum();
    let multi_candidate_tasks = tasks.iter().filter(|t| t.candidate_count > 0).count();

    // Group by (agent_kind, model) for ROI table.
    let mut by_am: BTreeMap<(String, String), Vec<&TaskReplayMetrics>> = BTreeMap::new();
    for t in &tasks {
        by_am
            .entry((t.primary_agent_kind.clone(), t.primary_model.clone()))
            .or_default()
            .push(t);
    }
    let mut by_agent_model: Vec<AgentModelRoi> = by_am
        .into_iter()
        .map(|((agent_kind, model), group)| {
            let worked = group.len();
            let closed = group.iter().filter(|t| t.closed).count();
            let verified = group
                .iter()
                .filter(|t| t.verdict_kind.as_deref() == Some(VERDICT_KIND_VERIFIED))
                .count();
            let fp_eval = group
                .iter()
                .filter(|t| t.first_pass_accepted.is_some())
                .count();
            let fp_ok = group
                .iter()
                .filter(|t| t.first_pass_accepted == Some(true))
                .count();
            let fp_rate = ratio(fp_ok, fp_eval);
            let tc = group.iter().filter(|t| t.thrashed).count();
            let tr = ratio(tc, worked);
            let dr = ratio(
                group.iter().filter(|t| t.dispatch_retries > 0).count(),
                worked,
            );
            let mut durs: Vec<i64> = group.iter().filter_map(|t| t.time_to_verify_secs).collect();
            durs.sort_unstable();
            let med = percentile(&durs, 50);
            let rev_subset: Vec<&&TaskReplayMetrics> =
                group.iter().filter(|t| t.review_rounds > 0).collect();
            let avg_rr = if rev_subset.is_empty() {
                0.0
            } else {
                let sum: usize = rev_subset.iter().map(|t| t.review_rounds).sum();
                round4(sum as f64 / rev_subset.len() as f64)
            };
            let completion_rate = ratio(closed, worked);
            let effective_quality = if fp_eval > 0 {
                fp_rate
            } else {
                completion_rate
            };
            let extra_rounds = (avg_rr - 1.0).max(0.0);
            let roi = round4((effective_quality * completion_rate) / (1.0 + tr + extra_rounds));

            AgentModelRoi {
                agent_kind,
                model,
                tasks_worked: worked,
                tasks_closed: closed,
                verified_closes: verified,
                first_pass_evaluated: fp_eval,
                first_pass_accepted: fp_ok,
                first_pass_rate: fp_rate,
                thrash_count: tc,
                thrash_rate: tr,
                dispatch_retry_rate: dr,
                median_time_to_verify_secs: med,
                avg_review_rounds: avg_rr,
                roi_score: roi,
            }
        })
        .collect();
    by_agent_model.sort_by(|a, b| {
        b.roi_score
            .total_cmp(&a.roi_score)
            .then_with(|| b.tasks_worked.cmp(&a.tasks_worked))
            .then_with(|| a.agent_kind.cmp(&b.agent_kind))
            .then_with(|| a.model.cmp(&b.model))
    });

    // Group by repo.
    let mut by_r: BTreeMap<String, Vec<&TaskReplayMetrics>> = BTreeMap::new();
    for t in &tasks {
        let key = t
            .repo
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or("(none)")
            .to_string();
        by_r.entry(key).or_default().push(t);
    }
    let by_repo: Vec<RepoEvalSummary> = by_r
        .into_iter()
        .map(|(repo, group)| {
            let total = group.len();
            let closed = group.iter().filter(|t| t.closed).count();
            let fp_eval = group
                .iter()
                .filter(|t| t.first_pass_accepted.is_some())
                .count();
            let fp_ok = group
                .iter()
                .filter(|t| t.first_pass_accepted == Some(true))
                .count();
            let tc = group.iter().filter(|t| t.thrashed).count();
            let mut durs: Vec<i64> = group.iter().filter_map(|t| t.time_to_verify_secs).collect();
            durs.sort_unstable();
            RepoEvalSummary {
                repo,
                tasks_total: total,
                tasks_closed: closed,
                first_pass_rate: ratio(fp_ok, fp_eval),
                thrash_rate: ratio(tc, total),
                median_time_to_verify_secs: percentile(&durs, 50),
            }
        })
        .collect();

    ReplayEvalReport {
        generated_at: format_system_time_rfc3339(generated_at),
        tasks_total,
        tasks_closed,
        verified_closes,
        attested_closes,
        operator_closes,
        first_pass_evaluated,
        first_pass_accepted,
        first_pass_rate,
        gate_evaluated,
        gate_first_pass_rate,
        thrash_count,
        thrash_rate,
        dispatch_attempts_total,
        dispatch_retry_rate,
        dispatch_failure_rate,
        escalation_rate,
        median_time_to_verify_secs,
        p90_time_to_verify_secs,
        avg_review_rounds,
        total_command_receipts,
        multi_candidate_tasks,
        by_agent_model,
        by_repo,
        tasks,
        assistant_metrics: None,
    }
}

fn ratio(num: usize, den: usize) -> f64 {
    if den == 0 {
        0.0
    } else {
        round4(num as f64 / den as f64)
    }
}

fn round4(v: f64) -> f64 {
    (v * 10_000.0).round() / 10_000.0
}

fn percentile(sorted: &[i64], p: usize) -> Option<i64> {
    if sorted.is_empty() {
        return None;
    }
    let idx = ((sorted.len() - 1) * p) / 100;
    Some(sorted[idx])
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use crate::prime::DispatchMode;
    use crate::review::{
        ReviewRound, ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_VERIFIED_CLOSED,
    };
    use crate::state::{ReviewVerdict, VerdictKind};
    use crate::telemetry::ToolCallFingerprint;

    use super::*;

    fn sample_trace_input(
        id: &str,
        agent: &str,
        model: &str,
        first_pass: bool,
        thrashed: bool,
    ) -> TaskTraceInput {
        let mut events = vec![
            Event {
                seq: 1,
                event_id: "evt-000000000001".to_string(),
                schema_v: 1,
                kind: EVENT_TASK_DISPATCHED.to_string(),
                entity_type: "task".to_string(),
                entity_id: id.to_string(),
                actor: agent.to_string(),
                payload: json!({
                    "agent_kind": agent,
                    "model": model,
                    "mode": "work",
                    "retries": { "count": if thrashed { 2 } else { 0 } }
                }),
                created_at: "2026-12-25T10:00:00Z".to_string(),
            },
            Event {
                seq: 3,
                event_id: "evt-000000000003".to_string(),
                schema_v: 1,
                kind: EVENT_TASK_CLOSED.to_string(),
                entity_type: "task".to_string(),
                entity_id: id.to_string(),
                actor: "reviewer:codex".to_string(),
                payload: json!({
                    "verdict_id": "vrd-000000000001",
                    "kind": VERDICT_KIND_VERIFIED,
                }),
                created_at: "2026-12-25T10:20:00Z".to_string(),
            },
        ];
        if thrashed {
            events.push(Event {
                seq: 2,
                event_id: "evt-000000000002".to_string(),
                schema_v: 1,
                kind: EVENT_TASK_THRASHING.to_string(),
                entity_type: "task".to_string(),
                entity_id: id.to_string(),
                actor: "loop-guard".to_string(),
                payload: json!({
                    "reason_code": "repeated_tool_call",
                    "summary": "repeated Bash 5 times",
                    "tool_calls_total": 12,
                    "consecutive_failures": 5,
                }),
                created_at: "2026-12-25T10:10:00Z".to_string(),
            });
        }

        let mut rounds = vec![ReviewRound {
            id: 1,
            task_id: id.to_string(),
            round: 1,
            head_sha: "a".repeat(40),
            pr_url: String::new(),
            reviewer_task_id: String::new(),
            reviewer_role: "reviewer".to_string(),
            matched_security_paths: Vec::new(),
            requested_at: "2026-12-25T10:15:00Z".to_string(),
            requested_by: "operator".to_string(),
            verdict: if first_pass {
                ReviewVerdict::CanMerge
            } else {
                ReviewVerdict::CannotMerge
            },
            summary: if first_pass { "lgtm" } else { "fix tests" }.to_string(),
            findings: Vec::new(),
            later_items: Vec::new(),
            verdict_at: Some("2026-12-25T10:20:00Z".to_string()),
            verdict_by: "reviewer:codex:r1".to_string(),
            routed_at: Some("2026-12-25T10:20:00Z".to_string()),
            route_result: if first_pass {
                ROUTE_RESULT_VERIFIED_CLOSED.to_string()
            } else {
                ROUTE_RESULT_CHANGES_REQUESTED.to_string()
            },
            question: None,
        }];
        if !first_pass {
            rounds.push(ReviewRound {
                id: 2,
                task_id: id.to_string(),
                round: 2,
                head_sha: "b".repeat(40),
                pr_url: String::new(),
                reviewer_task_id: String::new(),
                reviewer_role: "reviewer".to_string(),
                matched_security_paths: Vec::new(),
                requested_at: "2026-12-25T10:25:00Z".to_string(),
                requested_by: "operator".to_string(),
                verdict: ReviewVerdict::CanMerge,
                summary: "fixed".to_string(),
                findings: Vec::new(),
                later_items: Vec::new(),
                verdict_at: Some("2026-12-25T10:30:00Z".to_string()),
                verdict_by: "reviewer:codex:r2".to_string(),
                routed_at: Some("2026-12-25T10:30:00Z".to_string()),
                route_result: ROUTE_RESULT_VERIFIED_CLOSED.to_string(),
                question: None,
            });
        }

        let mut tel = TaskTelemetryState::new(id, UNIX_EPOCH + Duration::from_secs(1_798_193_100));
        tel.tool_calls_total = 4;
        tel.sliding_window.push(ToolCallFingerprint {
            hash: 42,
            tool: "Bash".to_string(),
            target: "cargo test".to_string(),
            failed: false,
        });

        TaskTraceInput {
            task: TraceTaskInfo {
                id: id.to_string(),
                title: format!("Task {id}"),
                status: TaskStatus::Closed,
                priority: 1,
                repo: Some("herdr-quartermaster".to_string()),
                created_at: "2026-12-25T09:55:00Z".to_string(),
                closed_at: Some("2026-12-25T10:20:00Z".to_string()),
            },
            events,
            dispatches: vec![DispatchRecord {
                task_id: id.to_string(),
                event_id: "evt-000000000001".to_string(),
                dispatched_at: "2026-12-25T10:00:00Z".to_string(),
                actor: agent.to_string(),
                agent_name: id.to_string(),
                agent_kind: agent.to_string(),
                model: Some(model.to_string()),
                mode: DispatchMode::Work,
                workspace_id: "w1".to_string(),
                pane_id: "w1:p1".to_string(),
                tab_id: None,
                worktree_path: "/tmp/wt".to_string(),
                branch: format!("tj/{id}"),
                claim_fencing: 1,
                retries: Default::default(),
            }],
            review_rounds: rounds,
            close_verdicts: vec![CloseVerdict {
                id: "vrd-000000000001".to_string(),
                task_id: id.to_string(),
                kind: VerdictKind::Verified,
                actor: "reviewer:codex".to_string(),
                reason: "verified".to_string(),
                evidence: json!({}),
                verified_at: "2026-12-25T10:20:00Z".to_string(),
            }],
            evidence_artifacts: vec![EvidenceArtifact {
                artifact_id: "art-000000000001".to_string(),
                task_id: id.to_string(),
                kind: EvidenceArtifactKind::CommandReceipt,
                gate_name: String::new(),
                head_sha: "a".repeat(40),
                command: "cargo test".to_string(),
                argv: vec!["cargo".to_string(), "test".to_string()],
                exit_code: 0,
                passed: true,
                stdout_sha256: "0".repeat(64),
                stderr_sha256: "0".repeat(64),
                output_snippet: "ok".to_string(),
                duration_ms: 500,
                actor: agent.to_string(),
                review_round: None,
                cwd: "/tmp/wt".to_string(),
                receipt_sha256: "1".repeat(64),
                event_id: "evt-000000000004".to_string(),
                recorded_at: "2026-12-25T10:12:00Z".to_string(),
            }],
            candidate_runs: Vec::new(),
            hook_telemetry: Some(tel),
        }
    }

    #[test]
    fn builds_otel_and_jsonl_task_trace_with_telemetry_and_artifacts() {
        let input = sample_trace_input("t-trc001", "claude", "opus", true, false);
        let trace = build_task_trace(&input);
        assert_eq!(trace.trace_id.len(), 32);
        assert_eq!(trace.spans[0].name, "task.lifecycle");
        assert!(trace.spans.iter().any(|s| s.name == "dispatch.work"));
        assert!(trace
            .spans
            .iter()
            .any(|s| s.name == "evidence.command_receipt"));
        assert!(trace.spans.iter().any(|s| s.name == "review.round.1"));
        assert!(trace.spans.iter().any(|s| s.name == "hook.telemetry"));
        assert!(trace.spans.iter().any(|s| s.name == "hook.tool.Bash"));

        let jsonl = render_trace_jsonl(&trace);
        let lines: Vec<&str> = jsonl.lines().collect();
        assert_eq!(lines.len(), trace.spans.len());
        for line in lines {
            let v: Value = serde_json::from_str(line).unwrap();
            assert_eq!(v["trace_id"], trace.trace_id);
        }

        let otel = render_trace_otel_json(&trace);
        let otel_spans = otel["resourceSpans"][0]["scopeSpans"][0]["spans"]
            .as_array()
            .unwrap();
        assert_eq!(otel_spans.len(), trace.spans.len());
        assert_eq!(otel_spans[0]["traceId"], trace.trace_id);
    }

    #[test]
    fn replay_eval_harness_computes_first_pass_thrash_and_model_roi() {
        let corpus = vec![
            sample_trace_input("t-ev0001", "claude", "opus", true, false),
            sample_trace_input("t-ev0002", "codex", "gpt-5", false, true),
        ];
        let report =
            evaluate_replay_corpus(&corpus, UNIX_EPOCH + Duration::from_secs(1_798_200_000));
        assert_eq!(report.tasks_total, 2);
        assert_eq!(report.tasks_closed, 2);
        assert_eq!(report.verified_closes, 2);
        assert_eq!(report.first_pass_evaluated, 2);
        assert_eq!(report.first_pass_accepted, 1);
        assert!((report.first_pass_rate - 0.5).abs() < 1e-6);
        assert_eq!(report.thrash_count, 1);
        assert!((report.thrash_rate - 0.5).abs() < 1e-6);
        assert_eq!(report.total_command_receipts, 2);
        assert_eq!(report.median_time_to_verify_secs, Some(1200));
        assert_eq!(report.by_agent_model.len(), 2);
        // claude/opus (100% first-pass, 0% thrash) must outrank codex/gpt-5 (0% first-pass, 100% thrash).
        assert_eq!(report.by_agent_model[0].agent_kind, "claude");
        assert!((report.by_agent_model[0].roi_score - 1.0).abs() < 1e-6);
        assert_eq!(report.by_agent_model[1].agent_kind, "codex");
        assert!((report.by_agent_model[1].roi_score - 0.0).abs() < 1e-6);
    }

    #[test]
    fn causal_trace_redacts_secrets_across_json_otel_and_jsonl() {
        let bearer_inp = "Bearer inp_secret_tok_987654321";
        let sess_inp = format!("qm_sess_{}", "aa".repeat(32));
        let bearer_dec = "Bearer dec_secret_tok_123456789";
        let sess_dec = format!("qm_sess_{}", "bb".repeat(32));
        let bearer_ev = "Bearer ev_secret_tok_555666777";
        let sess_ev = format!("qm_sess_{}", "cc".repeat(32));
        let bearer_draft = "Bearer drf_secret_tok_111222333";
        let bearer_watch = "Bearer wtc_secret_tok_444555666";
        let bearer_art = "Bearer art_secret_tok_777888999";

        // Place a Bearer token crossing char 120 so truncation-before-redaction would leak its prefix.
        let padded_input = format!("{} {bearer_inp} {sess_inp}", "x".repeat(108));

        let input = CausalTraceInput {
            root_correlation_id: "corr-redact-01".to_string(),
            inputs: vec![DeskInput {
                input_id: "inp-redact-01".to_string(),
                thread_id: "thr-01".to_string(),
                client_id: "test".to_string(),
                source: InputSource::Operator,
                mode: crate::assistant::InputMode::Normal,
                lane: "main".to_string(),
                state: crate::assistant::InputState::Completed,
                text_body: padded_input,
                reply_to: None,
                attachment_ids: Vec::new(),
                payload_sha256: "0".repeat(64),
                turn_id: Some("trn-redact-01".to_string()),
                reconcile_note: String::new(),
                causation_event_id: None,
                root_correlation_id: "corr-redact-01".to_string(),
                causal_depth: 0,
                admitted_at: "2026-12-26T10:00:00Z".to_string(),
                started_at: Some("2026-12-26T10:00:01Z".to_string()),
                ended_at: Some("2026-12-26T10:00:02Z".to_string()),
                updated_at: "2026-12-26T10:00:02Z".to_string(),
            }],
            turns: vec![DeskTurn {
                turn_id: "trn-redact-01".to_string(),
                thread_id: "thr-01".to_string(),
                lane: "main".to_string(),
                lane_epoch: 1,
                runner_kind: RunnerKind::Agy,
                model: "test-model".to_string(),
                runner_session_id: String::new(),
                state: TurnState::Completed,
                assistant_text: "done".to_string(),
                tool_summary: json!([]),
                input_tokens: 450,
                output_tokens: 120,
                causation_event_id: None,
                root_correlation_id: "corr-redact-01".to_string(),
                causal_depth: 0,
                started_at: "2026-12-26T10:00:01Z".to_string(),
                ended_at: Some("2026-12-26T10:00:02Z".to_string()),
            }],
            drafts: vec![DraftAction {
                draft_id: "drf-000000000001".to_string(),
                connector: crate::drafts::DraftConnector::Slack,
                action_kind: "post_message".to_string(),
                risk_class: crate::drafts::PolicyClass::Class5,
                state: DraftState::PendingReview,
                revision: 1,
                target_summary: format!("#sec {bearer_draft}"),
                payload_json: json!({}),
                payload_sha256: "0".repeat(64),
                rationale: "test".to_string(),
                source_turn_id: Some("trn-redact-01".to_string()),
                task_id: None,
                approved_by: String::new(),
                approved_via: String::new(),
                approved_digest: String::new(),
                approved_at: None,
                webauthn_challenge_id: String::new(),
                send_fencing: 0,
                attempt_started_at: None,
                delivery_artifact_id: None,
                error_detail: String::new(),
                expires_at: "2026-12-27T10:00:00Z".to_string(),
                created_at: "2026-12-26T10:00:02Z".to_string(),
                updated_at: "2026-12-26T10:00:02Z".to_string(),
            }],
            watches: vec![WatchRecord {
                watch_id: "wtc-000000000001".to_string(),
                label: format!("watch {bearer_watch}"),
                probe_kind: crate::watches::WatchProbeKind::Http,
                probe_spec_json: json!({}),
                on_trigger: crate::watches::WatchOnTrigger::NotifyOnly,
                state: crate::watches::WatchState::Armed,
                interval_secs: 60,
                max_triggers: Some(1),
                trigger_count: 0,
                consecutive_failures: 0,
                last_error: String::new(),
                wake_window: None,
                cursor_json: json!({}),
                eval_fencing: 0,
                last_checked_at: None,
                last_triggered_at: None,
                next_check_at: "2026-12-26T10:01:00Z".to_string(),
                snoozed_until: None,
                expires_at: None,
                task_id: None,
                source_turn_id: Some("trn-redact-01".to_string()),
                root_correlation_id: "corr-redact-01".to_string(),
                causal_depth: 1,
                created_at: "2026-12-26T10:00:02Z".to_string(),
                updated_at: "2026-12-26T10:00:02Z".to_string(),
            }],
            watch_evaluations: Vec::new(),
            decisions: vec![Decision {
                id: "dec-000000000001".to_string(),
                kind: "needs_me".to_string(),
                task_id: None,
                task_status: None,
                subject: "auth check".to_string(),
                class: 1,
                question: "proceed?".to_string(),
                state: crate::state::DecisionState::Answered,
                answer: format!("use {bearer_dec} and {sess_dec}"),
                answered_by: "operator".to_string(),
                via: "desk".to_string(),
                opened_at: "2026-12-26T10:00:02Z".to_string(),
                resolved_at: Some("2026-12-26T10:00:03Z".to_string()),
                deadline_fired_at: None,
                deadline_outcome: String::new(),
                deadline_canceled_at: None,
                deadline_canceled_by: String::new(),
            }],
            tasks: Vec::new(),
            artifacts: vec![EvidenceArtifact {
                artifact_id: "art-000000000001".to_string(),
                task_id: String::new(),
                kind: EvidenceArtifactKind::WatchProbe,
                gate_name: String::new(),
                head_sha: String::new(),
                command: format!("curl -H 'Authorization: {bearer_art}' https://example.com"),
                argv: Vec::new(),
                exit_code: 0,
                passed: true,
                stdout_sha256: "0".repeat(64),
                stderr_sha256: "0".repeat(64),
                output_snippet: String::new(),
                duration_ms: 10,
                actor: "watch".to_string(),
                review_round: None,
                cwd: String::new(),
                receipt_sha256: "1".repeat(64),
                event_id: "evt-000000000001".to_string(),
                recorded_at: "2026-12-26T10:00:03Z".to_string(),
            }],
            events: vec![Event {
                seq: 1,
                event_id: "evt-000000000002".to_string(),
                schema_v: 1,
                kind: "skill.loaded".to_string(),
                entity_type: "skill".to_string(),
                entity_id: "pr-review".to_string(),
                actor: "operator".to_string(),
                payload: json!({
                    "source_turn_id": "trn-redact-01",
                    "api_key": "raw-api-key-value",
                    "nested": {
                        "header": format!("auth={bearer_ev}"),
                        "list": [format!("session={sess_ev}")]
                    }
                }),
                created_at: "2026-12-26T10:00:03Z".to_string(),
            }],
        };

        let trace = build_causal_trace(&input);
        let json_str = serde_json::to_string(&trace).unwrap();
        let otel_str = serde_json::to_string(&render_causal_trace_otel_json(&trace)).unwrap();
        let jsonl_str = render_causal_trace_jsonl(&trace);

        let forbidden = [
            "inp_secret_tok_987654321",
            "inp_secret",
            &sess_inp,
            "dec_secret_tok_123456789",
            &sess_dec,
            "ev_secret_tok_555666777",
            &sess_ev,
            "drf_secret_tok_111222333",
            "wtc_secret_tok_444555666",
            "art_secret_tok_777888999",
            "raw-api-key-value",
        ];

        for (label, body) in [
            ("json", &json_str),
            ("otel", &otel_str),
            ("jsonl", &jsonl_str),
        ] {
            for secret in &forbidden {
                assert!(
                    !body.contains(secret),
                    "{label} trace leaked secret {secret}: {body}"
                );
            }
        }

        // Numeric LLM token counts must be preserved on desk_turn spans.
        let turn_span = trace
            .spans
            .iter()
            .find(|s| s.kind == "desk_turn")
            .expect("desk_turn span");
        assert_eq!(turn_span.attributes.get("input_tokens"), Some(&json!(450)));
        assert_eq!(turn_span.attributes.get("output_tokens"), Some(&json!(120)));
    }
}
