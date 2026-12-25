use std::collections::HashMap;
use std::time::SystemTime;

use qm_core::{
    advisory_lock_id, format_cleanup_note, format_system_time_rfc3339, require_task_id,
    summarize_pending_cleanup_reason, truncate_to_micros, ActiveDispatch, BranchCleanupOutcome,
    CleanupEventSummary, CleanupOutcomeFingerprint, CleanupOverallOutcome, ClosedDispatchedTask,
    DispatchRecord, DomainError, HerdrCleanupOutcome, PendingCleanupTask, RecordCleanupInput,
    RecordedCleanup, WorktreeCleanupOutcome, EVENT_TASK_CLEANUP,
};
use serde_json::{json, Value};
use tokio_postgres::{Client, Config as PgConfig, IsolationLevel, NoTls, Transaction};

use crate::dispatch::load_active_dispatches_tx;
use crate::error::StoreError;
use crate::projections::{
    scan_dispatch_projection_row, upsert_cleanup_state_tx, UpsertCleanupProjection,
};
use crate::store::Store;
use crate::write::{append_event_tx, append_event_with_seq_tx, WriteStore};

/// Dedicated session-level PostgreSQL advisory lock held across a live
/// `cleanup --sweep` run so overlapping hourly timer and manual sweeps cannot
/// race Herdr/git teardown or record conflicting cleanup events.
pub struct CleanupSweepLock {
    client: Option<Client>,
    lock_id: i64,
    conn_handle: Option<tokio::task::JoinHandle<()>>,
}

impl CleanupSweepLock {
    /// Explicitly unlocks the advisory lock and closes the dedicated session.
    pub async fn release(mut self) {
        if let Some(client) = self.client.take() {
            let _ = client
                .execute("SELECT pg_advisory_unlock($1)", &[&self.lock_id])
                .await;
            drop(client);
        }
        if let Some(handle) = self.conn_handle.take() {
            let _ = handle.await;
        }
    }
}

impl Drop for CleanupSweepLock {
    fn drop(&mut self) {
        drop(self.client.take());
        if let Some(handle) = self.conn_handle.take() {
            handle.abort();
        }
    }
}

impl Store {
    /// Lists all recorded `task.dispatched` events for `task_id`, newest first.
    /// Returns [`StoreError::TaskNotFound`] when `task_id` does not exist.
    pub async fn list_dispatches(&self, task_id: &str) -> Result<Vec<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_dispatches(&mut client, task_id).await
    }

    /// Reads the latest `task.cleanup` event summary recorded for `task_id`.
    pub async fn latest_cleanup_event(
        &self,
        task_id: &str,
    ) -> Result<Option<CleanupEventSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_cleanup_event(&mut client, task_id).await
    }

    /// Lists all non-closed tasks with recorded dispatches (used by cleanup to
    /// guarantee shared workspaces/panes/worktrees of active tasks are never
    /// disturbed).
    pub async fn list_active_dispatches(&self) -> Result<Vec<ActiveDispatch>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_active_dispatches(&mut client).await
    }

    /// Lists closed tasks that carry at least one recorded `task.dispatched`
    /// event alongside all of their recorded dispatches and latest cleanup
    /// outcome (if any), ordered most-recently-closed first.
    pub async fn list_closed_dispatched_tasks(
        &self,
        repo: Option<&str>,
        limit: Option<i64>,
    ) -> Result<Vec<ClosedDispatchedTask>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_closed_dispatched_tasks(&mut client, repo, limit).await
    }
}

impl WriteStore {
    /// Lists all recorded `task.dispatched` events for `task_id`, newest first.
    pub async fn list_dispatches(&self, task_id: &str) -> Result<Vec<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_dispatches(&mut client, task_id).await
    }

    /// Reads the latest `task.cleanup` event summary recorded for `task_id`.
    pub async fn latest_cleanup_event(
        &self,
        task_id: &str,
    ) -> Result<Option<CleanupEventSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_cleanup_event(&mut client, task_id).await
    }

    /// Lists all non-closed tasks with recorded dispatches.
    pub async fn list_active_dispatches(&self) -> Result<Vec<ActiveDispatch>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_active_dispatches(&mut client).await
    }

    /// Lists closed tasks that carry at least one recorded `task.dispatched`
    /// event alongside all of their recorded dispatches and latest cleanup
    /// outcome (if any), ordered most-recently-closed first.
    pub async fn list_closed_dispatched_tasks(
        &self,
        repo: Option<&str>,
        limit: Option<i64>,
    ) -> Result<Vec<ClosedDispatchedTask>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_closed_dispatched_tasks(&mut client, repo, limit).await
    }

    /// Tries to acquire the global session-level advisory lock for
    /// `cleanup --sweep` on a dedicated Postgres connection (outside the shared
    /// pool). Returns `Ok(None)` when another cleanup sweep already holds the
    /// lock.
    pub async fn try_acquire_cleanup_sweep_lock(
        &self,
    ) -> Result<Option<CleanupSweepLock>, StoreError> {
        let cfg = self.config();
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&cfg.host);
        pg_cfg.dbname(&cfg.dbname);
        pg_cfg.user(&cfg.user);
        let (client, connection) =
            pg_cfg
                .connect(NoTls)
                .await
                .map_err(|source| StoreError::Query {
                    context: "connect dedicated cleanup sweep lock session",
                    source,
                })?;
        let conn_handle = tokio::spawn(async move {
            let _ = connection.await;
        });

        let lock_id = advisory_lock_id("cleanup_sweep", "global");
        let acquired: bool = client
            .query_one("SELECT pg_try_advisory_lock($1)", &[&lock_id])
            .await
            .map_err(|source| {
                conn_handle.abort();
                StoreError::Query {
                    context: "try acquire cleanup sweep advisory lock",
                    source,
                }
            })?
            .get(0);

        if !acquired {
            drop(client);
            conn_handle.abort();
            return Ok(None);
        }

        Ok(Some(CleanupSweepLock {
            client: Some(client),
            lock_id,
            conn_handle: Some(conn_handle),
        }))
    }

    /// Appends a durable `task.cleanup` event and a single-line `CLEANUP:` note
    /// recording the outcome of a post-close, standalone, or sweep cleanup
    /// attempt.
    ///
    /// Suppresses duplicate recording when the attempt performed no mutations
    /// and its canonical per-dispatch outcome fingerprint matches the latest
    /// recorded `task.cleanup` event for the task, returning `Ok(None)` without
    /// inserting any event or note.
    ///
    /// Never modifies or deletes `qm.tasks`, `qm.close_verdicts`, prior notes,
    /// or prior `task.dispatched` events.
    pub async fn record_cleanup(
        &self,
        input: &RecordCleanupInput,
    ) -> Result<Option<RecordedCleanup>, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let recorded_at = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_cleanup transaction",
                source,
            })?;

        // Match add_note / record_dispatch / close.rs lock ordering.
        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for cleanup",
                source,
            })?;

        let exists = tx
            .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&task_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "verify task exists for record_cleanup",
                source,
            })?;
        if exists.is_none() {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        }

        if !input.report.has_mutation() {
            if let Some(prev) = load_latest_cleanup_event_tx(&tx, &task_id).await? {
                let incoming_fp = input.report.outcome_fingerprint();
                let same_fingerprint = prev.fingerprint.as_ref() == Some(&incoming_fp);
                let redundant_already_clean = prev.dispatch_event_id
                    == input.report.dispatch_event_id
                    && prev.outcome.is_clean_terminal()
                    && input.report.outcome.is_clean_terminal();
                if same_fingerprint || redundant_already_clean {
                    tx.rollback().await.ok();
                    return Ok(None);
                }
            }
        }

        let payload = json!({
            "trigger": input.report.trigger,
            "outcome": input.report.outcome,
            "noop": input.report.noop,
            "dispatch_event_id": input.report.dispatch_event_id,
            "dispatches_evaluated": input.report.dispatches_evaluated,
            "herdr": input.report.herdr,
            "worktree": input.report.worktree,
            "branch": input.report.branch,
            "warnings": input.report.warnings,
        });

        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_CLEANUP,
            "task",
            &task_id,
            actor,
            &payload,
            now,
        )
        .await?;

        let fingerprint = input.report.outcome_fingerprint();
        let pending_reason = summarize_pending_cleanup_reason(
            &input.report.herdr,
            &input.report.worktree,
            &input.report.branch,
        );
        upsert_cleanup_state_tx(
            &tx,
            UpsertCleanupProjection {
                task_id: &task_id,
                event_id: &event_id,
                event_seq,
                actor,
                latest_dispatch_event_id: input
                    .report
                    .dispatch_event_id
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty()),
                outcome: input.report.outcome,
                fingerprint: Some(&fingerprint),
                pending_reason: pending_reason.as_deref(),
                payload: &payload,
                cleaned_at: now,
            },
        )
        .await?;

        let note_body = format_cleanup_note(&input.report);
        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq for cleanup",
                source,
            })?
            .get(0);

        let note_row = tx
            .query_one(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 RETURNING id, seq",
                &[&task_id, &next_seq, &actor, &note_body, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert cleanup task note",
                source,
            })?;
        let note_id: i64 = note_row.get(0);
        let note_seq: i32 = note_row.get(1);

        append_event_tx(
            &tx,
            "task.note_added",
            "task",
            &task_id,
            actor,
            &json!({
                "note_id": note_id,
                "seq": note_seq,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_cleanup transaction",
            source,
        })?;

        Ok(Some(RecordedCleanup {
            event_id,
            note_id,
            note_seq,
            recorded_at,
        }))
    }
}

async fn fetch_task_dispatches(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<Vec<DispatchRecord>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_dispatches transaction",
            source,
        })?;

    let exists = tx
        .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&task_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "verify task exists for list_dispatches",
            source,
        })?;
    if exists.is_none() {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(task_id));
    }

    let rows = tx
        .query(
            "SELECT task_id, event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM qm.task_dispatches \
             WHERE task_id = $1 \
               AND state <> 'failed' \
             ORDER BY event_seq DESC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list task dispatch projections",
            source,
        })?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_dispatches transaction",
        source,
    })?;

    Ok(rows
        .iter()
        .map(|r| scan_dispatch_projection_row(r, 0))
        .collect())
}

async fn fetch_latest_cleanup_event(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<Option<CleanupEventSummary>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin latest_cleanup_event transaction",
            source,
        })?;

    let summary = load_latest_cleanup_event_tx(&tx, &task_id).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit latest_cleanup_event transaction",
        source,
    })?;
    Ok(summary)
}

async fn fetch_active_dispatches(
    client: &mut deadpool_postgres::Object,
) -> Result<Vec<ActiveDispatch>, StoreError> {
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_active_dispatches transaction",
            source,
        })?;

    let active = load_active_dispatches_tx(&tx).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_active_dispatches transaction",
        source,
    })?;
    Ok(active)
}

async fn fetch_closed_dispatched_tasks(
    client: &mut deadpool_postgres::Object,
    repo: Option<&str>,
    limit: Option<i64>,
) -> Result<Vec<ClosedDispatchedTask>, StoreError> {
    if let Some(lim) = limit {
        if lim < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
    }

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_closed_dispatched_tasks transaction",
            source,
        })?;

    let mut sql = String::from(
        "SELECT t.id, t.title, t.repo, t.closed_at \
         FROM qm.tasks t \
         WHERE t.status = 'closed' \
           AND EXISTS ( \
               SELECT 1 \
               FROM qm.task_dispatches d \
               WHERE d.task_id = t.id \
                 AND d.state <> 'failed' \
           )",
    );
    let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = Vec::new();
    let repo_param;
    let limit_param;

    if let Some(repo_key) = repo.map(str::trim).filter(|s| !s.is_empty()) {
        repo_param = repo_key;
        params.push(&repo_param);
        sql.push_str(&format!(" AND t.repo = ${}", params.len()));
    }

    sql.push_str(" ORDER BY t.closed_at DESC NULLS LAST, t.id ASC");

    if let Some(lim) = limit {
        limit_param = lim;
        params.push(&limit_param);
        sql.push_str(&format!(" LIMIT ${}", params.len()));
    }

    let task_rows = tx
        .query(&sql, &params)
        .await
        .map_err(|source| StoreError::Query {
            context: "list closed tasks with dispatches",
            source,
        })?;

    if task_rows.is_empty() {
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_closed_dispatched_tasks transaction",
            source,
        })?;
        return Ok(Vec::new());
    }

    let task_ids: Vec<String> = task_rows.iter().map(|r| r.get::<_, String>(0)).collect();

    let dispatch_rows = tx
        .query(
            "SELECT task_id, event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM qm.task_dispatches \
             WHERE task_id = ANY($1) \
               AND state <> 'failed' \
             ORDER BY event_seq DESC",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load dispatches for closed tasks from projection",
            source,
        })?;

    let mut dispatches_by_task: HashMap<String, Vec<DispatchRecord>> = HashMap::new();
    for row in &dispatch_rows {
        let record = scan_dispatch_projection_row(row, 0);
        dispatches_by_task
            .entry(record.task_id.clone())
            .or_default()
            .push(record);
    }

    let cleanup_rows = tx
        .query(
            "SELECT task_id, event_id, actor, latest_dispatch_event_id, outcome, \
                    fingerprint_json::text, payload_json::text, cleaned_at \
             FROM qm.task_cleanup_state \
             WHERE task_id = ANY($1)",
            &[&task_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load latest cleanup state for closed tasks",
            source,
        })?;

    let mut latest_cleanups: HashMap<String, CleanupEventSummary> = HashMap::new();
    for row in cleanup_rows {
        let task_id: String = row.get(0);
        if let Some(summary) = scan_cleanup_state_summary(&row, 1) {
            latest_cleanups.insert(task_id, summary);
        }
    }

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_closed_dispatched_tasks transaction",
        source,
    })?;

    let mut out = Vec::with_capacity(task_rows.len());
    for row in task_rows {
        let task_id: String = row.get(0);
        let title: String = row.get(1);
        let repo: Option<String> = row.get(2);
        let closed_at: Option<SystemTime> = row.get(3);
        let dispatches = dispatches_by_task.remove(&task_id).unwrap_or_default();
        let latest_cleanup = latest_cleanups.remove(&task_id);
        out.push(ClosedDispatchedTask {
            task_id,
            title,
            repo,
            closed_at: closed_at.map(format_system_time_rfc3339),
            dispatches,
            latest_cleanup,
        });
    }

    Ok(out)
}

async fn load_latest_cleanup_event_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<CleanupEventSummary>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT event_id, actor, latest_dispatch_event_id, outcome, \
                    fingerprint_json::text, payload_json::text, cleaned_at \
             FROM qm.task_cleanup_state \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.task_cleanup_state",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };
    Ok(scan_cleanup_state_summary(&row, 0))
}

/// Loads closed tasks whose latest recorded cleanup outcome is still
/// pending retry (`skipped_live_worker`, `partial`, or `failed`), ordered
/// most-recently-closed first. Uses the partial index on `qm.task_cleanup_state`
/// (O(pending count) instead of scanning all closed task history).
pub(crate) async fn load_pending_cleanups_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<PendingCleanupTask>, StoreError> {
    let rows = tx
        .query(
            "SELECT t.id, t.title, t.repo, t.closed_at, \
                    c.event_id, c.latest_dispatch_event_id, c.outcome, \
                    c.pending_reason, c.payload_json::text, c.cleaned_at \
             FROM qm.task_cleanup_state c \
             JOIN qm.tasks t ON t.id = c.task_id \
             WHERE t.status = 'closed' \
               AND c.outcome IN ('skipped_live_worker', 'partial', 'failed') \
             ORDER BY t.closed_at DESC NULLS LAST, t.id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load pending cleanups for catchup from projection",
            source,
        })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let task_id: String = row.get(0);
        let title: String = row.get(1);
        let repo: Option<String> = row.get(2);
        let closed_at: Option<SystemTime> = row.get(3);
        let event_id: String = row.get(4);
        let dispatch_event_id: Option<String> = row.get(5);
        let outcome_raw: String = row.get(6);
        let stored_reason: Option<String> = row.get(7);
        let raw_payload: String = row.get(8);
        let cleaned_at: SystemTime = row.get(9);

        let outcome = parse_cleanup_outcome(&outcome_raw);
        if !outcome.is_pending_cleanup() {
            continue;
        }
        let reason = stored_reason
            .or_else(|| decode_cleanup_payload(&raw_payload).and_then(|d| d.pending_reason));
        out.push(PendingCleanupTask {
            task_id,
            title,
            repo,
            closed_at: closed_at.map(format_system_time_rfc3339),
            outcome,
            cleaned_at: format_system_time_rfc3339(cleaned_at),
            event_id,
            dispatch_event_id,
            reason,
        });
    }
    Ok(out)
}

fn parse_cleanup_outcome(raw: &str) -> CleanupOverallOutcome {
    match raw {
        "cleaned" => CleanupOverallOutcome::Cleaned,
        "already_clean" => CleanupOverallOutcome::AlreadyClean,
        "preserved" => CleanupOverallOutcome::Preserved,
        "skipped_live_worker" => CleanupOverallOutcome::SkippedLiveWorker,
        "partial" => CleanupOverallOutcome::Partial,
        "no_dispatch" => CleanupOverallOutcome::NoDispatch,
        "dry_run" => CleanupOverallOutcome::DryRun,
        _ => CleanupOverallOutcome::Failed,
    }
}

fn scan_cleanup_state_summary(
    row: &tokio_postgres::Row,
    offset: usize,
) -> Option<CleanupEventSummary> {
    let event_id: String = row.get(offset);
    let actor: String = row.get(offset + 1);
    let dispatch_event_id: Option<String> = row.get(offset + 2);
    let outcome_raw: String = row.get(offset + 3);
    let fp_raw: Option<String> = row.get(offset + 4);
    let payload_raw: String = row.get(offset + 5);
    let cleaned_at: SystemTime = row.get(offset + 6);

    let outcome = parse_cleanup_outcome(&outcome_raw);
    let fingerprint = fp_raw
        .as_deref()
        .and_then(|s| serde_json::from_str::<CleanupOutcomeFingerprint>(s).ok())
        .or_else(|| decode_cleanup_payload(&payload_raw).and_then(|d| d.fingerprint));

    Some(CleanupEventSummary {
        event_id,
        cleaned_at: format_system_time_rfc3339(cleaned_at),
        actor,
        dispatch_event_id,
        outcome,
        fingerprint,
    })
}

struct DecodedCleanupPayload {
    fingerprint: Option<CleanupOutcomeFingerprint>,
    pending_reason: Option<String>,
}

fn decode_cleanup_payload(raw_payload: &str) -> Option<DecodedCleanupPayload> {
    let payload: Value = serde_json::from_str(raw_payload).ok()?;
    let outcome: CleanupOverallOutcome = serde_json::from_value(payload.get("outcome")?.clone())
        .unwrap_or(CleanupOverallOutcome::Failed);
    let dispatch_event_id = payload
        .get("dispatch_event_id")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .map(ToString::to_string);

    let herdr: Option<Vec<HerdrCleanupOutcome>> = payload
        .get("herdr")
        .and_then(|v| serde_json::from_value(v.clone()).ok());
    let worktree: Option<WorktreeCleanupOutcome> = payload
        .get("worktree")
        .and_then(|v| serde_json::from_value(v.clone()).ok());
    let branch: Option<BranchCleanupOutcome> = payload
        .get("branch")
        .and_then(|v| serde_json::from_value(v.clone()).ok());

    let (fingerprint, pending_reason) = match (herdr, worktree, branch) {
        (Some(h), Some(w), Some(b)) => (
            Some(CleanupOutcomeFingerprint::from_parts(
                dispatch_event_id.as_deref(),
                outcome,
                &h,
                &w,
                &b,
            )),
            summarize_pending_cleanup_reason(&h, &w, &b),
        ),
        _ => (None, None),
    };

    Some(DecodedCleanupPayload {
        fingerprint,
        pending_reason,
    })
}
