use std::time::{Duration, SystemTime};

use deadpool_postgres::{Manager, ManagerConfig, Pool, RecyclingMethod, Runtime};
use serde_json::{json, Map, Value};
use tokio_postgres::error::SqlState;
use tokio_postgres::{Config as PgConfig, IsolationLevel, NoTls, Transaction};

use crate::error::{LeaseHeldInfo, StoreError};
use crate::ids::{
    clean_labels, escape_like, generate_short_id, id_prefix, is_valid_idempotency_key,
    is_valid_lease_id, is_valid_lease_resource, mint_protocol_id, mint_tag, opx_lock_id,
    repo_key_from_labels, require_task_id, valid_task_id, EXTERNAL_DEP_PREFIX, REPO_LABEL_PREFIX,
    TASK_ID_ATTEMPTS,
};
use crate::models::{
    is_valid_dep_type, is_valid_task_kind, is_valid_task_status, CreateTaskInput, EventRow,
    JournalEntry, LeaseAcquireInput, LeaseActor, LeaseHolder, LeaseReleaseInput, LeaseRenewInput,
    LeaseResult, ResourceLease, ResourceLeaseEvent, SetTaskHoldInput, TaskDetail, TaskHold,
    TaskListFilter, TaskNote, TaskSummary, DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY,
    DEP_BLOCKS, DEP_PARENT_CHILD, LEASE_END_RELEASED, LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS,
    LEASE_STATE_EXPIRED, LEASE_STATE_HELD, LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS,
    LEASE_TTL_MAX_SECS, LEASE_TTL_MIN_SECS, PROTOCOL_VERSION, TASK_KIND_DEFAULT,
};
use crate::store::{
    fetch_lease_events, fetch_leases, fetch_list_tasks, fetch_schema_status, fetch_show_lease,
    fetch_task_detail, fetch_task_hold, fetch_task_holds, validate_schema_status, ConnectConfig,
    DEFAULT_PG_DB,
};
use crate::time::{format_system_time_rfc3339, parse_rfc3339_utc, truncate_to_micros};

pub const QM_ALLOW_LIVE_WRITES_ENV: &str = "QM_ALLOW_LIVE_WRITES";

const LEASE_IDEMPOTENCY_FAMILY: &str = "lease";
const DEFAULT_DETAIL_NOTES: i64 = 20;

/// Enforces the strangler-period guard against accidental writes to the live
/// `quartermaster` database unless `QM_ALLOW_LIVE_WRITES=1` is set.
// Strangler-period guard: comes out at cutover (phase 6).
pub fn check_live_write_guard(config: &ConnectConfig) -> Result<(), StoreError> {
    let allow = std::env::var(QM_ALLOW_LIVE_WRITES_ENV)
        .map(|v| v.trim() == "1")
        .unwrap_or(false);
    check_live_write_guard_with(config, allow)
}

pub(crate) fn check_live_write_guard_with(
    config: &ConnectConfig,
    allow_live_writes: bool,
) -> Result<(), StoreError> {
    if config.dbname == DEFAULT_PG_DB && !allow_live_writes {
        return Err(StoreError::LiveWritesRefused {
            host: config.host.clone(),
            dbname: config.dbname.clone(),
        });
    }
    Ok(())
}

/// Write-capable pooled Postgres store handle.
///
/// Separate from the read-only [`crate::Store`]: sessions opened by `WriteStore`
/// do NOT set `default_transaction_read_only=on`, and every write executes inside
/// an explicit transaction.
#[derive(Clone)]
pub struct WriteStore {
    pool: Pool,
    config: ConnectConfig,
}

impl WriteStore {
    /// Connects a write-capable pool after enforcing the strangler-period live-write
    /// guard and verifying schema version 16.
    pub async fn connect(config: ConnectConfig) -> Result<Self, StoreError> {
        check_live_write_guard(&config)?;

        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&config.host);
        pg_cfg.dbname(&config.dbname);
        pg_cfg.user(&config.user);
        // Deliberately do NOT set default_transaction_read_only=on on writer sessions.

        let mgr_cfg = ManagerConfig {
            recycling_method: RecyclingMethod::Fast,
        };
        let mgr = Manager::from_config(pg_cfg, NoTls, mgr_cfg);
        let pool = Pool::builder(mgr)
            .max_size(config.max_pool_size.max(1))
            .runtime(Runtime::Tokio1)
            .build()
            .map_err(|err| StoreError::CannotConnect {
                host: config.host.clone(),
                dbname: config.dbname.clone(),
                user: config.user.clone(),
                detail: err.to_string(),
            })?;

        let store = Self { pool, config };
        let _ = store.get_conn_for_connect().await?;
        let status = fetch_schema_status(&mut store.get_conn().await?).await?;
        validate_schema_status(&status)?;
        Ok(store)
    }

    /// Connects a write-capable pool using [`ConnectConfig::from_env`].
    pub async fn connect_env() -> Result<Self, StoreError> {
        Self::connect(ConnectConfig::from_env()).await
    }

    pub fn config(&self) -> &ConnectConfig {
        &self.config
    }

    async fn get_conn_for_connect(&self) -> Result<deadpool_postgres::Object, StoreError> {
        self.pool
            .get()
            .await
            .map_err(|err| StoreError::CannotConnect {
                host: self.config.host.clone(),
                dbname: self.config.dbname.clone(),
                user: self.config.user.clone(),
                detail: err.to_string(),
            })
    }

    async fn get_conn(&self) -> Result<deadpool_postgres::Object, StoreError> {
        self.pool.get().await.map_err(|err| match err {
            deadpool_postgres::PoolError::Backend(pg_err) => StoreError::CannotConnect {
                host: self.config.host.clone(),
                dbname: self.config.dbname.clone(),
                user: self.config.user.clone(),
                detail: pg_err.to_string(),
            },
            other => StoreError::Pool(other.to_string()),
        })
    }

    /// Returns whether the writer session has `default_transaction_read_only = on`
    /// (expected to be `false` for a writer pool).
    pub async fn is_read_only(&self) -> Result<bool, StoreError> {
        let client = self.get_conn().await?;
        let row = client
            .query_one("SHOW default_transaction_read_only", &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "check default_transaction_read_only",
                source,
            })?;
        let val: String = row.get(0);
        Ok(val.eq_ignore_ascii_case("on"))
    }

    /// Reads one task with its labels, dependencies, and recent notes.
    pub async fn task_detail(&self, id: &str, note_limit: i64) -> Result<TaskDetail, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_detail(&mut client, id, note_limit).await
    }

    /// Lists tasks matching `filter`.
    pub async fn list_tasks(
        &self,
        filter: &TaskListFilter,
    ) -> Result<Vec<TaskSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_list_tasks(&mut client, filter).await
    }

    /// Reads all notes for `task_id` in ascending sequence order (matching Go `ListNotes`).
    pub async fn list_notes(&self, task_id: &str) -> Result<Vec<TaskNote>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin read-only transaction",
                source,
            })?;
        require_task_exists(&tx, &task_id).await?;
        let rows = tx
            .query(
                "SELECT id, seq, actor, body, created_at \
                 FROM qm_core.task_notes \
                 WHERE task_id = $1 \
                 ORDER BY seq ASC, id ASC",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list task notes",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;
        Ok(rows
            .into_iter()
            .map(|r| {
                let created_at: SystemTime = r.get(4);
                TaskNote {
                    id: r.get(0),
                    seq: r.get(1),
                    actor: r.get(2),
                    body: r.get(3),
                    created_at: format_system_time_rfc3339(created_at),
                }
            })
            .collect())
    }

    // -----------------------------------------------------------------------
    // Task lifecycle writes
    // -----------------------------------------------------------------------

    /// Creates a new open task using Go's ID generation, prefix resolution,
    /// same-repo child dotted IDs (`<parent>.<N>`), label inheritance, and
    /// collision-retry semantics.
    pub async fn create_task(&self, input: &CreateTaskInput) -> Result<TaskDetail, StoreError> {
        self.create_task_with_short_id(input, generate_short_id)
            .await
    }

    /// Variant of [`Self::create_task`] accepting a custom short-ID generator
    /// for deterministic collision-retry tests.
    pub async fn create_task_with_short_id<F>(
        &self,
        input: &CreateTaskInput,
        mut next_short_id: F,
    ) -> Result<TaskDetail, StoreError>
    where
        F: FnMut() -> Result<String, StoreError>,
    {
        let title = input.title.trim();
        if title.is_empty() {
            return Err(StoreError::InvalidInput(
                "task title is required".to_string(),
            ));
        }

        let priority = input.priority.unwrap_or(DEFAULT_TASK_PRIORITY);
        if !(0..=4).contains(&priority) {
            return Err(StoreError::InvalidInput(format!(
                "priority {priority} out of range [0, 4]"
            )));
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
            return Err(StoreError::InvalidInput(format!(
                "invalid task kind {task_kind:?}"
            )));
        }

        let mut labels = clean_labels(&input.labels)?;
        if let Some(repo_raw) = &input.repo {
            let repo = repo_raw.trim();
            if repo.is_empty() {
                return Err(StoreError::InvalidInput(
                    "repo key cannot be empty".to_string(),
                ));
            }
            if repo.contains(['\n', '\r', '\0']) {
                return Err(StoreError::InvalidInput(format!(
                    "invalid repo key {repo:?}"
                )));
            }
            if let Some(existing) = repo_key_from_labels(&labels) {
                if existing != repo {
                    return Err(StoreError::InvalidInput(format!(
                        "repo {repo:?} conflicts with label repo:{existing}"
                    )));
                }
            } else {
                let repo_label = format!("{REPO_LABEL_PREFIX}{repo}");
                if !labels.iter().any(|l| l == &repo_label) {
                    labels.push(repo_label);
                }
            }
        }

        let explicit_id = input
            .explicit_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        if let Some(eid) = explicit_id {
            if !valid_task_id(eid) {
                return Err(StoreError::InvalidInput(format!("invalid task id {eid:?}")));
            }
        }

        let parent = input
            .parent
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        if explicit_id.is_some() && parent.is_some() {
            return Err(StoreError::InvalidInput(
                "a child task takes no explicit id; its id names its parent".to_string(),
            ));
        }
        if let Some(p) = parent {
            if !valid_task_id(p) {
                return Err(StoreError::InvalidInput(format!(
                    "invalid parent task id {p:?}"
                )));
            }
        }

        let mut blocked_by: Vec<String> = Vec::new();
        for raw in &input.blocked_by {
            let dep = raw.trim();
            if !dep.is_empty() && !blocked_by.iter().any(|d| d == dep) {
                blocked_by.push(dep.to_string());
            }
        }

        let assignee = input.assignee.as_deref().map(str::trim).unwrap_or("");
        let default_repo_key = input
            .default_repo_key
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let defer_until = input.defer_until.map(truncate_to_micros);

        let mut client = self.get_conn().await?;
        let mut tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin task create tx"))?;

        let child_repo = repo_key_from_labels(&labels);
        let mut dotted = false;
        if let Some(parent_id) = parent {
            require_task_exists(&tx, parent_id).await?;
            let parent_label_rows = tx
                .query(
                    "SELECT label FROM qm_core.task_labels WHERE task_id = $1 ORDER BY label ASC",
                    &[&parent_id],
                )
                .await
                .map_err(|source| map_pg_error(source, "read parent labels"))?;
            let parent_labels: Vec<String> =
                parent_label_rows.into_iter().map(|r| r.get(0)).collect();
            let parent_repo = repo_key_from_labels(&parent_labels);
            let eff_parent_repo = parent_repo.as_deref().or(default_repo_key);

            match child_repo.as_deref() {
                None => {
                    dotted = true;
                    if let Some(pr) = parent_repo {
                        let inherited = format!("{REPO_LABEL_PREFIX}{pr}");
                        if !labels.iter().any(|l| l == &inherited) {
                            labels.push(inherited);
                        }
                    }
                }
                Some(cr) if Some(cr) == parent_repo.as_deref() || Some(cr) == eff_parent_repo => {
                    dotted = true;
                }
                Some(_) => {}
            }
        }

        if dotted {
            let parent_id = parent.expect("dotted implies parent");
            // Match Go's exact advisory lock expression so Rust and Go serialize
            // concurrent dotted child allocations for the same parent.
            tx.execute(
                "SELECT pg_advisory_xact_lock(hashtextextended('qm_task_children:' || $1, 0))",
                &[&parent_id],
            )
            .await
            .map_err(|source| map_pg_error(source, "lock parent task children"))?;
        }

        let mut allocated_id = String::new();
        for attempt in 0..=TASK_ID_ATTEMPTS {
            if attempt >= TASK_ID_ATTEMPTS {
                return Err(StoreError::Conflict(format!(
                    "could not allocate a unique task id after {TASK_ID_ATTEMPTS} attempts"
                )));
            }
            let cand = if let Some(eid) = explicit_id {
                eid.to_string()
            } else if dotted {
                next_child_id(&tx, parent.expect("dotted implies parent")).await?
            } else {
                let short = next_short_id()?;
                let repo_for_prefix = child_repo.as_deref().or(default_repo_key);
                let prefix = id_prefix(input.id_prefix.as_deref(), repo_for_prefix);
                format!("{prefix}-{short}")
            };

            if !valid_task_id(&cand) {
                return Err(StoreError::InvalidInput(format!(
                    "generated task id {cand:?} is invalid"
                )));
            }

            let inserted = insert_task_row(
                &mut tx,
                &cand,
                title,
                &input.description,
                &input.design,
                &input.acceptance_criteria,
                priority,
                issue_type,
                task_kind,
                assignee,
                parent,
                defer_until,
            )
            .await?;

            if !inserted {
                if let Some(eid) = explicit_id {
                    return Err(StoreError::Conflict(format!("task {eid} already exists")));
                }
                continue;
            }
            allocated_id = cand;
            break;
        }

        for label in &labels {
            tx.execute(
                "INSERT INTO qm_core.task_labels (task_id, label) \
                 VALUES ($1, $2) ON CONFLICT DO NOTHING",
                &[&allocated_id, label],
            )
            .await
            .map_err(|source| map_pg_error(source, "insert task label"))?;
        }

        if let Some(parent_id) = parent {
            insert_dep_tx(&tx, &allocated_id, parent_id, DEP_PARENT_CHILD).await?;
        }
        for dep in &blocked_by {
            insert_dep_tx(&tx, &allocated_id, dep, DEP_BLOCKS).await?;
        }

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit task create tx"))?;

        fetch_task_detail(&mut client, &allocated_id, DEFAULT_DETAIL_NOTES).await
    }

    /// Appends one normalized note under Go's per-task advisory lock, taking
    /// `MAX(seq) + 1` and bumping `updated_at` on non-closed tasks.
    pub async fn add_note(
        &self,
        task_id: &str,
        actor: &str,
        body: &str,
    ) -> Result<TaskNote, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        if body.trim().is_empty() {
            return Err(StoreError::InvalidInput(
                "note body is required".to_string(),
            ));
        }
        if body.contains('\0') {
            return Err(StoreError::InvalidInput(
                "note body contains NUL".to_string(),
            ));
        }
        let actor = actor.trim();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin add note tx"))?;

        // Match Go's exact advisory lock expression so concurrent note appenders
        // assign gap-free contiguous seq numbers.
        tx.execute(
            "SELECT pg_advisory_xact_lock(hashtextextended('qm_task_notes:' || $1, 0))",
            &[&task_id],
        )
        .await
        .map_err(|source| map_pg_error(source, "lock task notes"))?;

        require_task_exists(&tx, &task_id).await?;
        touch_task_tx(&tx, &task_id).await?;

        let row = tx
            .query_one(
                "INSERT INTO qm_core.task_notes (task_id, seq, actor, body) \
                 SELECT $1, COALESCE(MAX(seq), 0) + 1, $2, $3 \
                 FROM qm_core.task_notes WHERE task_id = $1 \
                 RETURNING id, seq, created_at",
                &[&task_id, &actor, &body],
            )
            .await
            .map_err(|source| map_pg_error(source, "insert task note"))?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit add note tx"))?;

        let created_at: SystemTime = row.get(2);
        Ok(TaskNote {
            id: row.get(0),
            seq: row.get(1),
            actor: actor.to_string(),
            body: body.to_string(),
            created_at: format_system_time_rfc3339(created_at),
        })
    }

    /// Moves a non-closed task to `open`, `in_progress`, `blocked`, `needs_me`,
    /// or `paused`. Refuses `closed` because closing belongs to Phase 3's
    /// verification chain.
    pub async fn set_status(&self, task_id: &str, status: &str) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let status = status.trim();
        if status == "closed" {
            return Err(StoreError::CloseNotSupported);
        }
        if !is_valid_task_status(status) {
            return Err(StoreError::InvalidStatus(status.to_string()));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin set status tx"))?;

        let affected = tx
            .execute(
                "UPDATE qm_core.tasks \
                 SET status = $2, updated_at = now() \
                 WHERE id = $1 AND status <> 'closed'",
                &[&task_id, &status],
            )
            .await
            .map_err(|source| map_pg_error(source, "update task status"))?;

        if affected == 0 {
            return Err(explain_no_update(&tx, &task_id).await);
        }

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit set status tx"))?;

        fetch_task_detail(&mut client, &task_id, DEFAULT_DETAIL_NOTES).await
    }

    /// Atomically assigns a non-closed task to `actor` and sets `status = 'in_progress'`.
    /// Succeeds idempotently if already claimed by `actor`; fails with
    /// [`StoreError::AlreadyClaimed`] if another actor already holds it.
    pub async fn claim_task(&self, task_id: &str, actor: &str) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let actor = actor.trim();
        if actor.is_empty() {
            return Err(StoreError::InvalidInput(
                "claim requires an actor".to_string(),
            ));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin claim tx"))?;

        let affected = tx
            .execute(
                "UPDATE qm_core.tasks \
                 SET assignee = $2, status = 'in_progress', updated_at = now() \
                 WHERE id = $1 AND status <> 'closed' AND (assignee = '' OR assignee = $2)",
                &[&task_id, &actor],
            )
            .await
            .map_err(|source| map_pg_error(source, "claim task"))?;

        if affected == 0 {
            let row = tx
                .query_opt(
                    "SELECT status, assignee FROM qm_core.tasks WHERE id = $1",
                    &[&task_id],
                )
                .await
                .map_err(|source| map_pg_error(source, "read task for claim conflict"))?;
            let Some(row) = row else {
                return Err(StoreError::TaskNotFound(task_id));
            };
            let status: String = row.get(0);
            let assignee: String = row.get(1);
            if status == "closed" {
                return Err(StoreError::InvalidTransition(format!(
                    "task {task_id} is closed"
                )));
            }
            return Err(StoreError::AlreadyClaimed { task_id, assignee });
        }

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit claim tx"))?;

        fetch_task_detail(&mut client, &task_id, DEFAULT_DETAIL_NOTES).await
    }

    /// Clears `assignee` and returns a non-closed task to `open`.
    pub async fn unclaim_task(&self, task_id: &str) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin unclaim tx"))?;

        let affected = tx
            .execute(
                "UPDATE qm_core.tasks \
                 SET assignee = '', status = 'open', updated_at = now() \
                 WHERE id = $1 AND status <> 'closed'",
                &[&task_id],
            )
            .await
            .map_err(|source| map_pg_error(source, "unclaim task"))?;

        if affected == 0 {
            return Err(explain_no_update(&tx, &task_id).await);
        }

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit unclaim tx"))?;

        fetch_task_detail(&mut client, &task_id, DEFAULT_DETAIL_NOTES).await
    }

    /// Adds (`on = true`) or removes (`on = false`) one label on `task_id`.
    pub async fn set_label(
        &self,
        task_id: &str,
        label: &str,
        on: bool,
    ) -> Result<Vec<String>, StoreError> {
        self.set_labels(task_id, &[label.to_string()], on).await
    }

    /// Atomically adds or removes one or more labels on `task_id`, returning
    /// the task's sorted labels after the update.
    pub async fn set_labels(
        &self,
        task_id: &str,
        raw_labels: &[String],
        on: bool,
    ) -> Result<Vec<String>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let labels = clean_labels(raw_labels)?;
        if labels.is_empty() {
            return Err(StoreError::InvalidInput("label is required".to_string()));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin label tx"))?;

        require_task_exists(&tx, &task_id).await?;
        for label in &labels {
            if on {
                tx.execute(
                    "INSERT INTO qm_core.task_labels (task_id, label) \
                     VALUES ($1, $2) ON CONFLICT DO NOTHING",
                    &[&task_id, label],
                )
                .await
                .map_err(|source| map_pg_error(source, "add task label"))?;
            } else {
                tx.execute(
                    "DELETE FROM qm_core.task_labels WHERE task_id = $1 AND label = $2",
                    &[&task_id, label],
                )
                .await
                .map_err(|source| map_pg_error(source, "remove task label"))?;
            }
        }
        touch_task_tx(&tx, &task_id).await?;

        let rows = tx
            .query(
                "SELECT label FROM qm_core.task_labels WHERE task_id = $1 ORDER BY label ASC",
                &[&task_id],
            )
            .await
            .map_err(|source| map_pg_error(source, "read task labels"))?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit label tx"))?;

        Ok(rows.into_iter().map(|r| r.get(0)).collect())
    }

    /// Adds a dependency edge (`blocks` by default). Targets starting with
    /// `"external:"` are stored as external references; `blocks` edges refuse cycles.
    pub async fn add_dep(
        &self,
        task_id: &str,
        depends_on: &str,
        dep_type: Option<&str>,
    ) -> Result<(), StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let depends_on = depends_on.trim();
        if depends_on.is_empty() {
            return Err(StoreError::InvalidInput(
                "dependency target is required".to_string(),
            ));
        }
        let dep_type = dep_type
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEP_BLOCKS);
        if !is_valid_dep_type(dep_type) {
            return Err(StoreError::InvalidInput(format!(
                "invalid dependency type {dep_type:?}"
            )));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin add dep tx"))?;

        require_task_exists(&tx, &task_id).await?;
        insert_dep_tx(&tx, &task_id, depends_on, dep_type).await?;
        touch_task_tx(&tx, &task_id).await?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit add dep tx"))?;
        Ok(())
    }

    /// Removes the dependency edge of `dep_type` (or any type when `None` / empty).
    pub async fn remove_dep(
        &self,
        task_id: &str,
        depends_on: &str,
        dep_type: Option<&str>,
    ) -> Result<(), StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let depends_on = depends_on.trim();
        if depends_on.is_empty() {
            return Err(StoreError::InvalidInput(
                "dependency target is required".to_string(),
            ));
        }
        let dep_type = dep_type.map(str::trim).unwrap_or("");
        if !dep_type.is_empty() && !is_valid_dep_type(dep_type) {
            return Err(StoreError::InvalidInput(format!(
                "invalid dependency type {dep_type:?}"
            )));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin remove dep tx"))?;

        let affected = tx
            .execute(
                "DELETE FROM qm_core.task_dependencies \
                 WHERE task_id = $1 \
                   AND (depends_on_task_id = $2 OR depends_on_external = $2) \
                   AND ($3 = '' OR dep_type = $3)",
                &[&task_id, &depends_on, &dep_type],
            )
            .await
            .map_err(|source| map_pg_error(source, "remove task dependency"))?;

        if affected == 0 {
            require_task_exists(&tx, &task_id).await?;
            return Err(StoreError::NotFound(format!(
                "dependency {task_id} -> {depends_on}"
            )));
        }
        touch_task_tx(&tx, &task_id).await?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit remove dep tx"))?;
        Ok(())
    }

    // -----------------------------------------------------------------------
    // Task holds (qm_core.task_holds, separate from tasks.status)
    // -----------------------------------------------------------------------

    /// Creates or replaces a hold on `input.task_id` in `qm_core.task_holds`.
    pub async fn set_task_hold(&self, input: &SetTaskHoldInput) -> Result<TaskHold, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let job_id = input
            .job_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);
        let at = truncate_to_micros(input.at.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin set task hold tx"))?;

        require_task_exists(&tx, &task_id).await?;
        let row = tx
            .query_one(
                "INSERT INTO qm_core.task_holds (task_id, job_id, reason, by_actor, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 ON CONFLICT (task_id) DO UPDATE \
                 SET job_id = EXCLUDED.job_id, \
                     reason = EXCLUDED.reason, \
                     by_actor = EXCLUDED.by_actor, \
                     created_at = EXCLUDED.created_at \
                 RETURNING task_id, job_id, reason, by_actor, created_at",
                &[&task_id, &job_id, &input.reason, &input.by_actor, &at],
            )
            .await
            .map_err(|source| map_pg_error(source, "upsert task hold"))?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit set task hold tx"))?;

        let created_at: SystemTime = row.get(4);
        Ok(TaskHold {
            task_id: row.get(0),
            job_id: row.get(1),
            reason: row.get(2),
            by_actor: row.get(3),
            created_at: format_system_time_rfc3339(created_at),
        })
    }

    /// Removes any active hold on `task_id`, returning `true` if one existed.
    pub async fn clear_task_hold(&self, task_id: &str) -> Result<bool, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin clear task hold tx"))?;

        let affected = tx
            .execute(
                "DELETE FROM qm_core.task_holds WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| map_pg_error(source, "clear task hold"))?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit clear task hold tx"))?;

        Ok(affected > 0)
    }

    /// Reads the active hold on `task_id`, if any.
    pub async fn get_task_hold(&self, task_id: &str) -> Result<Option<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_hold(&mut client, task_id).await
    }

    /// Lists all active task holds ordered by `task_id ASC`.
    pub async fn list_task_holds(&self) -> Result<Vec<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_holds(&mut client).await
    }

    // -----------------------------------------------------------------------
    // Resource leases (qm_core.resource_leases + resource_lease_events +
    // qm_core.events + qm_core.journal_entries + qm_core.idempotency_keys)
    // -----------------------------------------------------------------------

    /// Acquires a step-scoped resource lease with monotonic fencing token,
    /// mirroring Go's `acquireLease` (`leases.go`).
    pub async fn acquire_lease(
        &self,
        input: &LeaseAcquireInput,
    ) -> Result<LeaseResult, StoreError> {
        let resource = input.resource.trim();
        if !is_valid_lease_resource(resource) {
            return Err(StoreError::InvalidInput(format!(
                "resource {resource:?} must match ^[a-z][a-z0-9_.:/-]{{0,95}}$"
            )));
        }
        let task = require_task_id(&input.task, "task")?;
        let ttl_secs = match input.ttl_seconds {
            None | Some(0) => LEASE_TTL_DEFAULT_SECS,
            Some(s) => s,
        };
        check_lease_ttl(ttl_secs)?;

        let purpose = input.purpose.as_deref().unwrap_or("");
        check_lease_purpose(purpose)?;

        let key = input
            .key
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        if let Some(k) = key {
            if !is_valid_idempotency_key(k) {
                return Err(StoreError::InvalidInput(format!(
                    "key {k:?} is not a valid idempotency key"
                )));
            }
        }

        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let now_str = format_system_time_rfc3339(now);
        let request_digest = if key.is_some() {
            Some(lease_acquire_request_digest(
                resource, &task, ttl_secs, purpose,
            )?)
        } else {
            None
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin acquire lease tx"))?;

        // Lock idempotency key before resource lock, matching Go's lock order.
        if let Some(k) = key {
            let key_lock = opx_lock_id(&format!("sess:qmp-key:{LEASE_IDEMPOTENCY_FAMILY}:{k}"));
            tx.execute("SELECT pg_advisory_xact_lock($1)", &[&key_lock])
                .await
                .map_err(|source| map_pg_error(source, "lock lease idempotency key"))?;

            if let Some(existing) =
                read_idempotency_key_tx(&tx, LEASE_IDEMPOTENCY_FAMILY, k).await?
            {
                let want_digest = request_digest.as_deref().expect("digest present with key");
                if existing.request_digest != want_digest {
                    return Err(StoreError::KeyConflict {
                        family: LEASE_IDEMPOTENCY_FAMILY.to_string(),
                        key: k.to_string(),
                    });
                }
                if existing.state == "done" {
                    let mut cached: LeaseResult = serde_json::from_str(&existing.result_json)
                        .map_err(|err| {
                            StoreError::InvalidInput(format!(
                                "corrupt idempotency result for key {k:?}: {err}"
                            ))
                        })?;
                    cached.lease = refresh_lease_now_tx(&tx, cached.lease).await?;
                    cached.deduped = true;
                    tx.commit()
                        .await
                        .map_err(|source| map_pg_error(source, "commit deduped lease tx"))?;
                    return Ok(cached);
                }
            }
        }

        let res_lock = opx_lock_id(&format!("sess:lease:{resource}"));
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
            .await
            .map_err(|source| map_pg_error(source, "lock lease resource"))?;

        let (stored_fence, cur_opt) = read_lease_and_fence_tx(&tx, resource).await?;

        let mut cur_for_fence = cur_opt.clone();
        if let Some(mut cur) = cur_opt {
            if cur.state == LEASE_STATE_HELD {
                let exp = parse_rfc3339_utc(&cur.expires_at).map_err(|e| {
                    StoreError::InvalidInput(format!("corrupt lease expires_at: {e}"))
                })?;
                if now < exp {
                    if cur.holder.task == task {
                        let res = LeaseResult {
                            lease: cur,
                            outcome: "already_held".to_string(),
                            deduped: false,
                        };
                        if let Some(k) = key {
                            save_idempotency_key_tx(
                                &tx,
                                LEASE_IDEMPOTENCY_FAMILY,
                                k,
                                request_digest.as_deref().expect("digest"),
                                &res.lease.id,
                                &res,
                                now,
                            )
                            .await?;
                        }
                        tx.commit()
                            .await
                            .map_err(|source| map_pg_error(source, "commit already_held tx"))?;
                        return Ok(res);
                    }
                    return Err(StoreError::LeaseHeld(Box::new(LeaseHeldInfo {
                        resource: cur.resource,
                        lease_id: cur.id,
                        holder: cur.holder.task,
                        expires_at: cur.expires_at,
                        purpose: cur.purpose,
                    })));
                }

                // Held lease past its TTL: lazily expire it before issuing the new lease.
                let sys = LeaseActor::system("lease.ttl");
                end_lease_tx(
                    &tx,
                    &mut cur,
                    LEASE_STATE_EXPIRED,
                    LEASE_END_TTL,
                    Some(&sys),
                    now,
                    &now_str,
                )
                .await?;
                cur_for_fence = Some(cur);
            }
        }

        let prev_fence = stored_fence.max(cur_for_fence.as_ref().map(|c| c.fencing).unwrap_or(0));
        let fencing = prev_fence + 1;
        let lease_id = mint_protocol_id("lse")?;
        let expires_at = now + Duration::from_secs(ttl_secs as u64);
        let expires_str = format_system_time_rfc3339(expires_at);
        let holder_seen_at = if input.by.as_ref().is_some_and(|a| a.is_holder_worker(&task)) {
            Some(now_str.clone())
        } else {
            None
        };

        let lease = ResourceLease {
            v: PROTOCOL_VERSION,
            id: lease_id.clone(),
            resource: resource.to_string(),
            holder: LeaseHolder { task: task.clone() },
            purpose: purpose.to_string(),
            fencing,
            state: LEASE_STATE_HELD.to_string(),
            ttl_seconds: ttl_secs,
            acquired_at: now_str.clone(),
            expires_at: expires_str.clone(),
            renewed_at: None,
            ended_at: None,
            end_reason: String::new(),
            by: input.by.clone(),
            holder_seen_at,
            holder_missing_since: None,
        };

        save_lease_tx(&tx, &lease, expires_at).await?;

        let ev = ResourceLeaseEvent {
            v: PROTOCOL_VERSION,
            at: now_str.clone(),
            event: "acquired".to_string(),
            lease: lease.id.clone(),
            resource: lease.resource.clone(),
            holder: lease.holder.task.clone(),
            fencing: lease.fencing,
            expires_at: Some(expires_str),
            reason: String::new(),
            by: input.by.clone(),
        };
        append_lease_event_tx(&tx, &ev, now).await?;
        emit_lease_protocol_event_tx(&tx, &ev, now).await?;

        let res = LeaseResult {
            lease,
            outcome: "acquired".to_string(),
            deduped: false,
        };
        if let Some(k) = key {
            save_idempotency_key_tx(
                &tx,
                LEASE_IDEMPOTENCY_FAMILY,
                k,
                request_digest.as_deref().expect("digest"),
                &res.lease.id,
                &res,
                now,
            )
            .await?;
        }

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit acquire lease tx"))?;

        Ok(res)
    }

    /// Extends an active lease held by `input.task` while preserving its fencing token.
    /// If the lease is already past its TTL, marks it expired in the store and returns
    /// [`StoreError::LeaseNotFound`] so the caller acquires a fresh fencing token.
    pub async fn renew_lease(&self, input: &LeaseRenewInput) -> Result<LeaseResult, StoreError> {
        let lease_id = input.lease_id.trim();
        if !is_valid_lease_id(lease_id) {
            return Err(StoreError::InvalidInput(format!(
                "{lease_id:?} is not a lease id (lse-<12 hex>)"
            )));
        }
        let task = require_task_id(&input.task, "task")?;
        if let Some(ttl) = input.ttl_seconds {
            if ttl != 0 {
                check_lease_ttl(ttl)?;
            }
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let now_str = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin renew lease tx"))?;

        let Some(found) = find_lease_tx(&tx, lease_id).await? else {
            return Err(StoreError::LeaseNotFound(lease_id.to_string()));
        };

        let res_lock = opx_lock_id(&format!("sess:lease:{}", found.resource));
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
            .await
            .map_err(|source| map_pg_error(source, "lock lease resource"))?;

        let (_, cur_opt) = read_lease_and_fence_tx(&tx, &found.resource).await?;
        let Some(mut cur) = cur_opt else {
            return Err(StoreError::LeaseNotFound(format!(
                "{lease_id} has ended; acquire {} again",
                found.resource
            )));
        };
        if cur.id != lease_id {
            return Err(StoreError::LeaseNotFound(format!(
                "{lease_id} has ended; acquire {} again",
                found.resource
            )));
        }
        if cur.holder.task != task {
            return Err(StoreError::NotAuthorized(format!(
                "{} on {} is held by {}, not {}; only its holder renews or releases it",
                cur.id, cur.resource, cur.holder.task, task
            )));
        }

        if cur.state == LEASE_STATE_HELD {
            let exp = parse_rfc3339_utc(&cur.expires_at)
                .map_err(|e| StoreError::InvalidInput(format!("corrupt lease expires_at: {e}")))?;
            if now >= exp {
                let sys = LeaseActor::system("lease.ttl");
                end_lease_tx(
                    &tx,
                    &mut cur,
                    LEASE_STATE_EXPIRED,
                    LEASE_END_TTL,
                    Some(&sys),
                    now,
                    &now_str,
                )
                .await?;
                // Persist lazy TTL expiration before returning the error, matching Go.
                tx.commit()
                    .await
                    .map_err(|source| map_pg_error(source, "commit expired lease tx"))?;
                return Err(StoreError::LeaseNotFound(format!(
                    "{} on {} is expired (ttl); acquire {} again for a new fencing token",
                    cur.id, cur.resource, cur.resource
                )));
            }
        }

        if cur.state != LEASE_STATE_HELD {
            return Err(StoreError::LeaseNotFound(format!(
                "{} on {} is {} ({}); acquire {} again for a new fencing token",
                cur.id, cur.resource, cur.state, cur.end_reason, cur.resource
            )));
        }

        let ttl_secs = match input.ttl_seconds {
            Some(t) if t > 0 => t,
            _ => {
                if (LEASE_TTL_MIN_SECS..=LEASE_TTL_MAX_SECS).contains(&cur.ttl_seconds) {
                    cur.ttl_seconds
                } else {
                    LEASE_TTL_DEFAULT_SECS
                }
            }
        };

        let expires_at = now + Duration::from_secs(ttl_secs as u64);
        let expires_str = format_system_time_rfc3339(expires_at);
        cur.expires_at = expires_str.clone();
        cur.renewed_at = Some(now_str.clone());
        cur.ttl_seconds = ttl_secs;
        cur.holder_missing_since = None;
        if cur.holder_seen_at.is_none()
            && input.by.as_ref().is_some_and(|a| a.is_holder_worker(&task))
        {
            cur.holder_seen_at = Some(now_str.clone());
        }

        save_lease_tx(&tx, &cur, expires_at).await?;

        let ev = ResourceLeaseEvent {
            v: PROTOCOL_VERSION,
            at: now_str,
            event: "renewed".to_string(),
            lease: cur.id.clone(),
            resource: cur.resource.clone(),
            holder: cur.holder.task.clone(),
            fencing: cur.fencing,
            expires_at: Some(expires_str),
            reason: String::new(),
            by: input.by.clone(),
        };
        append_lease_event_tx(&tx, &ev, now).await?;
        emit_lease_protocol_event_tx(&tx, &ev, now).await?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit renew lease tx"))?;

        Ok(LeaseResult {
            lease: cur,
            outcome: "renewed".to_string(),
            deduped: false,
        })
    }

    /// Releases a lease held by `input.task`. Releasing an already-ended or
    /// superseded lease belonging to `input.task` is idempotent (`already_ended`).
    pub async fn release_lease(
        &self,
        input: &LeaseReleaseInput,
    ) -> Result<LeaseResult, StoreError> {
        let lease_id = input.lease_id.trim();
        if !is_valid_lease_id(lease_id) {
            return Err(StoreError::InvalidInput(format!(
                "{lease_id:?} is not a lease id (lse-<12 hex>)"
            )));
        }
        let task = require_task_id(&input.task, "task")?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let now_str = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| map_pg_error(source, "begin release lease tx"))?;

        let Some(found) = find_lease_tx(&tx, lease_id).await? else {
            return Err(StoreError::LeaseNotFound(lease_id.to_string()));
        };

        let res_lock = opx_lock_id(&format!("sess:lease:{}", found.resource));
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
            .await
            .map_err(|source| map_pg_error(source, "lock lease resource"))?;

        let (_, cur_opt) = read_lease_and_fence_tx(&tx, &found.resource).await?;
        let is_current = cur_opt.as_ref().is_some_and(|c| c.id == lease_id);

        if !is_current {
            let last = find_last_lease_event_tx(&tx, lease_id)
                .await?
                .or(found.last_event);
            if let Some(ev) = &last {
                if ev.holder != task {
                    return Err(StoreError::NotAuthorized(format!(
                        "{lease_id} was held by {}, not {task}",
                        ev.holder
                    )));
                }
            }
            let (state, end_reason, resource, holder, fencing) = match last {
                Some(ev) => {
                    let st = if ev.event == LEASE_STATE_EXPIRED {
                        LEASE_STATE_EXPIRED
                    } else {
                        LEASE_STATE_RELEASED
                    };
                    (
                        st.to_string(),
                        ev.reason,
                        ev.resource,
                        ev.holder,
                        ev.fencing,
                    )
                }
                None => (
                    LEASE_STATE_RELEASED.to_string(),
                    String::new(),
                    found.resource,
                    task,
                    0,
                ),
            };
            tx.commit()
                .await
                .map_err(|source| map_pg_error(source, "commit already_ended release tx"))?;
            return Ok(LeaseResult {
                lease: ResourceLease {
                    v: PROTOCOL_VERSION,
                    id: lease_id.to_string(),
                    resource,
                    holder: LeaseHolder { task: holder },
                    purpose: String::new(),
                    fencing,
                    state,
                    ttl_seconds: 0,
                    acquired_at: String::new(),
                    expires_at: String::new(),
                    renewed_at: None,
                    ended_at: None,
                    end_reason,
                    by: None,
                    holder_seen_at: None,
                    holder_missing_since: None,
                },
                outcome: "already_ended".to_string(),
                deduped: false,
            });
        }

        let mut cur = cur_opt.expect("is_current checked above");
        if cur.holder.task != task {
            return Err(StoreError::NotAuthorized(format!(
                "{} on {} is held by {}, not {}; only its holder renews or releases it",
                cur.id, cur.resource, cur.holder.task, task
            )));
        }
        if cur.state != LEASE_STATE_HELD {
            tx.commit()
                .await
                .map_err(|source| map_pg_error(source, "commit already_ended release tx"))?;
            return Ok(LeaseResult {
                lease: cur,
                outcome: "already_ended".to_string(),
                deduped: false,
            });
        }

        end_lease_tx(
            &tx,
            &mut cur,
            LEASE_STATE_RELEASED,
            LEASE_END_RELEASED,
            input.by.as_ref(),
            now,
            &now_str,
        )
        .await?;

        tx.commit()
            .await
            .map_err(|source| map_pg_error(source, "commit release lease tx"))?;

        Ok(LeaseResult {
            lease: cur,
            outcome: "released".to_string(),
            deduped: false,
        })
    }

    pub async fn show_lease(&self, resource: &str) -> Result<ResourceLease, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_show_lease(&mut client, resource).await
    }

    pub async fn list_leases(&self) -> Result<Vec<ResourceLease>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_leases(&mut client).await
    }

    pub async fn list_lease_events(
        &self,
        resource: &str,
    ) -> Result<Vec<ResourceLeaseEvent>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_lease_events(&mut client, resource).await
    }

    /// Reads `qm_core.events` rows with `seq > after_seq`, ordered by `seq ASC`.
    pub async fn list_events_after(&self, after_seq: i64) -> Result<Vec<EventRow>, StoreError> {
        let client = self.get_conn().await?;
        let rows = client
            .query(
                "SELECT seq, event_id, lineage, epoch, kind, audience, audiences, task_id, \
                        payload::text, created_at \
                 FROM qm_core.events \
                 WHERE seq > $1 \
                 ORDER BY seq ASC",
                &[&after_seq],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm_core.events",
                source,
            })?;
        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            let payload_raw: String = row.get(8);
            let payload: Value = serde_json::from_str(&payload_raw).map_err(|err| {
                StoreError::InvalidInput(format!("invalid event payload json: {err}"))
            })?;
            let created_at: SystemTime = row.get(9);
            out.push(EventRow {
                seq: row.get(0),
                event_id: row.get(1),
                lineage: row.get(2),
                epoch: row.get(3),
                kind: row.get(4),
                audience: row.get(5),
                audiences: row.get(6),
                task_id: row.get(7),
                payload,
                created_at: format_system_time_rfc3339(created_at),
            });
        }
        Ok(out)
    }

    /// Reads `qm_core.journal_entries` rows with `id > after_id`, ordered by `id ASC`.
    pub async fn list_journal_entries_after(
        &self,
        after_id: i64,
    ) -> Result<Vec<JournalEntry>, StoreError> {
        let client = self.get_conn().await?;
        let rows = client
            .query(
                "SELECT id, at, kind, task_id, class, action, amount, pass, text, verifier_context \
                 FROM qm_core.journal_entries \
                 WHERE id > $1 \
                 ORDER BY id ASC",
                &[&after_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm_core.journal_entries",
                source,
            })?;
        Ok(rows
            .into_iter()
            .map(|r| {
                let at: SystemTime = r.get(1);
                JournalEntry {
                    id: r.get(0),
                    at: format_system_time_rfc3339(at),
                    kind: r.get(2),
                    task_id: r.get(3),
                    class: r.get(4),
                    action: r.get(5),
                    amount: r.get(6),
                    pass: r.get(7),
                    text: r.get(8),
                    verifier_context: r.get(9),
                }
            })
            .collect())
    }
}

// ---------------------------------------------------------------------------
// Transaction helpers
// ---------------------------------------------------------------------------

async fn require_task_exists(tx: &Transaction<'_>, id: &str) -> Result<String, StoreError> {
    let row = tx
        .query_opt("SELECT status FROM qm_core.tasks WHERE id = $1", &[&id])
        .await
        .map_err(|source| map_pg_error(source, "read task status"))?;
    let Some(row) = row else {
        return Err(StoreError::TaskNotFound(id.to_string()));
    };
    Ok(row.get(0))
}

async fn touch_task_tx(tx: &Transaction<'_>, id: &str) -> Result<(), StoreError> {
    tx.execute(
        "UPDATE qm_core.tasks SET updated_at = now() WHERE id = $1 AND status <> 'closed'",
        &[&id],
    )
    .await
    .map_err(|source| map_pg_error(source, "touch task"))?;
    Ok(())
}

async fn explain_no_update(tx: &Transaction<'_>, id: &str) -> StoreError {
    match require_task_exists(tx, id).await {
        Err(err) => err,
        Ok(status) if status == "closed" => {
            StoreError::InvalidTransition(format!("task {id} is closed; reopen it first"))
        }
        Ok(_) => StoreError::Conflict(format!("task {id} was not updated")),
    }
}

async fn next_child_id(tx: &Transaction<'_>, parent: &str) -> Result<String, StoreError> {
    let pattern = format!("{}.%", escape_like(parent));
    let offset = (parent.len() + 2) as i32;
    let row = tx
        .query_one(
            "SELECT COALESCE(MAX(substring(id FROM $2::int)::bigint), 0) \
             FROM qm_core.tasks \
             WHERE id LIKE $1 ESCAPE '\\' AND substring(id FROM $2::int) ~ '^[0-9]{1,9}$'",
            &[&pattern, &offset],
        )
        .await
        .map_err(|source| map_pg_error(source, "compute child task id"))?;
    let n: i64 = row.get(0);
    Ok(format!("{parent}.{}", n + 1))
}

#[allow(clippy::too_many_arguments)]
async fn insert_task_row(
    tx: &mut Transaction<'_>,
    id: &str,
    title: &str,
    description: &str,
    design: &str,
    acceptance_criteria: &str,
    priority: i32,
    issue_type: &str,
    task_kind: &str,
    assignee: &str,
    parent: Option<&str>,
    defer_until: Option<SystemTime>,
) -> Result<bool, StoreError> {
    let sp = tx
        .savepoint("insert_task")
        .await
        .map_err(|source| map_pg_error(source, "begin task insert savepoint"))?;

    let result = if task_kind == TASK_KIND_DEFAULT {
        // Omit task_kind when default so worker roles lacking task_kind INSERT
        // privileges still succeed (matching Go's TaskStore.insertTask).
        sp.execute(
            "INSERT INTO qm_core.tasks \
             (id, title, description, design, acceptance_criteria, status, priority, \
              issue_type, assignee, parent_id, defer_until) \
             VALUES ($1, $2, $3, $4, $5, 'open', $6, $7, $8, $9, $10)",
            &[
                &id,
                &title,
                &description,
                &design,
                &acceptance_criteria,
                &priority,
                &issue_type,
                &assignee,
                &parent,
                &defer_until,
            ],
        )
        .await
    } else {
        sp.execute(
            "INSERT INTO qm_core.tasks \
             (id, title, description, design, acceptance_criteria, status, priority, \
              issue_type, assignee, parent_id, defer_until, task_kind) \
             VALUES ($1, $2, $3, $4, $5, 'open', $6, $7, $8, $9, $10, $11)",
            &[
                &id,
                &title,
                &description,
                &design,
                &acceptance_criteria,
                &priority,
                &issue_type,
                &assignee,
                &parent,
                &defer_until,
                &task_kind,
            ],
        )
        .await
    };

    match result {
        Ok(_) => {
            sp.commit()
                .await
                .map_err(|source| map_pg_error(source, "release task insert savepoint"))?;
            Ok(true)
        }
        Err(err) if is_unique_violation_on(&err, "tasks_pkey") => {
            sp.rollback()
                .await
                .map_err(|source| map_pg_error(source, "rollback task insert savepoint"))?;
            Ok(false)
        }
        Err(err) => {
            let _ = sp.rollback().await;
            Err(map_pg_error(err, "insert task"))
        }
    }
}

async fn insert_dep_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    depends_on: &str,
    dep_type: &str,
) -> Result<(), StoreError> {
    if depends_on == task_id {
        return Err(StoreError::InvalidInput(format!(
            "task {task_id} cannot depend on itself"
        )));
    }
    if depends_on.starts_with(EXTERNAL_DEP_PREFIX) {
        tx.execute(
            "INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type) \
             VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
            &[&task_id, &depends_on, &dep_type],
        )
        .await
        .map_err(|source| map_pg_error(source, "insert external task dependency"))?;
        return Ok(());
    }

    if !valid_task_id(depends_on) {
        return Err(StoreError::InvalidInput(format!(
            "invalid dependency target {depends_on:?}"
        )));
    }
    if dep_type == DEP_BLOCKS {
        let row = tx
            .query_one(
                "WITH RECURSIVE reach(id) AS ( \
                     SELECT depends_on_task_id FROM qm_core.task_dependencies \
                     WHERE task_id = $1 AND dep_type = 'blocks' AND depends_on_task_id IS NOT NULL \
                     UNION \
                     SELECT d.depends_on_task_id FROM qm_core.task_dependencies d \
                     JOIN reach r ON d.task_id = r.id \
                     WHERE d.dep_type = 'blocks' AND d.depends_on_task_id IS NOT NULL \
                 ) \
                 SELECT EXISTS (SELECT 1 FROM reach WHERE id = $2)",
                &[&depends_on, &task_id],
            )
            .await
            .map_err(|source| map_pg_error(source, "check dependency cycle"))?;
        let cycle: bool = row.get(0);
        if cycle {
            return Err(StoreError::InvalidInput(format!(
                "{depends_on} blocking {task_id} would create a dependency cycle"
            )));
        }
    }

    tx.execute(
        "INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type) \
         VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
        &[&task_id, &depends_on, &dep_type],
    )
    .await
    .map_err(|source| map_pg_error(source, "insert task dependency"))?;
    Ok(())
}

// ---------------------------------------------------------------------------
// Lease transaction helpers
// ---------------------------------------------------------------------------

fn check_lease_ttl(ttl_secs: i64) -> Result<(), StoreError> {
    if !(LEASE_TTL_MIN_SECS..=LEASE_TTL_MAX_SECS).contains(&ttl_secs) {
        return Err(StoreError::InvalidInput(format!(
            "ttl {ttl_secs}s is outside {LEASE_TTL_MIN_SECS}s to {LEASE_TTL_MAX_SECS}s (1m to 24h)"
        )));
    }
    Ok(())
}

fn check_lease_purpose(purpose: &str) -> Result<(), StoreError> {
    if purpose.contains('\0') {
        return Err(StoreError::InvalidInput(
            "purpose must not contain NUL bytes".to_string(),
        ));
    }
    let count = purpose.chars().count();
    if count > LEASE_PURPOSE_MAX_CHARS {
        return Err(StoreError::InvalidInput(format!(
            "purpose is {count} characters; the maximum is {LEASE_PURPOSE_MAX_CHARS}"
        )));
    }
    Ok(())
}

/// Computes the exact SHA-256 request digest Go's `qmpRequestDigest` uses for
/// `leaseAcquireRequest` (pre-B2 `"bead"` key, excluding `key`/`by`/`at`,
/// sorted canonical JSON without HTML escaping).
pub fn lease_acquire_request_digest(
    resource: &str,
    task: &str,
    ttl_seconds: i64,
    purpose: &str,
) -> Result<String, StoreError> {
    let mut map = Map::new();
    map.insert("v".to_string(), json!(PROTOCOL_VERSION));
    map.insert("resource".to_string(), json!(resource));
    map.insert("bead".to_string(), json!(task));
    map.insert("ttl_seconds".to_string(), json!(ttl_seconds));
    if !purpose.is_empty() {
        map.insert("purpose".to_string(), json!(purpose));
    }
    qm_compat::canonical_sha256(&Value::Object(map))
        .map_err(|err| StoreError::InvalidInput(format!("compute lease request digest: {err}")))
}

struct StoredIdempotencyKey {
    request_digest: String,
    state: String,
    result_json: String,
}

async fn read_idempotency_key_tx(
    tx: &Transaction<'_>,
    family: &str,
    key: &str,
) -> Result<Option<StoredIdempotencyKey>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT request_digest, state, COALESCE(result_json::text, '') \
             FROM qm_core.idempotency_keys \
             WHERE family = $1 AND client_key = $2",
            &[&family, &key],
        )
        .await
        .map_err(|source| map_pg_error(source, "read idempotency key"))?;
    Ok(row.map(|r| StoredIdempotencyKey {
        request_digest: r.get(0),
        state: r.get(1),
        result_json: r.get(2),
    }))
}

async fn save_idempotency_key_tx(
    tx: &Transaction<'_>,
    family: &str,
    key: &str,
    request_digest: &str,
    object_id: &str,
    result: &LeaseResult,
    now: SystemTime,
) -> Result<(), StoreError> {
    let result_json = serde_json::to_string(result)
        .map_err(|err| StoreError::InvalidInput(format!("serialize lease result: {err}")))?;
    tx.execute(
        "INSERT INTO qm_core.idempotency_keys \
         (family, client_key, version, request_digest, object_id, state, result_json, created_at, done_at) \
         VALUES ($1, $2, $3, $4, $5, 'done', $6::text::jsonb, $7, $7) \
         ON CONFLICT (family, client_key) DO UPDATE \
         SET version = EXCLUDED.version, \
             request_digest = EXCLUDED.request_digest, \
             object_id = EXCLUDED.object_id, \
             state = EXCLUDED.state, \
             result_json = EXCLUDED.result_json, \
             done_at = EXCLUDED.done_at",
        &[
            &family,
            &key,
            &PROTOCOL_VERSION,
            &request_digest,
            &object_id,
            &result_json,
            &now,
        ],
    )
    .await
    .map_err(|source| map_pg_error(source, "save idempotency key"))?;
    Ok(())
}

struct LeaseLookup {
    resource: String,
    last_event: Option<ResourceLeaseEvent>,
}

async fn find_lease_tx(
    tx: &Transaction<'_>,
    lease_id: &str,
) -> Result<Option<LeaseLookup>, StoreError> {
    if let Some(row) = tx
        .query_opt(
            "SELECT resource FROM qm_core.resource_leases WHERE lease_id = $1 LIMIT 1",
            &[&lease_id],
        )
        .await
        .map_err(|source| map_pg_error(source, "find lease in resource_leases"))?
    {
        return Ok(Some(LeaseLookup {
            resource: row.get(0),
            last_event: None,
        }));
    }

    if let Some(row) = tx
        .query_opt(
            "SELECT resource, payload_json::text \
             FROM qm_core.resource_lease_events \
             WHERE lease_id = $1 \
             ORDER BY id DESC LIMIT 1",
            &[&lease_id],
        )
        .await
        .map_err(|source| map_pg_error(source, "find lease in resource_lease_events"))?
    {
        let resource: String = row.get(0);
        let raw: String = row.get(1);
        let ev: ResourceLeaseEvent = serde_json::from_str(&raw).map_err(|err| {
            StoreError::InvalidInput(format!("corrupt lease event for {lease_id}: {err}"))
        })?;
        return Ok(Some(LeaseLookup {
            resource,
            last_event: Some(ev),
        }));
    }

    Ok(None)
}

async fn find_last_lease_event_tx(
    tx: &Transaction<'_>,
    lease_id: &str,
) -> Result<Option<ResourceLeaseEvent>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT payload_json::text \
             FROM qm_core.resource_lease_events \
             WHERE lease_id = $1 \
             ORDER BY id DESC LIMIT 1",
            &[&lease_id],
        )
        .await
        .map_err(|source| map_pg_error(source, "read last lease event"))?;
    match row {
        None => Ok(None),
        Some(r) => {
            let raw: String = r.get(0);
            let ev: ResourceLeaseEvent = serde_json::from_str(&raw).map_err(|err| {
                StoreError::InvalidInput(format!("corrupt lease event for {lease_id}: {err}"))
            })?;
            Ok(Some(ev))
        }
    }
}

async fn refresh_lease_now_tx(
    tx: &Transaction<'_>,
    mut lease: ResourceLease,
) -> Result<ResourceLease, StoreError> {
    let (_, cur_opt) = read_lease_and_fence_tx(tx, &lease.resource).await?;
    if let Some(cur) = cur_opt {
        if cur.id == lease.id {
            return Ok(cur);
        }
    }
    if let Some(ev) = find_last_lease_event_tx(tx, &lease.id).await? {
        if ev.event == LEASE_STATE_RELEASED || ev.event == LEASE_STATE_EXPIRED {
            lease.state = ev.event;
            lease.end_reason = ev.reason;
            lease.ended_at = Some(ev.at);
        }
    }
    Ok(lease)
}

async fn read_lease_and_fence_tx(
    tx: &Transaction<'_>,
    resource: &str,
) -> Result<(i64, Option<ResourceLease>), StoreError> {
    let row = tx
        .query_opt(
            "SELECT fencing, lease_json::text \
             FROM qm_core.resource_leases \
             WHERE resource = $1",
            &[&resource],
        )
        .await
        .map_err(|source| map_pg_error(source, "read resource lease"))?;
    let Some(row) = row else {
        return Ok((0, None));
    };
    let fencing: i64 = row.get(0);
    let raw: Option<String> = row.get(1);
    let Some(raw) = raw.filter(|s| !s.is_empty()) else {
        return Ok((fencing, None));
    };
    let lease: ResourceLease = serde_json::from_str(&raw).map_err(|err| {
        StoreError::InvalidInput(format!("corrupt lease record for {resource:?}: {err}"))
    })?;
    if lease.id.is_empty() {
        return Err(StoreError::InvalidInput(format!(
            "corrupt lease record for {resource:?}: missing id"
        )));
    }
    Ok((fencing, Some(lease)))
}

async fn save_lease_tx(
    tx: &Transaction<'_>,
    lease: &ResourceLease,
    expires_at: SystemTime,
) -> Result<(), StoreError> {
    let raw = serde_json::to_string(lease)
        .map_err(|err| StoreError::InvalidInput(format!("serialize lease: {err}")))?;
    // Match Go's opxTaskRefExpr: holder_task_id FK is populated when the task
    // exists in qm_core.tasks and NULL otherwise, while lease_json keeps the
    // holder lossless. Fencing only rises via GREATEST.
    tx.execute(
        "INSERT INTO qm_core.resource_leases \
         (resource, lease_id, holder_task_id, fencing, state, expires_at, lease_json, updated_at) \
         VALUES ($1, $2, (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($3, '')), \
                 $4, $5, $6, $7::text::jsonb, now()) \
         ON CONFLICT (resource) DO UPDATE \
         SET lease_id = EXCLUDED.lease_id, \
             holder_task_id = EXCLUDED.holder_task_id, \
             fencing = GREATEST(qm_core.resource_leases.fencing, EXCLUDED.fencing), \
             state = EXCLUDED.state, \
             expires_at = EXCLUDED.expires_at, \
             lease_json = EXCLUDED.lease_json, \
             updated_at = now()",
        &[
            &lease.resource,
            &lease.id,
            &lease.holder.task,
            &lease.fencing,
            &lease.state,
            &expires_at,
            &raw,
        ],
    )
    .await
    .map_err(|source| map_pg_error(source, "save resource lease"))?;
    Ok(())
}

async fn append_lease_event_tx(
    tx: &Transaction<'_>,
    ev: &ResourceLeaseEvent,
    at: SystemTime,
) -> Result<(), StoreError> {
    let raw = serde_json::to_string(ev)
        .map_err(|err| StoreError::InvalidInput(format!("serialize lease event: {err}")))?;
    tx.execute(
        "INSERT INTO qm_core.resource_leases (resource) VALUES ($1) \
         ON CONFLICT (resource) DO NOTHING",
        &[&ev.resource],
    )
    .await
    .map_err(|source| map_pg_error(source, "ensure lease resource row"))?;
    let fencing = ev.fencing.max(0);
    tx.execute(
        "INSERT INTO qm_core.resource_lease_events \
         (resource, at, event, lease_id, holder_task_id, fencing, payload_json) \
         VALUES ($1, $2, $3, $4, $5, $6, $7::text::jsonb)",
        &[
            &ev.resource,
            &at,
            &ev.event,
            &ev.lease,
            &ev.holder,
            &fencing,
            &raw,
        ],
    )
    .await
    .map_err(|source| map_pg_error(source, "append resource lease event"))?;
    Ok(())
}

async fn end_lease_tx(
    tx: &Transaction<'_>,
    lease: &mut ResourceLease,
    state: &str,
    reason: &str,
    by: Option<&LeaseActor>,
    now: SystemTime,
    now_str: &str,
) -> Result<(), StoreError> {
    lease.state = state.to_string();
    lease.end_reason = reason.to_string();
    lease.ended_at = Some(now_str.to_string());
    lease.holder_missing_since = None;

    let expires_at = parse_rfc3339_utc(&lease.expires_at).unwrap_or(now);
    save_lease_tx(tx, lease, expires_at).await?;

    let ev = ResourceLeaseEvent {
        v: PROTOCOL_VERSION,
        at: now_str.to_string(),
        event: state.to_string(),
        lease: lease.id.clone(),
        resource: lease.resource.clone(),
        holder: lease.holder.task.clone(),
        fencing: lease.fencing,
        expires_at: None,
        reason: reason.to_string(),
        by: by.cloned(),
    };
    append_lease_event_tx(tx, &ev, now).await?;
    emit_lease_protocol_event_tx(tx, &ev, now).await?;
    Ok(())
}

fn lease_event_text(ev: &ResourceLeaseEvent) -> String {
    match ev.event.as_str() {
        "acquired" => format!(
            "{} acquired by {} (fencing {})",
            ev.resource, ev.holder, ev.fencing
        ),
        "renewed" => format!(
            "{} renewed by {} (fencing {})",
            ev.resource, ev.holder, ev.fencing
        ),
        _ => format!(
            "{} {} from {} ({}, fencing {})",
            ev.resource, ev.event, ev.holder, ev.reason, ev.fencing
        ),
    }
}

/// Appends the protocol event for a lease transition to both `qm_core.events`
/// (serializing on `qm_core.event_log_meta FOR UPDATE`) and
/// `qm_core.journal_entries` (`kind = 'qmp'`, `class = -1`), mirroring Go's
/// `emitLeaseEvent -> qmpEmit -> eventLogSink.Emit`.
async fn emit_lease_protocol_event_tx(
    tx: &Transaction<'_>,
    ev: &ResourceLeaseEvent,
    at: SystemTime,
) -> Result<(), StoreError> {
    let event_id = mint_protocol_id("evt")?;
    let kind = format!("lease.{}", ev.event);
    let text = lease_event_text(ev);
    let event_json_val = json!({
        "v": PROTOCOL_VERSION,
        "id": event_id,
        "kind": kind,
        "at": ev.at,
        "audience": ["coordinator"],
        "subject": {
            "task": ev.holder,
            "lease": ev.lease,
        },
        "data": {
            "expires_at": ev.expires_at,
            "fencing": ev.fencing,
            "reason": ev.reason,
            "resource": ev.resource,
        },
        "text": text,
    });
    let payload_str = serde_json::to_string(&event_json_val).map_err(|err| {
        StoreError::InvalidInput(format!("serialize lease protocol event: {err}"))
    })?;

    let mint_lin = mint_tag("lin", 8)?;
    let mint_ep = mint_tag("ep", 8)?;
    tx.execute(
        "INSERT INTO qm_core.event_log_meta (id, lineage, epoch) \
         VALUES (1, $1, $2) ON CONFLICT (id) DO NOTHING",
        &[&mint_lin, &mint_ep],
    )
    .await
    .map_err(|source| map_pg_error(source, "ensure event_log_meta"))?;

    let meta_row = tx
        .query_one(
            "SELECT lineage, epoch FROM qm_core.event_log_meta WHERE id = 1 FOR UPDATE",
            &[],
        )
        .await
        .map_err(|source| map_pg_error(source, "lock event_log_meta"))?;
    let mut lineage: String = meta_row.get(0);
    let mut epoch: String = meta_row.get(1);
    if lineage.is_empty() || epoch.is_empty() {
        if lineage.is_empty() {
            lineage = mint_lin;
        }
        if epoch.is_empty() {
            epoch = mint_ep;
        }
        tx.execute(
            "UPDATE qm_core.event_log_meta SET lineage = $1, epoch = $2, updated_at = now() WHERE id = 1",
            &[&lineage, &epoch],
        )
        .await
        .map_err(|source| map_pg_error(source, "update event_log_meta"))?;
    }

    let audience = "coordinator";
    let audiences: &[&str] = &["coordinator"];
    tx.execute(
        "INSERT INTO qm_core.events \
         (event_id, lineage, epoch, kind, audience, audiences, task_id, run_id, actor, payload, created_at) \
         VALUES ($1, $2, $3, $4, $5, $6, \
                 (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF($7, '')), \
                 '', '', $8::text::jsonb, $9)",
        &[
            &event_id,
            &lineage,
            &epoch,
            &kind,
            &audience,
            &audiences,
            &ev.holder,
            &payload_str,
            &at,
        ],
    )
    .await
    .map_err(|source| map_pg_error(source, "append lease event to qm_core.events"))?;

    let task_id_opt = if ev.holder.is_empty() {
        None
    } else {
        Some(ev.holder.as_str())
    };
    let class: i32 = -1;
    tx.execute(
        "INSERT INTO qm_core.journal_entries \
         (at, kind, task_id, class, action, amount, pass, text, verifier_context) \
         VALUES ($1, 'qmp', $2, $3, $4, '', FALSE, $5, '')",
        &[&at, &task_id_opt, &class, &kind, &payload_str],
    )
    .await
    .map_err(|source| map_pg_error(source, "append lease event to qm_core.journal_entries"))?;

    Ok(())
}

// ---------------------------------------------------------------------------
// PostgreSQL error mapping
// ---------------------------------------------------------------------------

fn is_unique_violation_on(err: &tokio_postgres::Error, constraint: &str) -> bool {
    err.as_db_error().is_some_and(|db| {
        db.code() == &SqlState::UNIQUE_VIOLATION && db.constraint() == Some(constraint)
    })
}

fn map_pg_error(source: tokio_postgres::Error, context: &'static str) -> StoreError {
    if let Some(db) = source.as_db_error() {
        let code = db.code().code();
        let msg = db.message().to_string();
        match code {
            "42501" => return StoreError::NotAuthorized(format!("{context}: {msg}")),
            "23505" => return StoreError::Conflict(format!("{context}: {msg}")),
            "23503" => {
                let detail = db.detail().unwrap_or(&msg);
                return StoreError::TaskNotFound(detail.to_string());
            }
            "23514" | "23502" => return StoreError::InvalidInput(format!("{context}: {msg}")),
            c if c.starts_with("22") => {
                return StoreError::InvalidInput(format!("{context}: {msg}"));
            }
            "40001" | "40P01" | "55P03" => return StoreError::Busy(format!("{context}: {msg}")),
            _ => {}
        }
    }
    StoreError::Query { context, source }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn live_write_guard_refuses_quartermaster_without_override() {
        let live = ConnectConfig::new("/run/user/1000/qm-pg", "quartermaster", "tj");
        let err = check_live_write_guard_with(&live, false)
            .expect_err("live writes must be refused without QM_ALLOW_LIVE_WRITES=1");
        assert!(matches!(err, StoreError::LiveWritesRefused { .. }));
        assert!(err.to_string().contains("QM_ALLOW_LIVE_WRITES=1"));

        assert!(check_live_write_guard_with(&live, true).is_ok());

        let scratch =
            ConnectConfig::new("/data/tmp/qm-pg-phase0/sock", "quartermaster_phase0", "tj");
        assert!(check_live_write_guard_with(&scratch, false).is_ok());
    }

    #[test]
    fn lease_request_digest_uses_pre_b2_bead_key_canonical_json() {
        // Matches Go's qmpRequestDigest(leaseAcquireRequest{V:1, Resource:"ci:release", Task:"task-a", TTLSeconds:1800})
        let d1 = lease_acquire_request_digest("ci:release", "task-a", 1800, "").unwrap();
        let want = qm_compat::sha256_hex(
            br#"{"bead":"task-a","resource":"ci:release","ttl_seconds":1800,"v":1}"#,
        );
        assert_eq!(d1, want);

        let d2 = lease_acquire_request_digest("ci:release", "task-a", 1800, "apply").unwrap();
        let want2 = qm_compat::sha256_hex(
            br#"{"bead":"task-a","purpose":"apply","resource":"ci:release","ttl_seconds":1800,"v":1}"#,
        );
        assert_eq!(d2, want2);
        assert_ne!(d1, d2);
    }

    #[test]
    fn lease_holder_deserializes_legacy_bead_and_new_task_keys() {
        let legacy: ResourceLease = serde_json::from_str(
            r#"{"v":1,"id":"lse-b953cff02aa0","resource":"ci:r1a-scratch","holder":{"bead":"backend-pplrz.50.1"},"fencing":1,"state":"released","acquired_at":"2026-12-05T09:29:27Z","expires_at":"2026-12-05T09:34:27Z","by":{"kind":"worker","bead":"backend-pplrz.50.1","attestation":{"level":"agent","via":"cli","relayed":false}}}"#,
        )
        .unwrap();
        assert_eq!(legacy.holder.task, "backend-pplrz.50.1");
        assert_eq!(legacy.by.as_ref().unwrap().task, "backend-pplrz.50.1");

        // Serializes under post-B2 "task" key.
        let serialized = serde_json::to_value(&legacy).unwrap();
        assert_eq!(serialized["holder"]["task"], "backend-pplrz.50.1");
        assert!(serialized["holder"].get("bead").is_none());
        assert_eq!(serialized["by"]["task"], "backend-pplrz.50.1");
    }
}
