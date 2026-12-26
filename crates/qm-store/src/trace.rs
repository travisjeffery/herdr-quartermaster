//! Read-only Postgres loaders for structured task traces and offline replay
//! evaluations (T3.3).

use std::collections::{BTreeMap, BTreeSet};
use std::time::SystemTime;

use qm_core::{
    format_system_time_rfc3339, redact_secrets, require_task_id, AssistantReplayInput,
    CandidateRun, CausalCorrelationSummary, CausalTraceInput, CloseVerdict, Decision, DeskInput,
    DeskTurn, DispatchMode, DispatchRecord, DispatchRetrySummary, DomainError, DraftAction, Event,
    EvidenceArtifact, EvidenceArtifactKind, ReviewFinding, ReviewRound, ReviewVerdict, TaskStatus,
    TaskTraceInput, TraceTaskInfo, VerdictKind, WatchEvaluationRecord, WatchRecord,
};
use serde_json::Value;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::assistant::{scan_input, scan_turn, SELECT_INPUT_COLS, SELECT_TURN_COLS};
use crate::candidates::load_candidate_runs_tx;
use crate::decisions::{scan_decision, SELECT_DECISION_COLS};
use crate::drafts::{scan_draft_row, SELECT_DRAFT_COLS};
use crate::error::StoreError;
use crate::store::Store;
use crate::submit::load_evidence_artifacts_tx;
use crate::watches::{scan_evaluation, scan_watch, SELECT_WATCH_COLS};
use crate::write::WriteStore;

impl Store {
    /// Loads all canonical database records for one task inside a single
    /// `READ ONLY REPEATABLE READ` snapshot so [`qm_core::build_task_trace`]
    /// can emit a consistent OTel/JSONL trace.
    pub async fn load_task_trace_input(&self, task_id: &str) -> Result<TaskTraceInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_trace_input(&mut client, task_id).await
    }

    /// Loads a corpus of historical tasks and all associated events, dispatches,
    /// review rounds, close verdicts, evidence artifacts, and candidate runs in
    /// one consistent `READ ONLY REPEATABLE READ` snapshot for offline replay
    /// evaluation (`quartermaster eval`).
    pub async fn load_replay_eval_corpus(
        &self,
        repo: Option<&str>,
        since: Option<SystemTime>,
        limit: i64,
    ) -> Result<Vec<TaskTraceInput>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_replay_eval_corpus(&mut client, repo, since, limit).await
    }

    /// Loads a unified causal provenance trace bundle rooted at `correlation_id`
    /// (also resolves `turn_id`, `input_id`, `draft_id`, `watch_id`, or `task_id`).
    pub async fn load_causal_trace_input(
        &self,
        correlation_id: &str,
    ) -> Result<CausalTraceInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_causal_trace_input(&mut client, correlation_id).await
    }

    /// Lists recent causal correlation roots for the Trace Explorer.
    pub async fn list_recent_causal_correlations(
        &self,
        limit: i64,
    ) -> Result<Vec<CausalCorrelationSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_recent_causal_correlations(&mut client, limit).await
    }

    /// Loads assistant turns, inputs, drafts, watch triggers, and memory proposal
    /// counts for `quartermaster-rs eval`.
    pub async fn load_assistant_eval_inputs(
        &self,
        since: Option<SystemTime>,
        limit: i64,
    ) -> Result<AssistantReplayInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_assistant_eval_inputs(&mut client, since, limit).await
    }
}

impl WriteStore {
    /// Loads a single task's trace input bundle (read-only snapshot).
    pub async fn load_task_trace_input(&self, task_id: &str) -> Result<TaskTraceInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_trace_input(&mut client, task_id).await
    }

    /// Loads a replay evaluation corpus (read-only snapshot).
    pub async fn load_replay_eval_corpus(
        &self,
        repo: Option<&str>,
        since: Option<SystemTime>,
        limit: i64,
    ) -> Result<Vec<TaskTraceInput>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_replay_eval_corpus(&mut client, repo, since, limit).await
    }

    /// Loads a unified causal provenance trace bundle rooted at `correlation_id`.
    pub async fn load_causal_trace_input(
        &self,
        correlation_id: &str,
    ) -> Result<CausalTraceInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_causal_trace_input(&mut client, correlation_id).await
    }

    /// Lists recent causal correlation roots.
    pub async fn list_recent_causal_correlations(
        &self,
        limit: i64,
    ) -> Result<Vec<CausalCorrelationSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_recent_causal_correlations(&mut client, limit).await
    }

    /// Loads assistant replay eval inputs.
    pub async fn load_assistant_eval_inputs(
        &self,
        since: Option<SystemTime>,
        limit: i64,
    ) -> Result<AssistantReplayInput, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_assistant_eval_inputs(&mut client, since, limit).await
    }
}

async fn fetch_task_trace_input(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<TaskTraceInput, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin load_task_trace_input transaction",
            source,
        })?;

    let row = tx
        .query_opt(
            "SELECT id, title, status, priority, repo, created_at, closed_at \
             FROM qm.tasks WHERE id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load task for trace",
            source,
        })?;
    let Some(row) = row else {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(task_id));
    };
    let task = scan_trace_task_info(&row)?;

    // Task events plus handoff message events mentioning this task.
    let event_rows = tx
        .query(
            "SELECT seq, event_id, schema_v, kind, entity_type, entity_id, actor, \
                    payload::text, created_at \
             FROM qm.events \
             WHERE (entity_type = 'task' AND entity_id = $1) \
                OR (entity_type = 'message' AND ( \
                        payload->>'to_task_id' = $1 \
                        OR payload->>'from_task_id' = $1 \
                        OR payload->>'picked_up_by_task' = $1 \
                    )) \
             ORDER BY seq ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load task events for trace",
            source,
        })?;
    let events: Vec<Event> = event_rows
        .iter()
        .map(scan_event_row)
        .collect::<Result<Vec<_>, _>>()?;

    let dispatches = load_task_dispatches_for_tasks_tx(&tx, std::slice::from_ref(&task_id))
        .await?
        .remove(&task_id)
        .unwrap_or_default();
    let review_rounds = load_review_rounds_for_tasks_tx(&tx, std::slice::from_ref(&task_id))
        .await?
        .remove(&task_id)
        .unwrap_or_default();
    let close_verdicts = load_close_verdicts_for_tasks_tx(&tx, std::slice::from_ref(&task_id))
        .await?
        .remove(&task_id)
        .unwrap_or_default();
    let evidence_artifacts = load_evidence_artifacts_tx(&tx, &task_id, None, 1000).await?;
    let candidate_runs = load_candidate_runs_tx(&tx, Some(&task_id), false, 50).await?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit load_task_trace_input transaction",
        source,
    })?;

    Ok(TaskTraceInput {
        task,
        events,
        dispatches,
        review_rounds,
        close_verdicts,
        evidence_artifacts,
        candidate_runs,
        hook_telemetry: None,
    })
}

async fn fetch_replay_eval_corpus(
    client: &mut deadpool_postgres::Object,
    repo: Option<&str>,
    since: Option<SystemTime>,
    limit: i64,
) -> Result<Vec<TaskTraceInput>, StoreError> {
    if limit < 0 {
        return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
    }
    let repo_filter = repo.map(str::trim).filter(|s| !s.is_empty());

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin load_replay_eval_corpus transaction",
            source,
        })?;

    let task_rows = match (repo_filter, since) {
        (Some(r), Some(s)) => {
            tx.query(
                "SELECT id, title, status, priority, repo, created_at, closed_at \
                 FROM qm.tasks \
                 WHERE task_kind = 'task' AND repo = $1 AND updated_at >= $2 \
                 ORDER BY updated_at DESC, id ASC \
                 LIMIT $3",
                &[&r, &s, &limit],
            )
            .await
        }
        (Some(r), None) => {
            tx.query(
                "SELECT id, title, status, priority, repo, created_at, closed_at \
                 FROM qm.tasks \
                 WHERE task_kind = 'task' AND repo = $1 \
                 ORDER BY updated_at DESC, id ASC \
                 LIMIT $2",
                &[&r, &limit],
            )
            .await
        }
        (None, Some(s)) => {
            tx.query(
                "SELECT id, title, status, priority, repo, created_at, closed_at \
                 FROM qm.tasks \
                 WHERE task_kind = 'task' AND updated_at >= $1 \
                 ORDER BY updated_at DESC, id ASC \
                 LIMIT $2",
                &[&s, &limit],
            )
            .await
        }
        (None, None) => {
            tx.query(
                "SELECT id, title, status, priority, repo, created_at, closed_at \
                 FROM qm.tasks \
                 WHERE task_kind = 'task' \
                 ORDER BY updated_at DESC, id ASC \
                 LIMIT $1",
                &[&limit],
            )
            .await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "list tasks for replay eval corpus",
        source,
    })?;

    if task_rows.is_empty() {
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit empty replay eval corpus transaction",
            source,
        })?;
        return Ok(Vec::new());
    }

    let mut tasks = Vec::with_capacity(task_rows.len());
    let mut task_ids = Vec::with_capacity(task_rows.len());
    for row in &task_rows {
        let t = scan_trace_task_info(row)?;
        task_ids.push(t.id.clone());
        tasks.push(t);
    }

    let event_rows = tx
        .query(
            "SELECT seq, event_id, schema_v, kind, entity_type, entity_id, actor, \
                    payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' AND entity_id = ANY($1) \
             ORDER BY seq ASC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "batch load task events for replay eval",
            source,
        })?;
    let mut events_by_task: BTreeMap<String, Vec<Event>> = BTreeMap::new();
    for r in &event_rows {
        let ev = scan_event_row(r)?;
        events_by_task
            .entry(ev.entity_id.clone())
            .or_default()
            .push(ev);
    }

    let mut dispatches_by_task = load_task_dispatches_for_tasks_tx(&tx, &task_ids).await?;
    let mut rounds_by_task = load_review_rounds_for_tasks_tx(&tx, &task_ids).await?;
    let mut verdicts_by_task = load_close_verdicts_for_tasks_tx(&tx, &task_ids).await?;
    let mut artifacts_by_task = load_artifacts_for_tasks_tx(&tx, &task_ids).await?;

    // Load candidate runs for corpus tasks.
    let mut cand_runs_by_task: BTreeMap<String, Vec<CandidateRun>> = BTreeMap::new();
    let all_runs = load_candidate_runs_tx(&tx, None, false, (task_ids.len() as i64) * 2).await?;
    for run in all_runs {
        if task_ids.iter().any(|id| id == &run.task_id) {
            cand_runs_by_task
                .entry(run.task_id.clone())
                .or_default()
                .push(run);
        }
    }

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit load_replay_eval_corpus transaction",
        source,
    })?;

    let mut corpus = Vec::with_capacity(tasks.len());
    for task in tasks {
        let tid = task.id.clone();
        corpus.push(TaskTraceInput {
            task,
            events: events_by_task.remove(&tid).unwrap_or_default(),
            dispatches: dispatches_by_task.remove(&tid).unwrap_or_default(),
            review_rounds: rounds_by_task.remove(&tid).unwrap_or_default(),
            close_verdicts: verdicts_by_task.remove(&tid).unwrap_or_default(),
            evidence_artifacts: artifacts_by_task.remove(&tid).unwrap_or_default(),
            candidate_runs: cand_runs_by_task.remove(&tid).unwrap_or_default(),
            hook_telemetry: None,
        });
    }
    Ok(corpus)
}

async fn load_task_dispatches_for_tasks_tx(
    tx: &Transaction<'_>,
    task_ids: &[String],
) -> Result<BTreeMap<String, Vec<DispatchRecord>>, StoreError> {
    let rows = tx
        .query(
            "SELECT task_id, event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM qm.task_dispatches \
             WHERE task_id = ANY($1) AND state <> 'failed' \
             ORDER BY dispatched_at ASC, event_seq ASC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load task dispatches for trace",
            source,
        })?;
    let mut map: BTreeMap<String, Vec<DispatchRecord>> = BTreeMap::new();
    for r in &rows {
        let ts: SystemTime = r.get(2);
        let mode_raw: String = r.get(7);
        let mode = if mode_raw == "verify" {
            DispatchMode::Verify
        } else {
            DispatchMode::Work
        };
        let retries_raw: String = r.get(14);
        let retries: DispatchRetrySummary = serde_json::from_str(&retries_raw).unwrap_or_default();
        let rec = DispatchRecord {
            task_id: r.get(0),
            event_id: r.get(1),
            dispatched_at: format_system_time_rfc3339(ts),
            actor: r.get(3),
            agent_name: r.get(4),
            agent_kind: r.get(5),
            model: r.get(6),
            mode,
            workspace_id: r.get(8),
            pane_id: r.get(9),
            tab_id: r.get(10),
            worktree_path: r.get(11),
            branch: r.get(12),
            claim_fencing: r.get(13),
            retries,
        };
        map.entry(rec.task_id.clone()).or_default().push(rec);
    }
    Ok(map)
}

async fn load_review_rounds_for_tasks_tx(
    tx: &Transaction<'_>,
    task_ids: &[String],
) -> Result<BTreeMap<String, Vec<ReviewRound>>, StoreError> {
    let rows = tx
        .query(
            "SELECT id, task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role, \
                    matched_security_paths, requested_at, requested_by, verdict, summary, \
                    findings_json::text, later_items, verdict_at, verdict_by, routed_at, route_result \
             FROM qm.review_rounds \
             WHERE task_id = ANY($1) \
             ORDER BY task_id ASC, round ASC, id ASC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load review rounds for trace",
            source,
        })?;
    let mut map: BTreeMap<String, Vec<ReviewRound>> = BTreeMap::new();
    for r in &rows {
        let req_at: SystemTime = r.get(8);
        let verdict_raw: String = r.get(10);
        let verdict = ReviewVerdict::parse(&verdict_raw)?;
        let findings_raw: String = r.get(12);
        let findings: Vec<ReviewFinding> = serde_json::from_str(&findings_raw).unwrap_or_default();
        let verdict_at: Option<SystemTime> = r.get(14);
        let routed_at: Option<SystemTime> = r.get(16);
        let rr = ReviewRound {
            id: r.get(0),
            task_id: r.get(1),
            round: r.get(2),
            head_sha: r.get(3),
            pr_url: r.get(4),
            reviewer_task_id: r.get(5),
            reviewer_role: r.get(6),
            matched_security_paths: r.get(7),
            requested_at: format_system_time_rfc3339(req_at),
            requested_by: r.get(9),
            verdict,
            summary: r.get(11),
            findings,
            later_items: r.get(13),
            verdict_at: verdict_at.map(format_system_time_rfc3339),
            verdict_by: r.get(15),
            routed_at: routed_at.map(format_system_time_rfc3339),
            route_result: r.get(17),
            question: None,
        };
        map.entry(rr.task_id.clone()).or_default().push(rr);
    }
    Ok(map)
}

async fn load_close_verdicts_for_tasks_tx(
    tx: &Transaction<'_>,
    task_ids: &[String],
) -> Result<BTreeMap<String, Vec<CloseVerdict>>, StoreError> {
    let rows = tx
        .query(
            "SELECT id, task_id, kind, actor, reason, evidence::text, verified_at \
             FROM qm.close_verdicts \
             WHERE task_id = ANY($1) \
             ORDER BY verified_at DESC, id DESC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load close verdicts for trace",
            source,
        })?;
    let mut map: BTreeMap<String, Vec<CloseVerdict>> = BTreeMap::new();
    for r in &rows {
        let kind_raw: String = r.get(2);
        let ev_raw: String = r.get(5);
        let evidence: Value = serde_json::from_str(&ev_raw).unwrap_or(Value::Null);
        let verified_at: SystemTime = r.get(6);
        let cv = CloseVerdict {
            id: r.get(0),
            task_id: r.get(1),
            kind: VerdictKind::parse(&kind_raw)?,
            actor: r.get(3),
            reason: r.get(4),
            evidence,
            verified_at: format_system_time_rfc3339(verified_at),
        };
        map.entry(cv.task_id.clone()).or_default().push(cv);
    }
    Ok(map)
}

async fn load_artifacts_for_tasks_tx(
    tx: &Transaction<'_>,
    task_ids: &[String],
) -> Result<BTreeMap<String, Vec<EvidenceArtifact>>, StoreError> {
    let rows = tx
        .query(
            "SELECT artifact_id, task_id, kind, gate_name, head_sha, command, \
                    argv_json::text, exit_code, passed, stdout_sha256, stderr_sha256, \
                    output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                    event_id, recorded_at \
             FROM qm.evidence_artifacts \
             WHERE task_id = ANY($1) \
             ORDER BY recorded_at ASC, artifact_id ASC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load evidence artifacts for replay eval",
            source,
        })?;
    let mut map: BTreeMap<String, Vec<EvidenceArtifact>> = BTreeMap::new();
    for r in &rows {
        let kind_raw: String = r.get(2);
        let argv_raw: String = r.get(6);
        let recorded_at: SystemTime = r.get(18);
        let task_id: Option<String> = r.get(1);
        let art = EvidenceArtifact {
            artifact_id: r.get(0),
            task_id: task_id.unwrap_or_default(),
            kind: EvidenceArtifactKind::parse(&kind_raw)?,
            gate_name: r.get(3),
            head_sha: r.get(4),
            command: r.get(5),
            argv: serde_json::from_str(&argv_raw).unwrap_or_default(),
            exit_code: r.get(7),
            passed: r.get(8),
            stdout_sha256: r.get(9),
            stderr_sha256: r.get(10),
            output_snippet: r.get(11),
            duration_ms: r.get(12),
            actor: r.get(13),
            review_round: r.get(14),
            cwd: r.get(15),
            receipt_sha256: r.get(16),
            event_id: r.get(17),
            recorded_at: format_system_time_rfc3339(recorded_at),
        };
        map.entry(art.task_id.clone()).or_default().push(art);
    }
    Ok(map)
}

fn scan_trace_task_info(row: &Row) -> Result<TraceTaskInfo, StoreError> {
    let status_raw: String = row.get(2);
    let created_at: SystemTime = row.get(5);
    let closed_at: Option<SystemTime> = row.get(6);
    Ok(TraceTaskInfo {
        id: row.get(0),
        title: row.get(1),
        status: TaskStatus::parse(&status_raw)?,
        priority: row.get(3),
        repo: row.get(4),
        created_at: format_system_time_rfc3339(created_at),
        closed_at: closed_at.map(format_system_time_rfc3339),
    })
}

fn scan_event_row(row: &Row) -> Result<Event, StoreError> {
    let raw_payload: String = row.get(7);
    let payload: Value = serde_json::from_str(&raw_payload).unwrap_or(Value::Null);
    let created_at: SystemTime = row.get(8);
    Ok(Event {
        seq: row.get(0),
        event_id: row.get(1),
        schema_v: row.get(2),
        kind: row.get(3),
        entity_type: row.get(4),
        entity_id: row.get(5),
        actor: row.get(6),
        payload,
        created_at: format_system_time_rfc3339(created_at),
    })
}

// ---------------------------------------------------------------------------
// Sprint 4: Unified Causal Provenance Trace & Assistant Replay Eval Loaders
// ---------------------------------------------------------------------------

async fn resolve_root_correlation_id_tx(
    tx: &Transaction<'_>,
    raw: &str,
) -> Result<String, StoreError> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput("correlation_id must not be empty".into()).into());
    }

    // 1. Direct match on root_correlation_id across inputs, turns, or watches.
    let direct: bool = tx
        .query_one(
            "SELECT EXISTS (SELECT 1 FROM qm.desk_inputs WHERE root_correlation_id = $1) \
                 OR EXISTS (SELECT 1 FROM qm.desk_turns WHERE root_correlation_id = $1) \
                 OR EXISTS (SELECT 1 FROM qm.watches WHERE root_correlation_id = $1)",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check direct root_correlation_id match",
            source,
        })?
        .get(0);
    if direct {
        return Ok(trimmed.to_string());
    }

    // 2. Resolve from turn_id.
    if let Some(row) = tx
        .query_opt(
            "SELECT root_correlation_id FROM qm.desk_turns WHERE turn_id = $1 AND root_correlation_id <> ''",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve root_correlation_id from turn_id",
            source,
        })?
    {
        return Ok(row.get(0));
    }

    // 3. Resolve from input_id.
    if let Some(row) = tx
        .query_opt(
            "SELECT root_correlation_id FROM qm.desk_inputs WHERE input_id = $1 AND root_correlation_id <> ''",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve root_correlation_id from input_id",
            source,
        })?
    {
        return Ok(row.get(0));
    }

    // 4. Resolve from draft_id -> source_turn_id -> root_correlation_id.
    if let Some(row) = tx
        .query_opt(
            "SELECT t.root_correlation_id \
             FROM qm.draft_actions d \
             JOIN qm.desk_turns t ON t.turn_id = d.source_turn_id \
             WHERE d.draft_id = $1 AND t.root_correlation_id <> ''",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve root_correlation_id from draft_id",
            source,
        })?
    {
        return Ok(row.get(0));
    }

    // 5. Resolve from watch_id.
    if let Some(row) = tx
        .query_opt(
            "SELECT root_correlation_id FROM qm.watches WHERE watch_id = $1 AND root_correlation_id <> ''",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve root_correlation_id from watch_id",
            source,
        })?
    {
        return Ok(row.get(0));
    }

    // 6. Resolve from task_id via watch or draft linked to a turn.
    if let Some(row) = tx
        .query_opt(
            "SELECT root_correlation_id FROM ( \
                 SELECT root_correlation_id, created_at FROM qm.watches WHERE task_id = $1 AND root_correlation_id <> '' \
                 UNION ALL \
                 SELECT t.root_correlation_id, d.created_at FROM qm.draft_actions d \
                   JOIN qm.desk_turns t ON t.turn_id = d.source_turn_id \
                   WHERE d.task_id = $1 AND t.root_correlation_id <> '' \
             ) sub ORDER BY created_at DESC LIMIT 1",
            &[&trimmed],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve root_correlation_id from task_id",
            source,
        })?
    {
        return Ok(row.get(0));
    }

    // 7. Fall back to standalone task trace if `trimmed` is a valid task ID in qm.tasks.
    if let Some(_row) = tx
        .query_opt("SELECT id FROM qm.tasks WHERE id = $1", &[&trimmed])
        .await
        .map_err(|source| StoreError::Query {
            context: "check standalone task_id for causal trace",
            source,
        })?
    {
        return Ok(trimmed.to_string());
    }

    Err(StoreError::NotFound(format!(
        "causal trace {trimmed} not found"
    )))
}

async fn fetch_causal_trace_input(
    client: &mut deadpool_postgres::Object,
    correlation_id: &str,
) -> Result<CausalTraceInput, StoreError> {
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin load_causal_trace_input transaction",
            source,
        })?;

    let root_corr = resolve_root_correlation_id_tx(&tx, correlation_id).await?;

    // 1. Load desk_inputs.
    let input_sql = format!(
        "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
         WHERE root_correlation_id = $1 OR input_id = $1 \
         ORDER BY admitted_at ASC, input_id ASC LIMIT 200"
    );
    let input_rows = tx
        .query(&input_sql, &[&root_corr])
        .await
        .map_err(|source| StoreError::Query {
            context: "load desk_inputs for causal trace",
            source,
        })?;
    let inputs: Vec<DeskInput> = input_rows
        .iter()
        .map(scan_input)
        .collect::<Result<Vec<_>, _>>()?;

    // 2. Load desk_turns.
    let turn_sql = format!(
        "SELECT {SELECT_TURN_COLS} FROM qm.desk_turns \
         WHERE root_correlation_id = $1 \
         ORDER BY started_at ASC, turn_id ASC LIMIT 200"
    );
    let turn_rows =
        tx.query(&turn_sql, &[&root_corr])
            .await
            .map_err(|source| StoreError::Query {
                context: "load desk_turns for causal trace",
                source,
            })?;
    let turns: Vec<DeskTurn> = turn_rows
        .iter()
        .map(scan_turn)
        .collect::<Result<Vec<_>, _>>()?;

    let turn_ids: Vec<String> = turns.iter().map(|t| t.turn_id.clone()).collect();

    // 3. Load draft_actions originated by any turn in this trace (or linked to a task == root_corr).
    let draft_sql = format!(
        "SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions \
         WHERE ($1::text[] <> '{{}}' AND source_turn_id = ANY($1)) OR task_id = $2 \
         ORDER BY created_at ASC, draft_id ASC LIMIT 200"
    );
    let draft_rows = tx
        .query(&draft_sql, &[&turn_ids, &root_corr])
        .await
        .map_err(|source| StoreError::Query {
            context: "load draft_actions for causal trace",
            source,
        })?;
    let drafts: Vec<DraftAction> = draft_rows
        .iter()
        .map(|r| scan_draft_row(r).map(|(d, _)| d))
        .collect::<Result<Vec<_>, _>>()?;

    // 4. Load watches correlated directly or via source_turn_id / task_id.
    let watch_sql = format!(
        "SELECT {SELECT_WATCH_COLS} FROM qm.watches \
         WHERE root_correlation_id = $1 \
            OR ($2::text[] <> '{{}}' AND source_turn_id = ANY($2)) \
            OR task_id = $1 \
         ORDER BY created_at ASC, watch_id ASC LIMIT 200"
    );
    let watch_rows = tx
        .query(&watch_sql, &[&root_corr, &turn_ids])
        .await
        .map_err(|source| StoreError::Query {
            context: "load watches for causal trace",
            source,
        })?;
    let watches: Vec<WatchRecord> = watch_rows
        .iter()
        .map(|r| scan_watch(r).map(|(w, _)| w))
        .collect::<Result<Vec<_>, _>>()?;

    let watch_ids: Vec<String> = watches.iter().map(|w| w.watch_id.clone()).collect();
    let watch_evaluations: Vec<WatchEvaluationRecord> = if watch_ids.is_empty() {
        Vec::new()
    } else {
        let eval_rows = tx
            .query(
                "SELECT eval_id, watch_id, outcome, evidence_json::text, artifact_id, \
                        trigger_event_id, duration_ms, evaluated_at \
                 FROM qm.watch_evaluations \
                 WHERE watch_id = ANY($1) \
                 ORDER BY evaluated_at ASC, eval_id ASC LIMIT 200",
                &[&watch_ids],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "load watch_evaluations for causal trace",
                source,
            })?;
        eval_rows
            .iter()
            .map(scan_evaluation)
            .collect::<Result<Vec<_>, _>>()?
    };

    // 5. Collect all linked task IDs (from drafts, watches, and root_corr itself if it's a task).
    let mut linked_task_ids: BTreeSet<String> = BTreeSet::new();
    for d in &drafts {
        if let Some(ref tid) = d.task_id {
            linked_task_ids.insert(tid.clone());
        }
    }
    for w in &watches {
        if let Some(ref tid) = w.task_id {
            linked_task_ids.insert(tid.clone());
        }
    }
    if let Some(_row) = tx
        .query_opt("SELECT id FROM qm.tasks WHERE id = $1", &[&root_corr])
        .await
        .map_err(|source| StoreError::Query {
            context: "check task existence for causal trace",
            source,
        })?
    {
        linked_task_ids.insert(root_corr.clone());
    }

    // Load full TaskTraceInput for each linked task inside the same snapshot.
    let task_id_vec: Vec<String> = linked_task_ids.into_iter().collect();
    let mut tasks = Vec::new();
    let mut decisions: Vec<Decision> = Vec::new();
    if !task_id_vec.is_empty() {
        let t_rows = tx
            .query(
                "SELECT id, title, status, priority, repo, created_at, closed_at \
                 FROM qm.tasks WHERE id = ANY($1) ORDER BY created_at ASC",
                &[&task_id_vec],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "load linked tasks for causal trace",
                source,
            })?;
        let ev_rows = tx
            .query(
                "SELECT seq, event_id, schema_v, kind, entity_type, entity_id, actor, \
                        payload::text, created_at \
                 FROM qm.events WHERE entity_type = 'task' AND entity_id = ANY($1) \
                 ORDER BY seq ASC",
                &[&task_id_vec],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "load linked task events for causal trace",
                source,
            })?;
        let mut events_by_task: BTreeMap<String, Vec<Event>> = BTreeMap::new();
        for r in &ev_rows {
            let ev = scan_event_row(r)?;
            events_by_task
                .entry(ev.entity_id.clone())
                .or_default()
                .push(ev);
        }
        let mut dispatches_by_task = load_task_dispatches_for_tasks_tx(&tx, &task_id_vec).await?;
        let mut rounds_by_task = load_review_rounds_for_tasks_tx(&tx, &task_id_vec).await?;
        let mut verdicts_by_task = load_close_verdicts_for_tasks_tx(&tx, &task_id_vec).await?;
        let mut artifacts_by_task = load_artifacts_for_tasks_tx(&tx, &task_id_vec).await?;

        for row in &t_rows {
            let info = scan_trace_task_info(row)?;
            let tid = info.id.clone();
            let cand_runs = load_candidate_runs_tx(&tx, Some(&tid), false, 20).await?;
            tasks.push(TaskTraceInput {
                task: info,
                events: events_by_task.remove(&tid).unwrap_or_default(),
                dispatches: dispatches_by_task.remove(&tid).unwrap_or_default(),
                review_rounds: rounds_by_task.remove(&tid).unwrap_or_default(),
                close_verdicts: verdicts_by_task.remove(&tid).unwrap_or_default(),
                evidence_artifacts: artifacts_by_task.remove(&tid).unwrap_or_default(),
                candidate_runs: cand_runs,
                hook_telemetry: None,
            });
        }

        let dec_sql = format!(
            "SELECT {SELECT_DECISION_COLS} FROM qm.decisions d \
             LEFT JOIN qm.tasks t ON t.id = d.task_id \
             WHERE d.task_id = ANY($1) \
             ORDER BY d.opened_at ASC"
        );
        let dec_rows = tx
            .query(&dec_sql, &[&task_id_vec])
            .await
            .map_err(|source| StoreError::Query {
                context: "load linked decisions for causal trace",
                source,
            })?;
        decisions = dec_rows
            .iter()
            .map(scan_decision)
            .collect::<Result<Vec<_>, _>>()?;
    }

    // 6. Load standalone evidence artifacts referenced by drafts or watch evaluations.
    let mut art_ids: BTreeSet<String> = BTreeSet::new();
    for d in &drafts {
        if let Some(ref aid) = d.delivery_artifact_id {
            art_ids.insert(aid.clone());
        }
    }
    for we in &watch_evaluations {
        if let Some(ref aid) = we.artifact_id {
            art_ids.insert(aid.clone());
        }
    }
    let art_id_vec: Vec<String> = art_ids.into_iter().collect();
    let artifacts: Vec<EvidenceArtifact> = if art_id_vec.is_empty() {
        Vec::new()
    } else {
        let rows = tx
            .query(
                "SELECT artifact_id, task_id, kind, gate_name, head_sha, command, \
                        argv_json::text, exit_code, passed, stdout_sha256, stderr_sha256, \
                        output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                        event_id, recorded_at \
                 FROM qm.evidence_artifacts \
                 WHERE artifact_id = ANY($1) \
                 ORDER BY recorded_at ASC",
                &[&art_id_vec],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "load standalone evidence artifacts for causal trace",
                source,
            })?;
        let mut out = Vec::with_capacity(rows.len());
        for r in &rows {
            let kind_raw: String = r.get(2);
            let argv_raw: String = r.get(6);
            let recorded_at: SystemTime = r.get(18);
            let task_id: Option<String> = r.get(1);
            out.push(EvidenceArtifact {
                artifact_id: r.get(0),
                task_id: task_id.unwrap_or_default(),
                kind: EvidenceArtifactKind::parse(&kind_raw)?,
                gate_name: r.get(3),
                head_sha: r.get(4),
                command: r.get(5),
                argv: serde_json::from_str(&argv_raw).unwrap_or_default(),
                exit_code: r.get(7),
                passed: r.get(8),
                stdout_sha256: r.get(9),
                stderr_sha256: r.get(10),
                output_snippet: r.get(11),
                duration_ms: r.get(12),
                actor: r.get(13),
                review_round: r.get(14),
                cwd: r.get(15),
                receipt_sha256: r.get(16),
                event_id: r.get(17),
                recorded_at: format_system_time_rfc3339(recorded_at),
            });
        }
        out
    };

    // 7. Load correlated skill & memory events tied to this root_correlation_id or turn_ids.
    let extra_ev_rows = tx
        .query(
            "SELECT seq, event_id, schema_v, kind, entity_type, entity_id, actor, \
                    payload::text, created_at \
             FROM qm.events \
             WHERE payload->>'root_correlation_id' = $1 \
                OR ($2::text[] <> '{{}}' AND payload->>'source_turn_id' = ANY($2)) \
             ORDER BY seq ASC LIMIT 200",
            &[&root_corr, &turn_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load correlated skill/memory events for causal trace",
            source,
        })?;
    let events: Vec<Event> = extra_ev_rows
        .iter()
        .map(scan_event_row)
        .collect::<Result<Vec<_>, _>>()?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit load_causal_trace_input transaction",
        source,
    })?;

    Ok(CausalTraceInput {
        root_correlation_id: root_corr,
        inputs,
        turns,
        drafts,
        watches,
        watch_evaluations,
        decisions,
        tasks,
        artifacts,
        events,
    })
}

async fn fetch_recent_causal_correlations(
    client: &mut deadpool_postgres::Object,
    limit: i64,
) -> Result<Vec<CausalCorrelationSummary>, StoreError> {
    let limit = limit.clamp(1, 100);
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_recent_causal_correlations transaction",
            source,
        })?;

    let rows = tx
        .query(
            "WITH roots AS ( \
                 SELECT root_correlation_id, \
                        MIN(admitted_at) AS started_at, \
                        MAX(updated_at) AS last_activity_at, \
                        (ARRAY_AGG(left(text_body, 4096) ORDER BY admitted_at ASC))[1] AS preview \
                 FROM qm.desk_inputs \
                 WHERE root_correlation_id <> '' \
                 GROUP BY root_correlation_id \
                 UNION ALL \
                 SELECT root_correlation_id, \
                        MIN(created_at) AS started_at, \
                        MAX(updated_at) AS last_activity_at, \
                        (ARRAY_AGG(left(label, 4096) ORDER BY created_at ASC))[1] AS preview \
                 FROM qm.watches \
                 WHERE root_correlation_id <> '' \
                 GROUP BY root_correlation_id \
             ), \
             merged AS ( \
                 SELECT root_correlation_id, \
                        MIN(started_at) AS started_at, \
                        MAX(last_activity_at) AS last_activity_at, \
                        (ARRAY_AGG(preview ORDER BY started_at ASC))[1] AS preview \
                 FROM roots \
                 GROUP BY root_correlation_id \
                 ORDER BY MAX(last_activity_at) DESC \
                 LIMIT $1 \
             ) \
             SELECT m.root_correlation_id, m.started_at, m.last_activity_at, COALESCE(m.preview, ''), \
                    (SELECT COUNT(*) FROM qm.desk_turns t WHERE t.root_correlation_id = m.root_correlation_id) AS turn_count, \
                    (SELECT COUNT(*) FROM qm.draft_actions d JOIN qm.desk_turns t ON t.turn_id = d.source_turn_id WHERE t.root_correlation_id = m.root_correlation_id) AS draft_count, \
                    (SELECT COUNT(*) FROM qm.watches w WHERE w.root_correlation_id = m.root_correlation_id) AS watch_count, \
                    (SELECT COUNT(DISTINCT tid) FROM ( \
                         SELECT w.task_id AS tid FROM qm.watches w WHERE w.root_correlation_id = m.root_correlation_id AND w.task_id IS NOT NULL \
                         UNION \
                         SELECT d.task_id AS tid FROM qm.draft_actions d JOIN qm.desk_turns t ON t.turn_id = d.source_turn_id WHERE t.root_correlation_id = m.root_correlation_id AND d.task_id IS NOT NULL \
                     ) tk) AS task_count \
             FROM merged m \
             ORDER BY m.last_activity_at DESC",
            &[&limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query recent causal correlation summaries",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_recent_causal_correlations transaction",
        source,
    })?;

    let mut out = Vec::with_capacity(rows.len());
    for r in &rows {
        let started_at: SystemTime = r.get(1);
        let last_activity_at: SystemTime = r.get(2);
        let turn_count: i64 = r.get(4);
        let draft_count: i64 = r.get(5);
        let watch_count: i64 = r.get(6);
        let task_count: i64 = r.get(7);
        let raw_preview: String = r.get(3);
        let preview: String = redact_secrets(&raw_preview).chars().take(120).collect();
        out.push(CausalCorrelationSummary {
            root_correlation_id: r.get(0),
            started_at: format_system_time_rfc3339(started_at),
            last_activity_at: format_system_time_rfc3339(last_activity_at),
            preview,
            turn_count: turn_count.max(0) as usize,
            draft_count: draft_count.max(0) as usize,
            watch_count: watch_count.max(0) as usize,
            task_count: task_count.max(0) as usize,
        });
    }
    Ok(out)
}

async fn fetch_assistant_eval_inputs(
    client: &mut deadpool_postgres::Object,
    since: Option<SystemTime>,
    limit: i64,
) -> Result<AssistantReplayInput, StoreError> {
    let limit = limit.clamp(1, 2000);
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin load_assistant_eval_inputs transaction",
            source,
        })?;

    let input_rows = match since {
        Some(ts) => {
            let sql = format!(
                "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
                 WHERE admitted_at >= $1 ORDER BY admitted_at DESC LIMIT $2"
            );
            tx.query(&sql, &[&ts, &limit]).await
        }
        None => {
            let sql = format!(
                "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
                 ORDER BY admitted_at DESC LIMIT $1"
            );
            tx.query(&sql, &[&limit]).await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "load desk_inputs for assistant eval",
        source,
    })?;
    let inputs: Vec<DeskInput> = input_rows
        .iter()
        .map(scan_input)
        .collect::<Result<Vec<_>, _>>()?;

    let turn_rows = match since {
        Some(ts) => {
            let sql = format!(
                "SELECT {SELECT_TURN_COLS} FROM qm.desk_turns \
                 WHERE started_at >= $1 ORDER BY started_at DESC LIMIT $2"
            );
            tx.query(&sql, &[&ts, &limit]).await
        }
        None => {
            let sql = format!(
                "SELECT {SELECT_TURN_COLS} FROM qm.desk_turns \
                 ORDER BY started_at DESC LIMIT $1"
            );
            tx.query(&sql, &[&limit]).await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "load desk_turns for assistant eval",
        source,
    })?;
    let turns: Vec<DeskTurn> = turn_rows
        .iter()
        .map(scan_turn)
        .collect::<Result<Vec<_>, _>>()?;

    let draft_rows = match since {
        Some(ts) => {
            let sql = format!(
                "SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions \
                 WHERE created_at >= $1 ORDER BY created_at DESC LIMIT $2"
            );
            tx.query(&sql, &[&ts, &limit]).await
        }
        None => {
            let sql = format!(
                "SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions \
                 ORDER BY created_at DESC LIMIT $1"
            );
            tx.query(&sql, &[&limit]).await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "load draft_actions for assistant eval",
        source,
    })?;
    let drafts: Vec<DraftAction> = draft_rows
        .iter()
        .map(|r| scan_draft_row(r).map(|(d, _)| d))
        .collect::<Result<Vec<_>, _>>()?;

    let watches_triggered: i64 = match since {
        Some(ts) => tx
            .query_one(
                "SELECT COUNT(*) FROM qm.watch_evaluations WHERE outcome = 'triggered' AND evaluated_at >= $1",
                &[&ts],
            )
            .await,
        None => tx
            .query_one(
                "SELECT COUNT(*) FROM qm.watch_evaluations WHERE outcome = 'triggered'",
                &[],
            )
            .await,
    }
    .map_err(|source| StoreError::Query {
        context: "count triggered watch evaluations for assistant eval",
        source,
    })?
    .get(0);

    let (prop_total, prop_approved): (i64, i64) = match since {
        Some(ts) => {
            let r = tx
                .query_one(
                    "SELECT COUNT(*), COUNT(*) FILTER (WHERE state = 'approved') \
                     FROM qm.memory_proposals WHERE created_at >= $1",
                    &[&ts],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "count memory proposals for assistant eval",
                    source,
                })?;
            (r.get(0), r.get(1))
        }
        None => {
            let r = tx
                .query_one(
                    "SELECT COUNT(*), COUNT(*) FILTER (WHERE state = 'approved') \
                     FROM qm.memory_proposals",
                    &[],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "count memory proposals for assistant eval",
                    source,
                })?;
            (r.get(0), r.get(1))
        }
    };

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit load_assistant_eval_inputs transaction",
        source,
    })?;

    Ok(AssistantReplayInput {
        inputs,
        turns,
        drafts,
        watches_triggered: watches_triggered.max(0) as usize,
        memory_proposals_total: prop_total.max(0) as usize,
        memory_proposals_approved: prop_approved.max(0) as usize,
    })
}
