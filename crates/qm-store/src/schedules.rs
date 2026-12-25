use std::collections::BTreeMap;
use std::fs;
use std::io::ErrorKind;
use std::path::Path;
use std::time::SystemTime;

use qm_core::{
    advisory_lock_id, clean_labels, format_stuck_active_note, format_system_time_rfc3339,
    generate_task_id, is_valid_schedule_name, is_valid_task_kind, truncate_to_micros,
    ConfiguredSchedule, CreateTaskInput, DomainError, ScheduleEntry, ScheduleRun,
    StuckScheduledTask, TaskDetail, DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY,
    ESCALATION_AWAITING_ATTESTATION, EVENT_SCHEDULE_STUCK, EVENT_SCHEDULE_STUCK_CLEARED,
    EVENT_TASK_DISPATCH_FAILED, REVIEW_STATE_ESCALATED, TASK_ID_ATTEMPTS, TASK_KIND_DEFAULT,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio_postgres::error::SqlState;
use tokio_postgres::{Client, Config as PgConfig, IsolationLevel, NoTls, Transaction};

use crate::error::StoreError;
use crate::store::{fetch_task_detail, Store};
use crate::write::{append_event_tx, WriteStore};

pub const SCHEDULE_LABEL_PREFIX: &str = "schedule:";
pub const EVENT_SCHEDULE_EVALUATED: &str = "schedule.evaluated";

pub const SCHEDULE_OUTCOME_CREATED: &str = "created";
pub const SCHEDULE_OUTCOME_DISPATCHED: &str = "dispatched";
pub const SCHEDULE_OUTCOME_SKIPPED_ACTIVE: &str = "skipped_active";
pub const SCHEDULE_OUTCOME_DISABLED: &str = "disabled";
pub const SCHEDULE_OUTCOME_ERROR: &str = "error";

/// Existing non-closed task carrying `schedule:<name>`, suppressing duplicate runs.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveScheduleTask {
    pub id: String,
    pub title: String,
    pub status: String,
}

/// Non-closed task carrying a `schedule:<name>` label, scanned by
/// `quartermaster-rs schedules reconcile`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveScheduledTaskRecord {
    pub id: String,
    pub title: String,
    pub status: String,
    pub schedule_name: String,
    pub updated_at: String,
    pub has_dispatch_failure: bool,
}

/// Input to record a transition into a stuck scheduled task state.
#[derive(Debug, Clone)]
pub struct RecordScheduleStuckInput {
    pub task_id: String,
    pub schedule_name: String,
    pub reason_code: String,
    pub summary: String,
    pub pane_state: Option<String>,
    pub review_round: Option<i32>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Dedicated session-level PostgreSQL advisory lock held across a
/// `schedules reconcile` run so overlapping timer/manual invocations never
/// double-start reviews or emit duplicate alerts.
pub struct ScheduleReconcileLock {
    client: Option<Client>,
    lock_id: i64,
    conn_handle: Option<tokio::task::JoinHandle<()>>,
}

impl ScheduleReconcileLock {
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

impl Drop for ScheduleReconcileLock {
    fn drop(&mut self) {
        drop(self.client.take());
        if let Some(handle) = self.conn_handle.take() {
            handle.abort();
        }
    }
}

/// Input to upsert one schedule run watermark in `qm.schedule_runs`.
#[derive(Debug, Clone)]
pub struct RecordScheduleRunInput {
    pub name: String,
    pub outcome: String,
    pub task_id: Option<String>,
    pub state_json: Value,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Atomic result of checking active-task deduplication and creating a scheduled task.
#[derive(Debug, Clone)]
pub enum ScheduleTaskCreation {
    Created(Box<TaskDetail>),
    SkippedActive {
        active: ActiveScheduleTask,
        run: ScheduleRun,
    },
}

impl Store {
    /// Returns an existing non-closed task carrying `schedule:<name>`, if any.
    pub async fn find_active_schedule_task(
        &self,
        name: &str,
    ) -> Result<Option<ActiveScheduleTask>, StoreError> {
        validate_schedule_name(name)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin find_active_schedule_task transaction",
                source,
            })?;
        let found = find_active_schedule_task_tx(&tx, name).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit find_active_schedule_task transaction",
            source,
        })?;
        Ok(found)
    }
}

impl WriteStore {
    /// Returns an existing non-closed task carrying `schedule:<name>`, if any.
    pub async fn find_active_schedule_task(
        &self,
        name: &str,
    ) -> Result<Option<ActiveScheduleTask>, StoreError> {
        validate_schedule_name(name)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin find_active_schedule_task transaction",
                source,
            })?;
        let found = find_active_schedule_task_tx(&tx, name).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit find_active_schedule_task transaction",
            source,
        })?;
        Ok(found)
    }

    /// Upserts `qm.schedule_runs` for `input.name` and appends a canonical
    /// `schedule.evaluated` event to `qm.events`.
    pub async fn record_schedule_run(
        &self,
        input: &RecordScheduleRunInput,
    ) -> Result<ScheduleRun, StoreError> {
        validate_schedule_name(&input.name)?;
        let outcome = input.outcome.trim();
        if outcome.is_empty() {
            return Err(
                DomainError::InvalidInput("schedule outcome is required".to_string()).into(),
            );
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let actor = input.actor.trim();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_schedule_run transaction",
                source,
            })?;
        let run = upsert_schedule_run_tx(
            &tx,
            &input.name,
            outcome,
            input.task_id.as_deref(),
            &input.state_json,
            actor,
            now,
        )
        .await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_schedule_run transaction",
            source,
        })?;
        Ok(run)
    }

    /// Atomically enforces strict active-task deduplication under a per-schedule
    /// Postgres advisory lock (`schedule:<name>`). If any non-closed task
    /// carries `schedule:<name>`, records `skipped_active` in `qm.schedule_runs`
    /// and returns [`ScheduleTaskCreation::SkippedActive`]; otherwise inserts
    /// the new scheduled task cleanly inside the same transaction.
    pub async fn create_schedule_task_if_none_active(
        &self,
        schedule_name: &str,
        input: &CreateTaskInput,
        now: Option<SystemTime>,
    ) -> Result<ScheduleTaskCreation, StoreError> {
        validate_schedule_name(schedule_name)?;
        let title = input.title.trim();
        if title.is_empty() {
            return Err(
                DomainError::InvalidInput("schedule task title is required".to_string()).into(),
            );
        }
        let priority = input.priority.unwrap_or(DEFAULT_TASK_PRIORITY);
        if !(0..=4).contains(&priority) {
            return Err(DomainError::InvalidInput(format!(
                "priority must be between 0 and 4 (got {priority})"
            ))
            .into());
        }
        let issue_type = input
            .issue_type
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEFAULT_TASK_ISSUE_TYPE);
        let task_kind = input
            .task_kind
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(TASK_KIND_DEFAULT);
        if !is_valid_task_kind(task_kind) {
            return Err(
                DomainError::InvalidInput(format!("invalid task_kind {task_kind:?}")).into(),
            );
        }
        let repo = input
            .repo
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);
        let mut raw_labels = vec![format!("{SCHEDULE_LABEL_PREFIX}{schedule_name}")];
        raw_labels.extend(input.labels.iter().cloned());
        let labels = clean_labels(&raw_labels)?;
        let actor = input.actor.trim();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_schedule_task transaction",
                source,
            })?;

        let lock_id = advisory_lock_id("schedule", schedule_name);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire schedule advisory lock",
                source,
            })?;

        if let Some(active) = find_active_schedule_task_tx(&tx, schedule_name).await? {
            let run = upsert_schedule_run_tx(
                &tx,
                schedule_name,
                SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
                Some(&active.id),
                &json!({
                    "active_task_id": active.id,
                    "active_status": active.status,
                }),
                actor,
                now,
            )
            .await?;
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit skipped_active schedule run",
                source,
            })?;
            return Ok(ScheduleTaskCreation::SkippedActive { active, run });
        }

        let mut created_id: Option<String> = None;
        for _ in 0..TASK_ID_ATTEMPTS {
            let candidate = generate_task_id()?;
            tx.batch_execute("SAVEPOINT sp_sched_task")
                .await
                .map_err(|source| StoreError::Query {
                    context: "savepoint schedule task insert",
                    source,
                })?;
            let res = tx
                .execute(
                    "INSERT INTO qm.tasks ( \
                         id, title, description, design, acceptance_criteria, \
                         status, priority, issue_type, task_kind, repo, \
                         created_at, updated_at \
                     ) VALUES ( \
                         $1, $2, $3, $4, $5, \
                         'open', $6, $7, $8, $9, \
                         $10, $10 \
                     )",
                    &[
                        &candidate,
                        &title,
                        &input.description,
                        &input.design,
                        &input.acceptance_criteria,
                        &priority,
                        &issue_type,
                        &task_kind,
                        &repo,
                        &now,
                    ],
                )
                .await;
            match res {
                Ok(_) => {
                    tx.batch_execute("RELEASE SAVEPOINT sp_sched_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "release schedule task savepoint",
                            source,
                        })?;
                    created_id = Some(candidate);
                    break;
                }
                Err(err) if err.code() == Some(&SqlState::UNIQUE_VIOLATION) => {
                    tx.batch_execute("ROLLBACK TO SAVEPOINT sp_sched_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "rollback schedule task savepoint",
                            source,
                        })?;
                    continue;
                }
                Err(source) => {
                    return Err(StoreError::Query {
                        context: "insert scheduled task",
                        source,
                    });
                }
            }
        }
        let Some(task_id) = created_id else {
            return Err(StoreError::Conflict(format!(
                "failed to generate unique task id for schedule {schedule_name}"
            )));
        };

        for label in &labels {
            tx.execute(
                "INSERT INTO qm.task_labels (task_id, label, created_at) \
                 VALUES ($1, $2, $3) \
                 ON CONFLICT (task_id, label) DO NOTHING",
                &[&task_id, label, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert scheduled task label",
                source,
            })?;
        }

        append_event_tx(
            &tx,
            "task.created",
            "task",
            &task_id,
            actor,
            &json!({
                "priority": priority,
                "issue_type": issue_type,
                "task_kind": task_kind,
                "repo": repo,
                "labels": labels,
                "schedule": schedule_name,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_schedule_task transaction",
            source,
        })?;

        let detail = fetch_task_detail(&mut client, &task_id, 20).await?;
        Ok(ScheduleTaskCreation::Created(Box::new(detail)))
    }

    /// Tries to acquire the global session-level advisory lock for
    /// `schedules reconcile` on a dedicated Postgres connection (outside the
    /// shared pool). Returns `Ok(None)` when another reconciler run holds the
    /// lock.
    pub async fn try_acquire_reconcile_lock(
        &self,
    ) -> Result<Option<ScheduleReconcileLock>, StoreError> {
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
                    context: "connect dedicated reconcile lock session",
                    source,
                })?;
        let conn_handle = tokio::spawn(async move {
            let _ = connection.await;
        });

        let lock_id = advisory_lock_id("schedule_reconcile", "global");
        let acquired: bool = client
            .query_one("SELECT pg_try_advisory_lock($1)", &[&lock_id])
            .await
            .map_err(|source| {
                conn_handle.abort();
                StoreError::Query {
                    context: "try acquire schedule reconcile advisory lock",
                    source,
                }
            })?
            .get(0);

        if !acquired {
            drop(client);
            conn_handle.abort();
            return Ok(None);
        }

        Ok(Some(ScheduleReconcileLock {
            client: Some(client),
            lock_id,
            conn_handle: Some(conn_handle),
        }))
    }

    /// Lists all non-closed tasks carrying at least one `schedule:*` label.
    pub async fn list_active_scheduled_tasks(
        &self,
    ) -> Result<Vec<ActiveScheduledTaskRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_active_scheduled_tasks transaction",
                source,
            })?;

        let label_pattern = format!("{SCHEDULE_LABEL_PREFIX}%");
        let rows = tx
            .query(
                "SELECT t.id, t.title, t.status, t.updated_at, lbl.label, \
                        EXISTS ( \
                            SELECT 1 FROM qm.events e \
                            WHERE e.entity_type = 'task' \
                              AND e.entity_id = t.id \
                              AND e.kind = $2 \
                        ) AS has_dispatch_failure \
                 FROM qm.tasks t \
                 JOIN LATERAL ( \
                     SELECT l.label \
                     FROM qm.task_labels l \
                     WHERE l.task_id = t.id \
                       AND l.label LIKE $1 \
                     ORDER BY l.label ASC \
                     LIMIT 1 \
                 ) lbl ON TRUE \
                 WHERE t.status <> 'closed' \
                 ORDER BY lbl.label ASC, t.id ASC",
                &[&label_pattern, &EVENT_TASK_DISPATCH_FAILED],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list active scheduled tasks",
                source,
            })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_active_scheduled_tasks transaction",
            source,
        })?;

        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            let label: String = row.get(4);
            let Some(schedule_name) = label.strip_prefix(SCHEDULE_LABEL_PREFIX) else {
                continue;
            };
            if schedule_name.is_empty() {
                continue;
            }
            let updated_at: SystemTime = row.get(3);
            out.push(ActiveScheduledTaskRecord {
                id: row.get(0),
                title: row.get(1),
                status: row.get(2),
                schedule_name: schedule_name.to_string(),
                updated_at: format_system_time_rfc3339(updated_at),
                has_dispatch_failure: row.get(5),
            });
        }
        Ok(out)
    }

    /// Records a `schedule.stuck` event and a single-line `STUCK ACTIVE:` note
    /// ONLY on transition (i.e. when the task's latest `schedule.stuck` /
    /// `schedule.stuck_cleared` event is not already `schedule.stuck` with the
    /// same `schedule_name` and `reason_code`). Returns `true` when a new
    /// alert was recorded, `false` when deduplicated.
    pub async fn record_schedule_stuck_transition(
        &self,
        input: &RecordScheduleStuckInput,
    ) -> Result<bool, StoreError> {
        let task_id = input.task_id.trim();
        let schedule_name = input.schedule_name.trim();
        let reason_code = input.reason_code.trim();
        let summary = input.summary.trim();
        let actor = input.actor.trim();
        if task_id.is_empty() || reason_code.is_empty() {
            return Err(DomainError::InvalidInput(
                "task_id and reason_code are required for stuck alert".to_string(),
            )
            .into());
        }
        validate_schedule_name(schedule_name)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_schedule_stuck_transition transaction",
                source,
            })?;

        let notes_lock = advisory_lock_id("task_notes", task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&notes_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for stuck alert",
                source,
            })?;

        let task_row = tx
            .query_opt("SELECT status FROM qm.tasks WHERE id = $1", &[&task_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "check task exists for stuck alert",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id.to_string()));
        };
        let status: String = task_row.get(0);
        if status == "closed" {
            tx.rollback().await.ok();
            return Ok(false);
        }

        let prev = tx
            .query_opt(
                "SELECT kind, payload::text \
                 FROM qm.events \
                 WHERE entity_type = 'task' \
                   AND entity_id = $1 \
                   AND kind IN ($2, $3) \
                 ORDER BY seq DESC \
                 LIMIT 1",
                &[
                    &task_id,
                    &EVENT_SCHEDULE_STUCK,
                    &EVENT_SCHEDULE_STUCK_CLEARED,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check previous schedule.stuck event",
                source,
            })?;

        if let Some(row) = prev {
            let prev_kind: String = row.get(0);
            let prev_payload: String = row.get(1);
            if prev_kind == EVENT_SCHEDULE_STUCK {
                if let Ok(parsed) = serde_json::from_str::<Value>(&prev_payload) {
                    let same_reason = parsed
                        .get("reason_code")
                        .and_then(Value::as_str)
                        .is_some_and(|r| r == reason_code);
                    let same_schedule = parsed
                        .get("schedule_name")
                        .and_then(Value::as_str)
                        .is_some_and(|s| s == schedule_name);
                    if same_reason && same_schedule {
                        tx.commit().await.map_err(|source| StoreError::Query {
                            context: "commit deduplicated stuck check",
                            source,
                        })?;
                        return Ok(false);
                    }
                }
            }
        }

        let note_body = format_stuck_active_note(schedule_name, reason_code, summary);
        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq for stuck alert",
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
                context: "insert stuck alert task note",
                source,
            })?;
        let note_id: i64 = note_row.get(0);
        let note_seq: i32 = note_row.get(1);

        append_event_tx(
            &tx,
            "task.note_added",
            "task",
            task_id,
            actor,
            &json!({
                "note_id": note_id,
                "seq": note_seq,
            }),
            now,
        )
        .await?;

        let mut payload = json!({
            "schedule_name": schedule_name,
            "reason_code": reason_code,
            "summary": summary.split_whitespace().collect::<Vec<_>>().join(" "),
            "status": status,
        });
        if let Some(ref pane_state) = input.pane_state {
            if let Some(obj) = payload.as_object_mut() {
                obj.insert("pane_state".to_string(), json!(pane_state));
            }
        }
        if let Some(round) = input.review_round {
            if let Some(obj) = payload.as_object_mut() {
                obj.insert("review_round".to_string(), json!(round));
            }
        }

        append_event_tx(
            &tx,
            EVENT_SCHEDULE_STUCK,
            "task",
            task_id,
            actor,
            &payload,
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_schedule_stuck_transition transaction",
            source,
        })?;
        Ok(true)
    }

    /// Appends a `schedule.stuck_cleared` event when the task's latest stuck
    /// state event is `schedule.stuck`. Returns `true` when cleared.
    pub async fn clear_schedule_stuck_if_active(
        &self,
        task_id: &str,
        actor: &str,
        reason: &str,
        now: Option<SystemTime>,
    ) -> Result<bool, StoreError> {
        let task_id = task_id.trim();
        let actor = actor.trim();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin clear_schedule_stuck_if_active transaction",
                source,
            })?;

        let notes_lock = advisory_lock_id("task_notes", task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&notes_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for stuck clear",
                source,
            })?;

        let prev = tx
            .query_opt(
                "SELECT kind \
                 FROM qm.events \
                 WHERE entity_type = 'task' \
                   AND entity_id = $1 \
                   AND kind IN ($2, $3) \
                 ORDER BY seq DESC \
                 LIMIT 1",
                &[
                    &task_id,
                    &EVENT_SCHEDULE_STUCK,
                    &EVENT_SCHEDULE_STUCK_CLEARED,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check previous schedule.stuck event for clear",
                source,
            })?;

        let Some(row) = prev else {
            tx.commit().await.ok();
            return Ok(false);
        };
        let prev_kind: String = row.get(0);
        if prev_kind != EVENT_SCHEDULE_STUCK {
            tx.commit().await.ok();
            return Ok(false);
        }

        append_event_tx(
            &tx,
            EVENT_SCHEDULE_STUCK_CLEARED,
            "task",
            task_id,
            actor,
            &json!({ "reason": reason }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit clear_schedule_stuck_if_active transaction",
            source,
        })?;
        Ok(true)
    }
}

fn validate_schedule_name(name: &str) -> Result<(), StoreError> {
    if !is_valid_schedule_name(name.trim()) {
        return Err(DomainError::InvalidInput(format!(
            "invalid schedule name {name:?} (expected ^[a-z0-9][a-z0-9_-]*$)"
        ))
        .into());
    }
    Ok(())
}

async fn find_active_schedule_task_tx(
    tx: &Transaction<'_>,
    name: &str,
) -> Result<Option<ActiveScheduleTask>, StoreError> {
    let label = format!("{SCHEDULE_LABEL_PREFIX}{}", name.trim());
    let row = tx
        .query_opt(
            "SELECT t.id, t.title, t.status \
             FROM qm.tasks t \
             JOIN qm.task_labels l ON l.task_id = t.id \
             WHERE l.label = $1 \
               AND t.status <> 'closed' \
             ORDER BY CASE WHEN t.status = 'open' THEN 1 ELSE 0 END ASC, t.id ASC \
             LIMIT 1",
            &[&label],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check active task for schedule",
            source,
        })?;
    Ok(row.map(|r| ActiveScheduleTask {
        id: r.get(0),
        title: r.get(1),
        status: r.get(2),
    }))
}

async fn upsert_schedule_run_tx(
    tx: &Transaction<'_>,
    name: &str,
    outcome: &str,
    task_id: Option<&str>,
    state_json: &Value,
    actor: &str,
    now: SystemTime,
) -> Result<ScheduleRun, StoreError> {
    let state_text = serde_json::to_string(state_json).map_err(|err| {
        DomainError::InvalidInput(format!("serialize schedule state_json: {err}"))
    })?;
    let row = tx
        .query_one(
            "INSERT INTO qm.schedule_runs (name, last_eval_at, last_outcome, last_task_id, state_json, updated_at) \
             VALUES ($1, $2, $3, $4, $5::text::jsonb, $2) \
             ON CONFLICT (name) DO UPDATE \
             SET last_eval_at = EXCLUDED.last_eval_at, \
                 last_outcome = EXCLUDED.last_outcome, \
                 last_task_id = COALESCE(EXCLUDED.last_task_id, qm.schedule_runs.last_task_id), \
                 state_json = EXCLUDED.state_json, \
                 updated_at = EXCLUDED.updated_at \
             RETURNING name, last_eval_at, last_outcome, last_task_id, updated_at",
            &[&name, &now, &outcome, &task_id, &state_text],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "upsert qm.schedule_runs",
            source,
        })?;

    append_event_tx(
        tx,
        EVENT_SCHEDULE_EVALUATED,
        "schedule",
        name,
        actor,
        &json!({
            "outcome": outcome,
            "task_id": task_id,
            "state": state_json,
        }),
        now,
    )
    .await?;

    let last_eval_at: Option<SystemTime> = row.get(1);
    let updated_at: SystemTime = row.get(4);
    Ok(ScheduleRun {
        name: row.get(0),
        last_eval_at: last_eval_at.map(format_system_time_rfc3339),
        last_outcome: row.get(2),
        last_task_id: row.get(3),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

/// Discovers configured schedule markdown files under `dir` (`*.md`), ignoring
/// backup files (`*.bak-*`) and directories. Missing directories yield an empty
/// list rather than failing.
pub fn discover_configured_schedules(dir: &Path) -> Result<Vec<ConfiguredSchedule>, StoreError> {
    let entries = match fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if err.kind() == ErrorKind::NotFound => return Ok(Vec::new()),
        Err(source) => {
            return Err(StoreError::Io {
                path: dir.to_path_buf(),
                source,
            });
        }
    };

    let mut out = Vec::new();
    for entry in entries {
        let entry = entry.map_err(|source| StoreError::Io {
            path: dir.to_path_buf(),
            source,
        })?;
        let path = entry.path();
        if path.is_dir() {
            continue;
        }
        let Some(file_name) = path.file_name().and_then(|s| s.to_str()) else {
            continue;
        };
        if file_name.contains(".bak-") {
            continue;
        }
        let Some(stem) = file_name.strip_suffix(".md") else {
            continue;
        };
        if stem.is_empty() {
            continue;
        }

        let title = fs::read_to_string(&path).ok().and_then(|raw| {
            raw.lines()
                .map(str::trim)
                .find(|line| !line.is_empty())
                .map(|line| line.trim_start_matches('#').trim().to_string())
                .filter(|line| !line.is_empty())
        });

        out.push(ConfiguredSchedule {
            name: stem.to_string(),
            file_path: path.display().to_string(),
            title,
        });
    }

    out.sort_by(|a, b| a.name.cmp(&b.name));
    Ok(out)
}

/// Loads non-closed scheduled tasks that are currently stuck (either via a
/// recorded `schedule.stuck` event or live `open`/`blocked`/`escalated` state),
/// sorted by `(schedule_name, task_id)`. Shared by `Store::catchup` and
/// `Store::list_schedules`.
pub(crate) async fn load_stuck_scheduled_tasks_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<StuckScheduledTask>, StoreError> {
    let label_pattern = format!("{SCHEDULE_LABEL_PREFIX}%");
    let rows = tx
        .query(
            "SELECT t.id, t.title, t.status, t.updated_at, lbl.label, \
                    ev.event_id, ev.kind, ev.payload::text, ev.created_at, \
                    rl.state, rl.escalated_why, \
                    EXISTS ( \
                        SELECT 1 FROM qm.events df \
                        WHERE df.entity_type = 'task' \
                          AND df.entity_id = t.id \
                          AND df.kind = $4 \
                    ) AS has_dispatch_failure \
             FROM qm.tasks t \
             JOIN LATERAL ( \
                 SELECT l.label \
                 FROM qm.task_labels l \
                 WHERE l.task_id = t.id \
                   AND l.label LIKE $1 \
                 ORDER BY l.label ASC \
                 LIMIT 1 \
             ) lbl ON TRUE \
             LEFT JOIN LATERAL ( \
                 SELECT event_id, kind, payload, created_at \
                 FROM qm.events e \
                 WHERE e.entity_type = 'task' \
                   AND e.entity_id = t.id \
                   AND e.kind IN ($2, $3) \
                 ORDER BY e.seq DESC \
                 LIMIT 1 \
             ) ev ON TRUE \
             LEFT JOIN qm.review_loops rl ON rl.task_id = t.id \
             WHERE t.status <> 'closed' \
             ORDER BY lbl.label ASC, t.id ASC",
            &[
                &label_pattern,
                &EVENT_SCHEDULE_STUCK,
                &EVENT_SCHEDULE_STUCK_CLEARED,
                &EVENT_TASK_DISPATCH_FAILED,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load stuck scheduled tasks",
            source,
        })?;

    let mut out = Vec::new();
    for row in rows {
        let task_id: String = row.get(0);
        let title: String = row.get(1);
        let status: String = row.get(2);
        let updated_at: SystemTime = row.get(3);
        let label: String = row.get(4);
        let Some(default_schedule_name) = label.strip_prefix(SCHEDULE_LABEL_PREFIX) else {
            continue;
        };
        if default_schedule_name.is_empty() {
            continue;
        }
        let ev_id: Option<String> = row.get(5);
        let ev_kind: Option<String> = row.get(6);
        let ev_payload: Option<String> = row.get(7);
        let ev_created_at: Option<SystemTime> = row.get(8);
        let rl_state: Option<String> = row.get(9);
        let rl_escalated_why: Option<String> = row.get(10);
        let has_dispatch_failure: bool = row.get(11);

        if ev_kind.as_deref() == Some(EVENT_SCHEDULE_STUCK) {
            let parsed: Value = ev_payload
                .as_deref()
                .and_then(|raw| serde_json::from_str(raw).ok())
                .unwrap_or(Value::Null);
            let schedule_name = parsed
                .get("schedule_name")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .unwrap_or(default_schedule_name)
                .to_string();
            let reason_code = parsed
                .get("reason_code")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .unwrap_or("stuck")
                .to_string();
            let summary = parsed
                .get("summary")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            let detected_at = format_system_time_rfc3339(ev_created_at.unwrap_or(updated_at));
            out.push(StuckScheduledTask {
                task_id,
                schedule_name,
                title,
                status,
                reason_code,
                summary,
                detected_at,
                event_id: ev_id.unwrap_or_default(),
            });
            continue;
        }

        // Surface live open/blocked/escalated scheduled tasks even before the
        // next reconciler tick records a schedule.stuck event.
        let fallback = if status == "open" {
            if has_dispatch_failure {
                Some((
                    "dispatch_failed_open",
                    "task is open after dispatch failure",
                ))
            } else {
                Some(("task_open", "scheduled task is open and unclaimed"))
            }
        } else if status == "blocked" {
            Some(("task_blocked", "scheduled task is blocked"))
        } else if rl_state.as_deref() == Some(REVIEW_STATE_ESCALATED) {
            if rl_escalated_why.as_deref() == Some(ESCALATION_AWAITING_ATTESTATION) {
                Some((
                    "awaiting_attestation",
                    "review routed to operator for attestation",
                ))
            } else {
                Some((
                    "review_escalated",
                    "review loop escalated for operator attention",
                ))
            }
        } else {
            None
        };

        if let Some((reason_code, summary)) = fallback {
            out.push(StuckScheduledTask {
                task_id,
                schedule_name: default_schedule_name.to_string(),
                title,
                status,
                reason_code: reason_code.to_string(),
                summary: summary.to_string(),
                detected_at: format_system_time_rfc3339(updated_at),
                event_id: String::new(),
            });
        }
    }

    out.sort_by(|a, b| {
        a.schedule_name
            .cmp(&b.schedule_name)
            .then_with(|| a.task_id.cmp(&b.task_id))
    });
    Ok(out)
}

/// Outer-joins configured schedule files with `qm_core.schedule_runs` rows by
/// schedule name, sorted alphabetically.
pub fn merge_schedules(
    configured: Vec<ConfiguredSchedule>,
    runs: Vec<ScheduleRun>,
) -> Vec<ScheduleEntry> {
    merge_schedules_with_stuck(configured, runs, Vec::new())
}

/// Outer-joins configured schedule files, `qm.schedule_runs` rows, and stuck
/// scheduled tasks by schedule name, sorted alphabetically.
pub fn merge_schedules_with_stuck(
    configured: Vec<ConfiguredSchedule>,
    runs: Vec<ScheduleRun>,
    stuck_tasks: Vec<StuckScheduledTask>,
) -> Vec<ScheduleEntry> {
    let mut by_name: BTreeMap<String, ScheduleEntry> = BTreeMap::new();

    for cfg in configured {
        by_name.insert(
            cfg.name.clone(),
            ScheduleEntry {
                name: cfg.name,
                configured: true,
                file_path: Some(cfg.file_path),
                title: cfg.title,
                last_eval_at: None,
                last_outcome: None,
                last_task_id: None,
                stuck_tasks: Vec::new(),
            },
        );
    }

    for run in runs {
        let outcome = if run.last_outcome.is_empty() {
            None
        } else {
            Some(run.last_outcome)
        };
        let entry = by_name
            .entry(run.name.clone())
            .or_insert_with(|| ScheduleEntry {
                name: run.name,
                configured: false,
                file_path: None,
                title: None,
                last_eval_at: None,
                last_outcome: None,
                last_task_id: None,
                stuck_tasks: Vec::new(),
            });
        entry.last_eval_at = run.last_eval_at;
        entry.last_outcome = outcome;
        entry.last_task_id = run.last_task_id;
    }

    for stuck in stuck_tasks {
        let entry = by_name
            .entry(stuck.schedule_name.clone())
            .or_insert_with(|| ScheduleEntry {
                name: stuck.schedule_name.clone(),
                configured: false,
                file_path: None,
                title: None,
                last_eval_at: None,
                last_outcome: None,
                last_task_id: None,
                stuck_tasks: Vec::new(),
            });
        entry.stuck_tasks.push(stuck);
    }

    by_name.into_values().collect()
}

#[cfg(test)]
mod tests {
    use std::time::{SystemTime, UNIX_EPOCH};

    use super::*;

    fn temp_test_dir(tag: &str) -> std::path::PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "qm-store-schedules-{tag}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn discovers_markdown_schedules_and_ignores_backups() {
        let dir = temp_test_dir("discover");
        fs::write(
            dir.join("daily-distill.md"),
            "Automation: Daily distillation\n\nDetails here.\n",
        )
        .unwrap();
        fs::write(
            dir.join("daily-distill.md.bak-20261218T223526"),
            "old backup\n",
        )
        .unwrap();
        fs::write(dir.join("stale.bak-20261219.md"), "backup with .md\n").unwrap();
        fs::write(dir.join("notes.txt"), "not markdown\n").unwrap();
        fs::write(dir.join("resolve-linear.md"), "\n# Linear Sweep\n").unwrap();

        let found = discover_configured_schedules(&dir).unwrap();
        let _ = fs::remove_dir_all(&dir);

        assert_eq!(found.len(), 2);
        assert_eq!(found[0].name, "daily-distill");
        assert_eq!(
            found[0].title.as_deref(),
            Some("Automation: Daily distillation")
        );
        assert_eq!(found[1].name, "resolve-linear");
        assert_eq!(found[1].title.as_deref(), Some("Linear Sweep"));
    }

    #[test]
    fn missing_schedules_directory_returns_empty() {
        let missing = std::env::temp_dir().join("qm-store-does-not-exist-schedules");
        let found = discover_configured_schedules(&missing).unwrap();
        assert!(found.is_empty());
    }

    #[test]
    fn merges_configured_and_run_state() {
        let configured = vec![
            ConfiguredSchedule {
                name: "alpha".to_string(),
                file_path: "/tmp/alpha.md".to_string(),
                title: Some("Alpha".to_string()),
            },
            ConfiguredSchedule {
                name: "beta".to_string(),
                file_path: "/tmp/beta.md".to_string(),
                title: Some("Beta".to_string()),
            },
        ];
        let runs = vec![
            ScheduleRun {
                name: "beta".to_string(),
                last_eval_at: Some("2026-12-21T12:00:00Z".to_string()),
                last_outcome: "dispatched".to_string(),
                last_task_id: Some("t-123".to_string()),
                updated_at: "2026-12-21T12:00:00Z".to_string(),
            },
            ScheduleRun {
                name: "gamma".to_string(),
                last_eval_at: None,
                last_outcome: "skipped_active".to_string(),
                last_task_id: None,
                updated_at: "2026-12-21T12:00:00Z".to_string(),
            },
        ];

        let merged = merge_schedules(configured, runs);
        assert_eq!(merged.len(), 3);

        assert_eq!(merged[0].name, "alpha");
        assert!(merged[0].configured);
        assert!(merged[0].last_outcome.is_none());

        assert_eq!(merged[1].name, "beta");
        assert!(merged[1].configured);
        assert_eq!(merged[1].last_outcome.as_deref(), Some("dispatched"));
        assert_eq!(merged[1].last_task_id.as_deref(), Some("t-123"));

        assert_eq!(merged[2].name, "gamma");
        assert!(!merged[2].configured);
        assert_eq!(merged[2].last_outcome.as_deref(), Some("skipped_active"));
    }
}
