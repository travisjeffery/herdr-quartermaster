//! Read-only Postgres loaders for structured task traces and offline replay
//! evaluations (T3.3).

use std::collections::BTreeMap;
use std::time::SystemTime;

use qm_core::{
    format_system_time_rfc3339, require_task_id, CandidateRun, CloseVerdict, DispatchMode,
    DispatchRecord, DispatchRetrySummary, DomainError, Event, EvidenceArtifact,
    EvidenceArtifactKind, ReviewFinding, ReviewRound, ReviewVerdict, TaskStatus, TaskTraceInput,
    TraceTaskInfo, VerdictKind,
};
use serde_json::Value;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::candidates::load_candidate_runs_tx;
use crate::error::StoreError;
use crate::store::Store;
use crate::submit::load_evidence_artifacts_tx;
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
