use std::collections::HashMap;
use std::time::SystemTime;

use qm_core::{
    advisory_lock_id, format_cleanup_note, format_system_time_rfc3339, require_task_id,
    truncate_to_micros, ActiveDispatch, CleanupEventSummary, CleanupOverallOutcome,
    ClosedDispatchedTask, DispatchRecord, DomainError, RecordCleanupInput, RecordedCleanup,
    EVENT_TASK_CLEANUP, EVENT_TASK_DISPATCHED,
};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Transaction};

use crate::dispatch::{decode_dispatch_record, load_active_dispatches_tx};
use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_tx, WriteStore};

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

    /// Appends a durable `task.cleanup` event and a single-line `CLEANUP:` note
    /// recording the outcome of a post-close, standalone, or sweep cleanup
    /// attempt.
    ///
    /// Never modifies or deletes `qm.tasks`, `qm.close_verdicts`, prior notes,
    /// or prior `task.dispatched` events.
    pub async fn record_cleanup(
        &self,
        input: &RecordCleanupInput,
    ) -> Result<RecordedCleanup, StoreError> {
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

        let event_id = append_event_tx(
            &tx,
            EVENT_TASK_CLEANUP,
            "task",
            &task_id,
            actor,
            &payload,
            now,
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

        Ok(RecordedCleanup {
            event_id,
            note_id,
            note_seq,
            recorded_at,
        })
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
            "SELECT event_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = $1 \
               AND kind = $2 \
             ORDER BY seq DESC",
            &[&task_id, &EVENT_TASK_DISPATCHED],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list task.dispatched events",
            source,
        })?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_dispatches transaction",
        source,
    })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let event_id: String = row.get(0);
        let actor: String = row.get(1);
        let raw_payload: String = row.get(2);
        let created_at: SystemTime = row.get(3);
        out.push(decode_dispatch_record(
            &task_id,
            event_id,
            actor,
            &raw_payload,
            created_at,
        )?);
    }
    Ok(out)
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
               FROM qm.events e \
               WHERE e.entity_type = 'task' \
                 AND e.entity_id = t.id \
                 AND e.kind = $1 \
           )",
    );
    let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = vec![&EVENT_TASK_DISPATCHED];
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
            "SELECT entity_id, event_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = ANY($1) \
               AND kind = $2 \
             ORDER BY seq DESC",
            &[&task_ids, &EVENT_TASK_DISPATCHED],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load dispatches for closed tasks",
            source,
        })?;

    let mut dispatches_by_task: HashMap<String, Vec<DispatchRecord>> = HashMap::new();
    for row in dispatch_rows {
        let task_id: String = row.get(0);
        let event_id: String = row.get(1);
        let actor: String = row.get(2);
        let raw_payload: String = row.get(3);
        let created_at: SystemTime = row.get(4);
        let record = decode_dispatch_record(&task_id, event_id, actor, &raw_payload, created_at)?;
        dispatches_by_task.entry(task_id).or_default().push(record);
    }

    let cleanup_rows = tx
        .query(
            "SELECT DISTINCT ON (entity_id) entity_id, event_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = ANY($1) \
               AND kind = $2 \
             ORDER BY entity_id, seq DESC",
            &[&task_ids, &EVENT_TASK_CLEANUP],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load latest cleanup events for closed tasks",
            source,
        })?;

    let mut latest_cleanups: HashMap<String, CleanupEventSummary> = HashMap::new();
    for row in cleanup_rows {
        let task_id: String = row.get(0);
        let event_id: String = row.get(1);
        let actor: String = row.get(2);
        let raw_payload: String = row.get(3);
        let created_at: SystemTime = row.get(4);
        if let Some(summary) = decode_cleanup_event(event_id, actor, &raw_payload, created_at) {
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
            "SELECT event_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' \
               AND entity_id = $1 \
               AND kind = $2 \
             ORDER BY seq DESC \
             LIMIT 1",
            &[&task_id, &EVENT_TASK_CLEANUP],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read latest task.cleanup event",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };
    let event_id: String = row.get(0);
    let actor: String = row.get(1);
    let raw_payload: String = row.get(2);
    let created_at: SystemTime = row.get(3);
    Ok(decode_cleanup_event(
        event_id,
        actor,
        &raw_payload,
        created_at,
    ))
}

fn decode_cleanup_event(
    event_id: String,
    actor: String,
    raw_payload: &str,
    created_at: SystemTime,
) -> Option<CleanupEventSummary> {
    let payload: Value = serde_json::from_str(raw_payload).ok()?;
    let outcome: CleanupOverallOutcome = serde_json::from_value(payload.get("outcome")?.clone())
        .unwrap_or(CleanupOverallOutcome::Failed);
    let dispatch_event_id = payload
        .get("dispatch_event_id")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .map(ToString::to_string);
    Some(CleanupEventSummary {
        event_id,
        cleaned_at: format_system_time_rfc3339(created_at),
        actor,
        dispatch_event_id,
        outcome,
    })
}
