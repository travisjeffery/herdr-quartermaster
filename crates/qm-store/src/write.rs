use std::sync::Arc;
use std::time::{Duration, SystemTime};

use deadpool_postgres::{Manager, ManagerConfig, Pool, RecyclingMethod, Runtime};
use qm_core::{
    advisory_lock_id, clean_labels, format_system_time_rfc3339, is_valid_dep_type,
    is_valid_idempotency_key, is_valid_lease_id, is_valid_lease_resource, is_valid_task_kind,
    mint_protocol_id, require_task_id, transition_task, truncate_to_micros, validate_claim_ttl,
    validate_lease_purpose, validate_lease_ttl, ClaimState, ClaimTaskInput, Clock, CreateTaskInput,
    DomainError, DomainEvent, Event, HoldState, IdSource, ImportReport, Lease, LeaseAcquireInput,
    LeaseOutcome, LeaseReleaseInput, LeaseRenewInput, LeaseResult, LeaseState, RandomIdSource,
    SchemaStatus, SetHoldInput, SystemClock, TaskAggregate, TaskCommand, TaskDag, TaskDetail,
    TaskHold, TaskNote, TaskStatus, TaskThrashAlert, UnclaimTaskInput, VersionedEnvelope,
    DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY, DEP_BLOCKS, ENVELOPE_VERSION,
    EVENT_MESSAGE_WITHDRAWN, EVENT_TASK_THRASHING, EXTERNAL_DEP_PREFIX, LEASE_END_RELEASED,
    LEASE_END_TTL, LEASE_STATE_EXPIRED, LEASE_STATE_HELD, LEASE_STATE_RELEASED,
    LEASE_TTL_DEFAULT_SECS, MSG_KIND_FILE_CLAIM, MSG_STATE_GRANTED, MSG_STATE_WITHDRAWN,
    TASK_ID_ATTEMPTS, TASK_KIND_DEFAULT,
};
use serde_json::{json, Value};
use tokio_postgres::error::SqlState;
use tokio_postgres::{Config as PgConfig, IsolationLevel, NoTls, Transaction};

use crate::error::{LeaseHeldInfo, StoreError};
use crate::import;
use crate::migrate::{read_schema_status_from_client, run_migrations, validate_schema_status};
use crate::store::{
    fetch_events, fetch_hold, fetch_holds, fetch_leases, fetch_note_by_seq, fetch_notes,
    fetch_show_lease, fetch_task_detail, load_active_thrashing_tasks_tx, load_task_dag_tx,
    scan_lease, ConnectConfig,
};

const LEASE_ACQUIRE_IDEM_FAMILY: &str = "lease_acquire";

/// Computes the versioned canonical SHA-256 request digest for an idempotent
/// `lease.acquire` call using [`VersionedEnvelope::v1`].
pub fn lease_acquire_request_digest(
    resource: &str,
    task_id: &str,
    ttl_seconds: i64,
    purpose: &str,
) -> Result<String, StoreError> {
    let envelope = VersionedEnvelope::v1(json!({
        "resource": resource,
        "task": task_id,
        "ttl_seconds": ttl_seconds,
        "purpose": purpose,
    }));
    Ok(envelope.canonical_sha256()?)
}

/// Write-capable pooled Postgres store handle over the Rust-owned `qm` schema.
///
/// Separate from read-only [`crate::Store`]: opening a `WriteStore` requires
/// verifying `qm.schema_migrations` (unless
/// opened with [`Self::connect_unchecked`] for initial migration).
#[derive(Clone)]
pub struct WriteStore {
    pool: Pool,
    config: ConnectConfig,
    clock: Arc<dyn Clock>,
    id_source: Arc<dyn IdSource>,
}

impl WriteStore {
    /// Connects for writes, verifying that
    /// `qm.schema_migrations` matches [`qm_core::CURRENT_SCHEMA_VERSION`].
    pub async fn connect(config: ConnectConfig) -> Result<Self, StoreError> {
        let writer = Self::connect_unchecked(config).await?;
        let status = writer.schema_status().await?;
        validate_schema_status(&status)?;
        Ok(writer)
    }

    pub async fn connect_env() -> Result<Self, StoreError> {
        Self::connect(ConnectConfig::from_env()).await
    }

    /// Connects for writes without requiring `qm.schema_migrations` to exist yet (for `init` / `migrate`).
    pub async fn connect_unchecked(config: ConnectConfig) -> Result<Self, StoreError> {
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&config.host);
        pg_cfg.dbname(&config.dbname);
        pg_cfg.user(&config.user);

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

        let writer = Self {
            pool,
            config,
            clock: Arc::new(SystemClock),
            id_source: Arc::new(RandomIdSource),
        };
        let _ = writer.get_conn_for_connect().await?;
        Ok(writer)
    }

    /// Returns a clone of this write store using `clock` whenever inputs omit
    /// an explicit `now`.
    pub fn with_clock(mut self, clock: Arc<dyn Clock>) -> Self {
        self.clock = clock;
        self
    }

    /// Returns a clone of this write store using `id_source` for task IDs,
    /// protocol IDs (`evt-`, `lse-`, `vrd-`, `msg-`, `sub-`, `art-`), and
    /// session tokens.
    pub fn with_id_source(mut self, id_source: Arc<dyn IdSource>) -> Self {
        self.id_source = id_source;
        self
    }

    pub fn now(&self) -> SystemTime {
        truncate_to_micros(self.clock.now())
    }

    pub fn id_source(&self) -> &dyn IdSource {
        self.id_source.as_ref()
    }

    pub(crate) fn next_protocol_id(&self, kind: &str) -> Result<String, StoreError> {
        Ok(self.id_source.next_protocol_id(kind)?)
    }

    pub async fn connect_unchecked_env() -> Result<Self, StoreError> {
        Self::connect_unchecked(ConnectConfig::from_env()).await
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

    pub(crate) async fn get_conn(&self) -> Result<deadpool_postgres::Object, StoreError> {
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

    /// Applies any unapplied Rust-owned migrations to the target database.
    pub async fn migrate(&self) -> Result<SchemaStatus, StoreError> {
        let mut client = self.get_conn().await?;
        run_migrations(&mut client).await
    }

    pub async fn schema_status(&self) -> Result<SchemaStatus, StoreError> {
        let mut client = self.get_conn().await?;
        read_schema_status_from_client(&mut client).await
    }

    /// Performs a one-time read-only import from a legacy Go `qm_core` database
    /// into this initialized, empty v1 `qm` store.
    pub async fn import_from_legacy(
        &self,
        legacy: &ConnectConfig,
    ) -> Result<ImportReport, StoreError> {
        let status = self.schema_status().await?;
        validate_schema_status(&status)?;
        import::import_from_legacy(self, legacy).await
    }

    /// Returns whether the writer session enforces `default_transaction_read_only = on`
    /// (expected to be `false`).
    pub async fn is_read_only(&self) -> Result<bool, StoreError> {
        let client = self.get_conn().await?;
        let row = client
            .query_one("SHOW default_transaction_read_only", &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "check writer default_transaction_read_only",
                source,
            })?;
        let val: String = row.get(0);
        Ok(val.eq_ignore_ascii_case("on"))
    }

    /// Reads one task detail (convenience helper for callers with a writer).
    pub async fn task_detail(&self, id: &str, note_limit: i64) -> Result<TaskDetail, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_detail(&mut client, id, note_limit).await
    }

    pub async fn list_notes(&self, task_id: &str) -> Result<Vec<TaskNote>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_notes(&mut client, task_id).await
    }

    pub async fn get_note_by_seq(
        &self,
        task_id: &str,
        seq: i32,
    ) -> Result<Option<TaskNote>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_note_by_seq(&mut client, task_id, seq).await
    }

    pub async fn list_events(
        &self,
        after_seq: i64,
        entity_type: Option<&str>,
        entity_id: Option<&str>,
        limit: i64,
    ) -> Result<Vec<Event>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_events(&mut client, after_seq, entity_type, entity_id, limit).await
    }

    pub async fn get_hold(&self, task_id: &str) -> Result<Option<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_hold(&mut client, task_id).await
    }

    pub async fn list_holds(&self) -> Result<Vec<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_holds(&mut client).await
    }

    pub async fn show_lease(&self, resource: &str) -> Result<Lease, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_show_lease(&mut client, resource).await
    }

    pub async fn list_leases(&self) -> Result<Vec<Lease>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_leases(&mut client).await
    }

    /// Creates a new open task with a flat opaque ID (`t-<6 base36>`) or an
    /// explicit ID, optional parent link (`tasks.parent_id`), first-class
    /// `repo` column, optional initial fenced claim, labels, and blocking
    /// dependencies, appending `task.created` to `qm.events`.
    pub async fn create_task(&self, input: &CreateTaskInput) -> Result<TaskDetail, StoreError> {
        let ids = Arc::clone(&self.id_source);
        self.create_task_with_id_gen(input, move || ids.next_task_id())
            .await
    }

    /// Testable variant of [`Self::create_task`] accepting a custom ID
    /// generator for exercising collision retries.
    pub async fn create_task_with_id_gen<F>(
        &self,
        input: &CreateTaskInput,
        mut gen_id: F,
    ) -> Result<TaskDetail, StoreError>
    where
        F: FnMut() -> Result<String, DomainError>,
    {
        let title = input.title.trim();
        if title.is_empty() {
            return Err(DomainError::InvalidInput("task title is required".to_string()).into());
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

        let parent_id = match input
            .parent
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            Some(p) => Some(require_task_id(p, "parent id")?),
            None => None,
        };

        let explicit_id = match input
            .explicit_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            Some(id) => Some(require_task_id(id, "task id")?),
            None => None,
        };

        let mut repo = input
            .repo
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);

        let claimed_by_opt = input
            .claimed_by
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let now = self.now();
        // Derive initial status and claim state via the pure TaskAggregate::create
        // kernel so claimed tasks start in `in_progress` (never `open` + claimed).
        let init_transition = TaskAggregate::create(
            explicit_id
                .clone()
                .unwrap_or_else(|| "t-000000".to_string()),
            claimed_by_opt,
            now,
        )?;
        let initial_status = init_transition.next.status.as_str();
        let claimed_by = init_transition.next.claim.holder().to_string();
        let claim_fencing = init_transition.next.claim.fencing();
        let claimed_at = init_transition.next.claim.claimed_at();

        let labels = clean_labels(&input.labels)?;

        let mut blocked_by: Vec<String> = Vec::new();
        for raw in &input.blocked_by {
            let trimmed = raw.trim();
            if trimmed.is_empty() {
                continue;
            }
            if let Some(ext) = trimmed.strip_prefix(EXTERNAL_DEP_PREFIX) {
                if ext.trim().is_empty() {
                    return Err(DomainError::InvalidInput(format!(
                        "invalid external dependency {trimmed:?}"
                    ))
                    .into());
                }
            } else {
                let _ = require_task_id(trimmed, "dependency id")?;
            }
            if !blocked_by.iter().any(|existing| existing == trimmed) {
                blocked_by.push(trimmed.to_string());
            }
        }

        let actor = input.actor.trim();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_task transaction",
                source,
            })?;

        // Serialize `blocks` DAG mutations globally before locking any task
        // rows so concurrent `create_task` / `add_dep` transactions under
        // READ COMMITTED cannot introduce write-skew cycles.
        if blocked_by
            .iter()
            .any(|dep| !dep.starts_with(EXTERNAL_DEP_PREFIX))
        {
            let dag_lock = advisory_lock_id("dep_dag", DEP_BLOCKS);
            tx.execute("SELECT pg_advisory_xact_lock($1)", &[&dag_lock])
                .await
                .map_err(|source| StoreError::Query {
                    context: "acquire blocks DAG advisory lock for create_task",
                    source,
                })?;
        }

        if let Some(ref pid) = parent_id {
            let parent_row = tx
                .query_opt("SELECT repo FROM qm.tasks WHERE id = $1", &[pid])
                .await
                .map_err(|source| StoreError::Query {
                    context: "verify parent task exists",
                    source,
                })?;
            let Some(row) = parent_row else {
                tx.rollback().await.ok();
                return Err(StoreError::TaskNotFound(pid.clone()));
            };
            if repo.is_none() {
                repo = row.get(0);
            }
        }

        let max_attempts = if explicit_id.is_some() {
            1
        } else {
            TASK_ID_ATTEMPTS
        };
        let mut created_id: Option<String> = None;

        for _ in 0..max_attempts {
            let candidate = match &explicit_id {
                Some(id) => id.clone(),
                None => gen_id()?,
            };
            if parent_id.as_deref() == Some(candidate.as_str()) {
                return Err(DomainError::InvalidInput(format!(
                    "task {candidate} cannot be its own parent"
                ))
                .into());
            }

            tx.batch_execute("SAVEPOINT sp_create_task")
                .await
                .map_err(|source| StoreError::Query {
                    context: "create savepoint for task insert",
                    source,
                })?;

            let insert_res = tx
                .execute(
                    "INSERT INTO qm.tasks ( \
                         id, title, description, design, acceptance_criteria, \
                         status, priority, issue_type, task_kind, repo, parent_id, \
                         claimed_by, claim_fencing, claimed_at, created_at, updated_at \
                     ) VALUES ( \
                         $1, $2, $3, $4, $5, \
                         $6, $7, $8, $9, $10, $11, \
                         $12, $13, $14, $15, $15 \
                     )",
                    &[
                        &candidate,
                        &title,
                        &input.description,
                        &input.design,
                        &input.acceptance_criteria,
                        &initial_status,
                        &priority,
                        &issue_type,
                        &task_kind,
                        &repo,
                        &parent_id,
                        &claimed_by,
                        &claim_fencing,
                        &claimed_at,
                        &now,
                    ],
                )
                .await;

            match insert_res {
                Ok(_) => {
                    tx.batch_execute("RELEASE SAVEPOINT sp_create_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "release create_task savepoint",
                            source,
                        })?;
                    created_id = Some(candidate);
                    break;
                }
                Err(err) if is_unique_violation(&err) => {
                    tx.batch_execute("ROLLBACK TO SAVEPOINT sp_create_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "rollback create_task savepoint",
                            source,
                        })?;
                    if explicit_id.is_some() {
                        return Err(StoreError::Conflict(format!(
                            "task {candidate} already exists"
                        )));
                    }
                    continue;
                }
                Err(source) => {
                    return Err(StoreError::Query {
                        context: "insert qm.tasks",
                        source,
                    });
                }
            }
        }

        let Some(task_id) = created_id else {
            return Err(StoreError::Conflict(format!(
                "failed to generate a unique task id after {TASK_ID_ATTEMPTS} attempts"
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
                context: "insert qm.task_labels",
                source,
            })?;
        }

        for dep in &blocked_by {
            if dep == &task_id {
                return Err(DomainError::InvalidInput(format!(
                    "task {task_id} cannot depend on itself"
                ))
                .into());
            }
            if dep.starts_with(EXTERNAL_DEP_PREFIX) {
                tx.execute(
                    "INSERT INTO qm.task_dependencies \
                         (task_id, depends_on_external, dep_type, created_at) \
                     VALUES ($1, $2, $3, $4) \
                     ON CONFLICT DO NOTHING",
                    &[&task_id, dep, &DEP_BLOCKS, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "insert external task dependency",
                    source,
                })?;
            } else {
                let exists = tx
                    .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[dep])
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "verify blocker task exists",
                        source,
                    })?;
                if exists.is_none() {
                    return Err(StoreError::TaskNotFound(dep.clone()));
                }
                tx.execute(
                    "INSERT INTO qm.task_dependencies \
                         (task_id, depends_on_task_id, dep_type, created_at) \
                     VALUES ($1, $2, $3, $4) \
                     ON CONFLICT DO NOTHING",
                    &[&task_id, dep, &DEP_BLOCKS, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "insert local task dependency",
                    source,
                })?;
            }
        }

        let event_payload = json!({
            "status": initial_status,
            "priority": priority,
            "issue_type": issue_type,
            "task_kind": task_kind,
            "repo": repo,
            "parent_id": parent_id,
            "claimed_by": if claimed_by.is_empty() { Value::Null } else { Value::String(claimed_by) },
            "claim_fencing": claim_fencing,
            "labels": labels,
        });
        append_event_tx(
            &tx,
            "task.created",
            "task",
            &task_id,
            actor,
            &event_payload,
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_task transaction",
            source,
        })?;

        fetch_task_detail(&mut client, &task_id, 20).await
    }

    /// Appends a note to `task_id` with a contiguous per-task sequence number
    /// serialized by an advisory transaction lock, and appends `task.note_added`
    /// to `qm.events`.
    pub async fn add_note(
        &self,
        task_id: &str,
        actor: &str,
        body: &str,
    ) -> Result<TaskNote, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        if body.trim().is_empty() {
            return Err(DomainError::InvalidInput("note text is required".to_string()).into());
        }
        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin add_note transaction",
                source,
            })?;

        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock",
                source,
            })?;

        let task_row = tx
            .query_opt("SELECT status FROM qm.tasks WHERE id = $1", &[&task_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "check task exists for note",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);

        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq",
                source,
            })?
            .get(0);

        let row = tx
            .query_one(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 RETURNING id, seq, actor, body, created_at",
                &[&task_id, &next_seq, &actor, &body, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.task_notes",
                source,
            })?;

        if status != "closed" {
            tx.execute(
                "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
                &[&task_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "touch task updated_at after note",
                source,
            })?;
        }

        let note_id: i64 = row.get(0);
        let note_seq: i32 = row.get(1);
        let created_at: SystemTime = row.get(4);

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
            context: "commit add_note transaction",
            source,
        })?;

        Ok(TaskNote {
            id: note_id,
            seq: note_seq,
            actor: row.get(2),
            body: row.get(3),
            created_at: format_system_time_rfc3339(created_at),
        })
    }

    /// Transitions a non-closed task's status (`open`, `in_progress`, `blocked`,
    /// `needs_me`), refusing `closed` (phase 3 verdict required) and `paused`
    /// (replaced by task holds).
    pub async fn set_status(
        &self,
        task_id: &str,
        status: &str,
        actor: &str,
    ) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let target_status = TaskStatus::parse_writable(status)?;
        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin set_status transaction",
                source,
            })?;

        let agg = load_task_aggregate_for_update_tx(&tx, &task_id).await?;
        let tr = transition_task(
            &agg,
            TaskCommand::SetStatus {
                to: target_status,
                actor: actor.to_string(),
            },
            now,
        )?;

        if tr.changed {
            persist_task_aggregate_tx(&tx, &tr.next, now, true).await?;
            for ev in &tr.events {
                if let DomainEvent::StatusChanged { from, to, .. } = ev {
                    append_event_tx(
                        &tx,
                        "task.status_changed",
                        "task",
                        &task_id,
                        actor,
                        &json!({
                            "from": from,
                            "to": to,
                        }),
                        now,
                    )
                    .await?;
                }
            }
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit set_status transaction",
            source,
        })?;

        fetch_task_detail(&mut client, &task_id, 20).await
    }

    /// Atomically claims a task with a monotonic `claim_fencing` token and
    /// optional TTL. Decoupled from lifecycle status: moves `open -> in_progress`
    /// while preserving `in_progress`, `blocked`, and `needs_me`.
    pub async fn claim_task(&self, input: &ClaimTaskInput) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("claim actor is required".to_string()).into());
        }
        if let Some(ttl) = input.ttl_seconds {
            validate_claim_ttl(ttl)?;
        }

        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let ttl = input
            .ttl_seconds
            .map(|secs| Duration::from_secs(secs as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin claim_task transaction",
                source,
            })?;

        let agg = load_task_aggregate_for_update_tx(&tx, &task_id).await?;
        let tr = transition_task(
            &agg,
            TaskCommand::Claim {
                actor: actor.to_string(),
                ttl,
                from_dispatch_attach: false,
            },
            now,
        )?;

        persist_task_aggregate_tx(&tx, &tr.next, now, true).await?;

        for ev in &tr.events {
            if let DomainEvent::TaskClaimed {
                claimed_by,
                fencing,
                expires_at,
                previous_holder,
                previous_status,
                status,
                ..
            } = ev
            {
                append_event_tx(
                    &tx,
                    "task.claimed",
                    "task",
                    &task_id,
                    actor,
                    &json!({
                        "claimed_by": claimed_by,
                        "fencing": fencing,
                        "expires_at": expires_at.map(format_system_time_rfc3339),
                        "previous_holder": previous_holder,
                        "previous_status": previous_status,
                        "status": status,
                    }),
                    now,
                )
                .await?;
            }
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit claim_task transaction",
            source,
        })?;

        fetch_task_detail(&mut client, &task_id, 20).await
    }

    /// Releases a task claim (optionally guarded by `expected_fencing`) while
    /// keeping `claim_fencing` monotonic. Moves `in_progress -> open` and leaves
    /// `blocked` / `needs_me` / `open` intact.
    pub async fn unclaim_task(&self, input: &UnclaimTaskInput) -> Result<TaskDetail, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin unclaim_task transaction",
                source,
            })?;

        let agg = load_task_aggregate_for_update_tx(&tx, &task_id).await?;
        let tr = transition_task(
            &agg,
            TaskCommand::Unclaim {
                actor: actor.to_string(),
                expected_fencing: input.expected_fencing,
            },
            now,
        )?;

        if tr.changed {
            persist_task_aggregate_tx(&tx, &tr.next, now, true).await?;
            for ev in &tr.events {
                if let DomainEvent::TaskUnclaimed {
                    previous_holder,
                    fencing,
                    previous_status,
                    status,
                } = ev
                {
                    append_event_tx(
                        &tx,
                        "task.unclaimed",
                        "task",
                        &task_id,
                        actor,
                        &json!({
                            "previous_holder": previous_holder,
                            "fencing": fencing,
                            "previous_status": previous_status,
                            "status": status,
                        }),
                        now,
                    )
                    .await?;
                }
            }
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit unclaim_task transaction",
            source,
        })?;

        fetch_task_detail(&mut client, &task_id, 20).await
    }

    /// Adds or removes a single label on `task_id`.
    pub async fn set_label(
        &self,
        task_id: &str,
        label: &str,
        add: bool,
        actor: &str,
    ) -> Result<Vec<String>, StoreError> {
        self.set_labels(task_id, &[label.to_string()], add, actor)
            .await
    }

    /// Adds or removes one or more labels on `task_id`, returning the sorted
    /// remaining label set.
    pub async fn set_labels(
        &self,
        task_id: &str,
        labels: &[String],
        add: bool,
        actor: &str,
    ) -> Result<Vec<String>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let cleaned = clean_labels(labels)?;
        if cleaned.is_empty() {
            return Err(
                DomainError::InvalidInput("at least one label is required".to_string()).into(),
            );
        }
        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin set_labels transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for labels",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = row.get(0);

        let mut changed = Vec::new();
        for label in &cleaned {
            let affected = if add {
                tx.execute(
                    "INSERT INTO qm.task_labels (task_id, label, created_at) \
                     VALUES ($1, $2, $3) \
                     ON CONFLICT (task_id, label) DO NOTHING",
                    &[&task_id, label, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "insert qm.task_labels",
                    source,
                })?
            } else {
                tx.execute(
                    "DELETE FROM qm.task_labels WHERE task_id = $1 AND label = $2",
                    &[&task_id, label],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "delete qm.task_labels",
                    source,
                })?
            };
            if affected > 0 {
                changed.push(label.clone());
            }
        }

        if !changed.is_empty() {
            if status != "closed" {
                tx.execute(
                    "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
                    &[&task_id, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "touch task updated_at after label change",
                    source,
                })?;
            }
            let kind = if add {
                "task.label_added"
            } else {
                "task.label_removed"
            };
            for label in &changed {
                append_event_tx(
                    &tx,
                    kind,
                    "task",
                    &task_id,
                    actor,
                    &json!({ "label": label }),
                    now,
                )
                .await?;
            }
        }

        let rows = tx
            .query(
                "SELECT label FROM qm.task_labels WHERE task_id = $1 ORDER BY label ASC",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read task labels",
                source,
            })?;
        let current: Vec<String> = rows.into_iter().map(|r| r.get(0)).collect();

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit set_labels transaction",
            source,
        })?;

        Ok(current)
    }

    /// Adds a dependency edge (`blocks`, `related`, `discovered-from`) from
    /// `task_id` to a local task ID or `external:<ref>`. Rejects cycles for
    /// `blocks` edges.
    pub async fn add_dep(
        &self,
        task_id: &str,
        depends_on: &str,
        dep_type: Option<&str>,
        actor: &str,
    ) -> Result<(), StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let depends_on = depends_on.trim();
        if depends_on.is_empty() {
            return Err(DomainError::InvalidInput("depends_on is required".to_string()).into());
        }
        let dep_type = dep_type
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEP_BLOCKS);
        if dep_type == "parent-child" {
            return Err(DomainError::InvalidInput(
                "dependency type \"parent-child\" is removed: use tasks.parent_id (create --parent) instead".to_string(),
            )
            .into());
        }
        if !is_valid_dep_type(dep_type) {
            return Err(DomainError::InvalidInput(format!(
                "invalid dependency type {dep_type:?} (expected one of: blocks, related, discovered-from)"
            ))
            .into());
        }

        let is_external = depends_on.starts_with(EXTERNAL_DEP_PREFIX);
        if is_external {
            if depends_on[EXTERNAL_DEP_PREFIX.len()..].trim().is_empty() {
                return Err(DomainError::InvalidInput(format!(
                    "invalid external dependency {depends_on:?}"
                ))
                .into());
            }
        } else {
            let _ = require_task_id(depends_on, "depends_on")?;
            if depends_on == task_id {
                return Err(DomainError::InvalidInput(format!(
                    "task {task_id} cannot depend on itself"
                ))
                .into());
            }
        }

        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin add_dep transaction",
                source,
            })?;

        // Serialize local `blocks` DAG cycle checks globally BEFORE taking any
        // per-task row lock so concurrent READ COMMITTED transactions cannot
        // introduce write-skew cycles (A -> B racing with B -> A) and lock
        // ordering remains deadlock-free (dep_dag -> qm.tasks).
        if !is_external && dep_type == DEP_BLOCKS {
            let dag_lock = advisory_lock_id("dep_dag", DEP_BLOCKS);
            tx.execute("SELECT pg_advisory_xact_lock($1)", &[&dag_lock])
                .await
                .map_err(|source| StoreError::Query {
                    context: "acquire blocks DAG advisory lock for add_dep",
                    source,
                })?;
        }

        let task_row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "verify task exists for dep",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);

        let affected = if is_external {
            tx.execute(
                "INSERT INTO qm.task_dependencies \
                     (task_id, depends_on_external, dep_type, created_at) \
                 VALUES ($1, $2, $3, $4) \
                 ON CONFLICT DO NOTHING",
                &[&task_id, &depends_on, &dep_type, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert external task dependency",
                source,
            })?
        } else {
            let dep_exists = tx
                .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&depends_on])
                .await
                .map_err(|source| StoreError::Query {
                    context: "verify target task exists for dep",
                    source,
                })?;
            if dep_exists.is_none() {
                tx.rollback().await.ok();
                return Err(StoreError::TaskNotFound(depends_on.to_string()));
            }

            if dep_type == DEP_BLOCKS {
                let cycle_row = tx
                    .query_opt(
                        "WITH RECURSIVE reach(id) AS ( \
                             SELECT depends_on_task_id \
                             FROM qm.task_dependencies \
                             WHERE task_id = $1 \
                               AND dep_type = 'blocks' \
                               AND depends_on_task_id IS NOT NULL \
                             UNION \
                             SELECT d.depends_on_task_id \
                             FROM qm.task_dependencies d \
                             JOIN reach r ON r.id = d.task_id \
                             WHERE d.dep_type = 'blocks' \
                               AND d.depends_on_task_id IS NOT NULL \
                         ) \
                         SELECT 1 FROM reach WHERE id = $2 LIMIT 1",
                        &[&depends_on, &task_id],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "check blocks dependency cycle",
                        source,
                    })?;
                if cycle_row.is_some() {
                    tx.rollback().await.ok();
                    return Err(StoreError::Conflict(format!(
                        "adding blocks dependency {task_id} -> {depends_on} would create a cycle"
                    )));
                }
            }

            tx.execute(
                "INSERT INTO qm.task_dependencies \
                     (task_id, depends_on_task_id, dep_type, created_at) \
                 VALUES ($1, $2, $3, $4) \
                 ON CONFLICT DO NOTHING",
                &[&task_id, &depends_on, &dep_type, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert local task dependency",
                source,
            })?
        };

        if affected > 0 {
            if status != "closed" {
                tx.execute(
                    "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
                    &[&task_id, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "touch task updated_at after add_dep",
                    source,
                })?;
            }
            append_event_tx(
                &tx,
                "task.dep_added",
                "task",
                &task_id,
                actor,
                &json!({
                    "depends_on": depends_on,
                    "is_external": is_external,
                    "dep_type": dep_type,
                }),
                now,
            )
            .await?;
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit add_dep transaction",
            source,
        })?;

        Ok(())
    }

    /// Removes matching dependency edges from `task_id` to `depends_on`
    /// (filtered by `dep_type` when provided).
    pub async fn remove_dep(
        &self,
        task_id: &str,
        depends_on: &str,
        dep_type: Option<&str>,
        actor: &str,
    ) -> Result<(), StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let depends_on = depends_on.trim();
        if depends_on.is_empty() {
            return Err(DomainError::InvalidInput("depends_on is required".to_string()).into());
        }
        let dep_type = dep_type.map(str::trim).filter(|s| !s.is_empty());
        if let Some(dt) = dep_type {
            if !is_valid_dep_type(dt) {
                return Err(DomainError::InvalidInput(format!(
                    "invalid dependency type {dt:?} (expected one of: blocks, related, discovered-from)"
                ))
                .into());
            }
        }
        let is_external = depends_on.starts_with(EXTERNAL_DEP_PREFIX);
        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin remove_dep transaction",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "verify task exists for remove_dep",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);

        let removed_rows = match (is_external, dep_type) {
            (true, Some(dt)) => {
                tx.query(
                    "DELETE FROM qm.task_dependencies \
                     WHERE task_id = $1 AND depends_on_external = $2 AND dep_type = $3 \
                     RETURNING dep_type",
                    &[&task_id, &depends_on, &dt],
                )
                .await
            }
            (true, None) => {
                tx.query(
                    "DELETE FROM qm.task_dependencies \
                     WHERE task_id = $1 AND depends_on_external = $2 \
                     RETURNING dep_type",
                    &[&task_id, &depends_on],
                )
                .await
            }
            (false, Some(dt)) => {
                tx.query(
                    "DELETE FROM qm.task_dependencies \
                     WHERE task_id = $1 AND depends_on_task_id = $2 AND dep_type = $3 \
                     RETURNING dep_type",
                    &[&task_id, &depends_on, &dt],
                )
                .await
            }
            (false, None) => {
                tx.query(
                    "DELETE FROM qm.task_dependencies \
                     WHERE task_id = $1 AND depends_on_task_id = $2 \
                     RETURNING dep_type",
                    &[&task_id, &depends_on],
                )
                .await
            }
        }
        .map_err(|source| StoreError::Query {
            context: "delete task dependency",
            source,
        })?;

        if !removed_rows.is_empty() {
            if status != "closed" {
                tx.execute(
                    "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
                    &[&task_id, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "touch task updated_at after remove_dep",
                    source,
                })?;
            }
            for row in removed_rows {
                let dt: String = row.get(0);
                append_event_tx(
                    &tx,
                    "task.dep_removed",
                    "task",
                    &task_id,
                    actor,
                    &json!({
                        "depends_on": depends_on,
                        "is_external": is_external,
                        "dep_type": dt,
                    }),
                    now,
                )
                .await?;
            }
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit remove_dep transaction",
            source,
        })?;

        Ok(())
    }

    /// Places or updates a unified scheduling hold directly on `qm.tasks`
    /// (with optional `until` expiry) and appends `task.held` to `qm.events`.
    pub async fn set_hold(&self, input: &SetHoldInput) -> Result<TaskHold, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let reason = input.reason.trim().to_string();
        let by_actor = input.by_actor.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let until = input.until.map(truncate_to_micros);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin set_hold transaction",
                source,
            })?;

        let agg = load_task_aggregate_for_update_tx(&tx, &task_id).await?;
        let tr = transition_task(
            &agg,
            TaskCommand::Hold {
                reason: reason.clone(),
                by_actor: by_actor.clone(),
                until,
            },
            now,
        )?;

        persist_task_aggregate_tx(&tx, &tr.next, now, true).await?;

        let hold = TaskHold {
            task_id: task_id.clone(),
            reason: reason.clone(),
            by_actor: by_actor.clone(),
            until: until.map(format_system_time_rfc3339),
            held_at: format_system_time_rfc3339(now),
        };

        append_event_tx(
            &tx,
            "task.held",
            "task",
            &task_id,
            &by_actor,
            &json!({
                "reason": reason,
                "until": hold.until,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit set_hold transaction",
            source,
        })?;

        Ok(hold)
    }

    /// Clears any hold on `task_id`, returning `true` when a hold was present.
    pub async fn clear_hold(&self, task_id: &str, actor: &str) -> Result<bool, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let actor = actor.trim();
        let now = self.now();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin clear_hold transaction",
                source,
            })?;

        let agg = load_task_aggregate_for_update_tx(&tx, &task_id).await?;
        let tr = transition_task(
            &agg,
            TaskCommand::ClearHold {
                actor: actor.to_string(),
            },
            now,
        )?;
        if !tr.changed {
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit no-op clear_hold transaction",
                source,
            })?;
            return Ok(false);
        }

        let touch_updated = agg.status != TaskStatus::Closed;
        persist_task_aggregate_tx(&tx, &tr.next, now, touch_updated).await?;

        append_event_tx(
            &tx,
            "task.hold_cleared",
            "task",
            &task_id,
            actor,
            &json!({}),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit clear_hold transaction",
            source,
        })?;

        Ok(true)
    }

    /// Acquires a step-scoped relational resource lease with a monotonic
    /// fencing token, optional versioned idempotency key, and canonical
    /// `qm.events` audit entry.
    pub async fn acquire_lease(
        &self,
        input: &LeaseAcquireInput,
    ) -> Result<LeaseResult, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin acquire_lease transaction",
                source,
            })?;

        let result = acquire_lease_tx(&tx, input).await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit acquire_lease transaction",
            source,
        })?;

        Ok(result)
    }

    /// Extends an active lease while keeping its fencing token unchanged.
    /// Lazily records expiry (and commits it) when the lease's TTL has elapsed.
    pub async fn renew_lease(&self, input: &LeaseRenewInput) -> Result<LeaseResult, StoreError> {
        let lease_id = input.lease_id.trim().to_string();
        if !is_valid_lease_id(&lease_id) {
            return Err(DomainError::InvalidInput(format!(
                "lease id {lease_id:?} must match ^lse-[0-9a-f]{{12}}$"
            ))
            .into());
        }
        let task_id = require_task_id(&input.task_id, "task id")?;
        if let Some(ttl) = input.ttl_seconds {
            validate_lease_ttl(ttl)?;
        }
        let actor = input.actor.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin renew_lease transaction",
                source,
            })?;

        let res_row = tx
            .query_opt(
                "SELECT resource FROM qm.leases WHERE lease_id = $1",
                &[&lease_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup lease resource for renew",
                source,
            })?;

        let Some(res_row) = res_row else {
            let historical = find_historical_lease_event(&tx, &lease_id).await?;
            tx.rollback().await.ok();
            if let Some(hist) = historical {
                if hist.holder_task_id != task_id {
                    return Err(StoreError::NotAuthorized(format!(
                        "lease {lease_id} belonged to {}, not {task_id}",
                        hist.holder_task_id
                    )));
                }
                return Err(StoreError::LeaseNotFound(format!(
                    "lease {lease_id} on {} has already ended or been superseded",
                    hist.resource
                )));
            }
            return Err(StoreError::LeaseNotFound(format!(
                "lease {lease_id} not found"
            )));
        };

        let resource: String = res_row.get(0);
        let res_lock = advisory_lock_id("lease", &resource);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire lease resource lock for renew",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                        acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
                 FROM qm.leases WHERE resource = $1 FOR UPDATE",
                &[&resource],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock lease row for renew",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::LeaseNotFound(format!(
                "lease {lease_id} not found"
            )));
        };
        let current = scan_lease(&row);
        if current.lease_id != lease_id {
            tx.rollback().await.ok();
            return Err(StoreError::LeaseNotFound(format!(
                "lease {lease_id} on {resource} was superseded by {}",
                current.lease_id
            )));
        }
        if current.holder_task_id != task_id {
            tx.rollback().await.ok();
            return Err(StoreError::NotAuthorized(format!(
                "lease {lease_id} is held by {}, not {task_id}",
                current.holder_task_id
            )));
        }
        if current.state != LEASE_STATE_HELD {
            tx.rollback().await.ok();
            return Err(StoreError::LeaseNotFound(format!(
                "lease {lease_id} is already {}",
                current.state
            )));
        }

        let current_expires_at: SystemTime = row.get(8);
        if current_expires_at <= now {
            tx.execute(
                "UPDATE qm.leases \
                 SET state = $2, ended_at = $3, end_reason = $4, actor = $5, updated_at = $3 \
                 WHERE resource = $1",
                &[
                    &resource,
                    &LEASE_STATE_EXPIRED,
                    &now,
                    &LEASE_END_TTL,
                    &actor,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "mark lease expired during renew",
                source,
            })?;
            append_event_tx(
                &tx,
                "lease.expired",
                "lease",
                &resource,
                &actor,
                &lease_event_payload(&current, Some(LEASE_END_TTL), Some(now)),
                now,
            )
            .await?;
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit lazy lease expiry",
                source,
            })?;
            return Err(StoreError::LeaseNotFound(format!(
                "lease {lease_id} expired at {}",
                current.expires_at
            )));
        }

        let new_ttl = input.ttl_seconds.unwrap_or(current.ttl_seconds);
        let new_expires_at = truncate_to_micros(now + Duration::from_secs(new_ttl as u64));

        let updated_row = tx
            .query_one(
                "UPDATE qm.leases \
                 SET ttl_seconds = $2, expires_at = $3, renewed_at = $4, actor = $5, updated_at = $4 \
                 WHERE resource = $1 \
                 RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                           acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
                &[&resource, &new_ttl, &new_expires_at, &now, &actor],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update lease expiry on renew",
                source,
            })?;

        let renewed = scan_lease(&updated_row);
        append_event_tx(
            &tx,
            "lease.renewed",
            "lease",
            &resource,
            &actor,
            &lease_event_payload(&renewed, None, None),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit renew_lease transaction",
            source,
        })?;

        Ok(LeaseResult {
            lease: renewed,
            outcome: LeaseOutcome::Renewed,
            deduped: false,
        })
    }

    /// Releases an active lease (or returns `already_ended` idempotently when
    /// the lease was already released, expired, or superseded).
    pub async fn release_lease(
        &self,
        input: &LeaseReleaseInput,
    ) -> Result<LeaseResult, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin release_lease transaction",
                source,
            })?;

        let result = release_lease_tx(&tx, input).await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit release_lease transaction",
            source,
        })?;

        Ok(result)
    }

    /// Expires all currently `held` leases whose `expires_at <= now` inside one
    /// transaction, recording canonical `lease.expired` events.
    pub async fn expire_overdue_leases(
        &self,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<Vec<Lease>, StoreError> {
        let actor = actor.trim().to_string();
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin expire_overdue_leases transaction",
                source,
            })?;

        let rows = tx
            .query(
                "UPDATE qm.leases \
                 SET state = $1, ended_at = expires_at, end_reason = $2, updated_at = $3 \
                 WHERE state = $4 AND expires_at <= $3 \
                 RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                           acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
                &[&LEASE_STATE_EXPIRED, &LEASE_END_TTL, &now, &LEASE_STATE_HELD],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "expire overdue leases",
                source,
            })?;

        let mut expired = Vec::with_capacity(rows.len());
        for row in &rows {
            let lease = scan_lease(row);
            append_event_tx(
                &tx,
                "lease.expired",
                "lease",
                &lease.resource,
                &actor,
                &lease_event_payload(&lease, None, None),
                now,
            )
            .await?;
            expired.push(lease);
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit expire_overdue_leases transaction",
            source,
        })?;

        Ok(expired)
    }

    /// Records a deduplicated `task.thrashing` event emitted by the hook loop
    /// guard when a worker repeats the same failing tool call without progress
    /// or exceeds its tool-call budget.
    #[allow(clippy::too_many_arguments)]
    pub async fn record_task_thrashing(
        &self,
        task_id: &str,
        reason_code: &str,
        summary: &str,
        tool_calls_total: u64,
        consecutive_failures: u32,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<String, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let reason_code = reason_code.trim();
        let summary = summary.trim();
        if reason_code.is_empty() || summary.is_empty() {
            return Err(DomainError::InvalidInput(
                "thrashing reason_code and summary are required".to_string(),
            )
            .into());
        }
        let actor = actor.trim();
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_task_thrashing transaction",
                source,
            })?;

        let exists = tx
            .query_opt("SELECT status FROM qm.tasks WHERE id = $1", &[&task_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "check task exists for record_task_thrashing",
                source,
            })?;
        let Some(row) = exists else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = row.get(0);
        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot record thrashing alert on closed task {task_id}"
            )));
        }

        let event_id = append_event_tx(
            &tx,
            EVENT_TASK_THRASHING,
            "task",
            &task_id,
            actor,
            &json!({
                "reason_code": reason_code,
                "summary": summary,
                "tool_calls_total": tool_calls_total,
                "consecutive_failures": consecutive_failures,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_task_thrashing transaction",
            source,
        })?;
        Ok(event_id)
    }

    /// Builds the in-memory [`TaskDag`] evaluated at `now`.
    pub async fn load_task_dag_at(&self, now: SystemTime) -> Result<TaskDag, StoreError> {
        let now = truncate_to_micros(now);
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin load_task_dag transaction",
                source,
            })?;
        let dag = load_task_dag_tx(&tx, now, None).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit load_task_dag transaction",
            source,
        })?;
        Ok(dag)
    }

    /// Lists active thrashing alerts on non-closed tasks.
    pub async fn list_thrashing_tasks(&self) -> Result<Vec<TaskThrashAlert>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_thrashing_tasks transaction",
                source,
            })?;
        let alerts = load_active_thrashing_tasks_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_thrashing_tasks transaction",
            source,
        })?;
        Ok(alerts)
    }
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

/// Locks a `qm.tasks` row (`FOR UPDATE`) and loads it into a pure
/// [`TaskAggregate`] for processing by [`transition_task`].
pub(crate) async fn load_task_aggregate_for_update_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<TaskAggregate, StoreError> {
    let row = tx
        .query_opt(
            "SELECT status, incarnation, claimed_by, claim_fencing, claimed_at, \
                    claim_expires_at, hold_reason, hold_by, hold_until, held_at, \
                    close_verdict_id, close_reason, closed_at \
             FROM qm.tasks \
             WHERE id = $1 \
             FOR UPDATE",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lock task aggregate for update",
            source,
        })?;
    let Some(row) = row else {
        return Err(StoreError::TaskNotFound(task_id.to_string()));
    };

    let status_raw: String = row.get(0);
    let status = TaskStatus::parse(&status_raw)?;
    let incarnation: i32 = row.get(1);
    let claimed_by: String = row.get(2);
    let claim_fencing: i64 = row.get(3);
    let claimed_at: Option<SystemTime> = row.get(4);
    let claim_expires_at: Option<SystemTime> = row.get(5);
    let hold_reason: String = row.get(6);
    let hold_by: String = row.get(7);
    let hold_until: Option<SystemTime> = row.get(8);
    let held_at: Option<SystemTime> = row.get(9);
    let close_verdict_id: Option<String> = row.get(10);
    let close_reason: String = row.get(11);
    let closed_at: Option<SystemTime> = row.get(12);

    let claim = ClaimState::from_row(claimed_by, claim_fencing, claimed_at, claim_expires_at);
    let hold = held_at.map(|at| HoldState {
        reason: hold_reason,
        by_actor: hold_by,
        until: hold_until,
        held_at: at,
    });

    Ok(TaskAggregate {
        id: task_id.to_string(),
        status,
        incarnation,
        claim,
        hold,
        close_verdict_id,
        close_reason,
        closed_at,
    })
}

/// Persists a validated [`TaskAggregate`] back to `qm.tasks` inside the active
/// transaction.
pub(crate) async fn persist_task_aggregate_tx(
    tx: &Transaction<'_>,
    agg: &TaskAggregate,
    updated_at: SystemTime,
    touch_updated_at: bool,
) -> Result<(), StoreError> {
    agg.assert_invariants()?;

    let status_str = agg.status.as_str();
    let claimed_by = agg.claim.holder();
    let claim_fencing = agg.claim.fencing();
    let claimed_at = agg.claim.claimed_at();
    let claim_expires_at = agg.claim.expires_at();
    let (hold_reason, hold_by, hold_until, held_at) = match &agg.hold {
        Some(h) => (
            h.reason.as_str(),
            h.by_actor.as_str(),
            h.until,
            Some(h.held_at),
        ),
        None => ("", "", None, None),
    };

    if touch_updated_at {
        tx.execute(
            "UPDATE qm.tasks \
             SET status = $2, \
                 incarnation = $3, \
                 claimed_by = $4, \
                 claim_fencing = $5, \
                 claimed_at = $6, \
                 claim_expires_at = $7, \
                 hold_reason = $8, \
                 hold_by = $9, \
                 hold_until = $10, \
                 held_at = $11, \
                 close_verdict_id = $12, \
                 close_reason = $13, \
                 closed_at = $14, \
                 updated_at = $15 \
             WHERE id = $1",
            &[
                &agg.id,
                &status_str,
                &agg.incarnation,
                &claimed_by,
                &claim_fencing,
                &claimed_at,
                &claim_expires_at,
                &hold_reason,
                &hold_by,
                &hold_until,
                &held_at,
                &agg.close_verdict_id,
                &agg.close_reason,
                &agg.closed_at,
                &updated_at,
            ],
        )
        .await
    } else {
        tx.execute(
            "UPDATE qm.tasks \
             SET status = $2, \
                 incarnation = $3, \
                 claimed_by = $4, \
                 claim_fencing = $5, \
                 claimed_at = $6, \
                 claim_expires_at = $7, \
                 hold_reason = $8, \
                 hold_by = $9, \
                 hold_until = $10, \
                 held_at = $11, \
                 close_verdict_id = $12, \
                 close_reason = $13, \
                 closed_at = $14 \
             WHERE id = $1",
            &[
                &agg.id,
                &status_str,
                &agg.incarnation,
                &claimed_by,
                &claim_fencing,
                &claimed_at,
                &claim_expires_at,
                &hold_reason,
                &hold_by,
                &hold_until,
                &held_at,
                &agg.close_verdict_id,
                &agg.close_reason,
                &agg.closed_at,
            ],
        )
        .await
    }
    .map_err(|source| StoreError::Query {
        context: "persist task aggregate",
        source,
    })?;
    Ok(())
}

/// Shared transactional lease acquisition helper used by both
/// [`WriteStore::acquire_lease`] and single-transaction [`WriteStore::claim_file`].
pub(crate) async fn acquire_lease_tx(
    tx: &Transaction<'_>,
    input: &LeaseAcquireInput,
) -> Result<LeaseResult, StoreError> {
    let resource = input.resource.trim().to_string();
    if !is_valid_lease_resource(&resource) {
        return Err(DomainError::InvalidInput(format!(
            "resource {resource:?} must match ^[a-z][a-z0-9_.:/-]{{0,95}}$"
        ))
        .into());
    }
    let task_id = require_task_id(&input.task_id, "task id")?;
    let ttl_seconds = input.ttl_seconds.unwrap_or(LEASE_TTL_DEFAULT_SECS);
    validate_lease_ttl(ttl_seconds)?;
    let purpose = input.purpose.as_deref().unwrap_or("").trim().to_string();
    validate_lease_purpose(&purpose)?;
    let key = match input
        .key
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(k) => {
            if !is_valid_idempotency_key(k) {
                return Err(DomainError::InvalidInput(format!(
                    "key {k:?} must match ^[A-Za-z0-9][A-Za-z0-9._-]{{0,63}}$"
                ))
                .into());
            }
            Some(k.to_string())
        }
        None => None,
    };

    let actor = input.actor.trim().to_string();
    let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
    let digest = match &key {
        Some(_) => Some(lease_acquire_request_digest(
            &resource,
            &task_id,
            ttl_seconds,
            &purpose,
        )?),
        None => None,
    };

    // Lock ordering: always lock idempotency key before resource lock.
    if let (Some(ref client_key), Some(ref req_digest)) = (&key, &digest) {
        let idem_lock = advisory_lock_id(
            "idempotency",
            &format!("{LEASE_ACQUIRE_IDEM_FAMILY}:{client_key}"),
        );
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&idem_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire idempotency advisory lock",
                source,
            })?;

        let existing_key = tx
            .query_opt(
                "SELECT schema_v, request_digest, result_json::text \
                 FROM qm.idempotency_keys \
                 WHERE family = $1 AND client_key = $2",
                &[&LEASE_ACQUIRE_IDEM_FAMILY, client_key],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read lease idempotency key",
                source,
            })?;

        if let Some(row) = existing_key {
            let stored_v: i32 = row.get(0);
            let stored_digest: String = row.get(1);
            let raw_result: String = row.get(2);
            if stored_v != ENVELOPE_VERSION || stored_digest != *req_digest {
                return Err(StoreError::KeyConflict {
                    family: LEASE_ACQUIRE_IDEM_FAMILY.to_string(),
                    key: client_key.clone(),
                });
            }
            let mut result: LeaseResult = serde_json::from_str(&raw_result).map_err(|err| {
                DomainError::InvalidInput(format!("corrupt idempotency result json: {err}"))
            })?;
            result.deduped = true;
            return Ok(result);
        }
    }

    let res_lock = advisory_lock_id("lease", &resource);
    tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
        .await
        .map_err(|source| StoreError::Query {
            context: "acquire lease resource advisory lock",
            source,
        })?;

    let existing_row = tx
        .query_opt(
            "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                    acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
             FROM qm.leases WHERE resource = $1 FOR UPDATE",
            &[&resource],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read existing lease for acquire",
            source,
        })?;

    let mut next_fencing = 1i64;
    if let Some(ref row) = existing_row {
        let existing = scan_lease(row);
        let existing_expires_at: SystemTime = row.get(8);
        next_fencing = existing.fencing + 1;

        if existing.state == LeaseState::Held && existing_expires_at > now {
            if existing.holder_task_id == task_id {
                let result = LeaseResult {
                    lease: existing,
                    outcome: LeaseOutcome::AlreadyHeld,
                    deduped: false,
                };
                if let (Some(ref client_key), Some(ref req_digest)) = (&key, &digest) {
                    record_lease_idempotency_key(tx, client_key, req_digest, &result, now).await?;
                }
                return Ok(result);
            }

            return Err(StoreError::LeaseHeld(Box::new(LeaseHeldInfo {
                resource: existing.resource,
                lease_id: existing.lease_id,
                holder: existing.holder_task_id,
                expires_at: existing.expires_at,
                purpose: existing.purpose,
            })));
        }

        if existing.state == LeaseState::Held && existing_expires_at <= now {
            append_event_tx(
                tx,
                "lease.expired",
                "lease",
                &resource,
                &actor,
                &lease_event_payload(&existing, Some(LEASE_END_TTL), Some(now)),
                now,
            )
            .await?;
        }
    }

    let lease_id = mint_protocol_id("lse")?;
    let expires_at = truncate_to_micros(now + Duration::from_secs(ttl_seconds as u64));

    let row = tx
        .query_one(
            "INSERT INTO qm.leases ( \
                 resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                 acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, 'held', $5, $6, \
                 $7, $8, NULL, NULL, '', $9, $7 \
             ) \
             ON CONFLICT (resource) DO UPDATE SET \
                 lease_id       = EXCLUDED.lease_id, \
                 holder_task_id = EXCLUDED.holder_task_id, \
                 fencing        = EXCLUDED.fencing, \
                 state          = 'held', \
                 purpose        = EXCLUDED.purpose, \
                 ttl_seconds    = EXCLUDED.ttl_seconds, \
                 acquired_at    = EXCLUDED.acquired_at, \
                 expires_at     = EXCLUDED.expires_at, \
                 renewed_at     = NULL, \
                 ended_at       = NULL, \
                 end_reason     = '', \
                 actor          = EXCLUDED.actor, \
                 updated_at     = EXCLUDED.updated_at \
             RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                       acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
            &[
                &resource,
                &lease_id,
                &task_id,
                &next_fencing,
                &purpose,
                &ttl_seconds,
                &now,
                &expires_at,
                &actor,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "upsert qm.leases",
            source,
        })?;

    let lease = scan_lease(&row);
    append_event_tx(
        tx,
        "lease.acquired",
        "lease",
        &resource,
        &actor,
        &lease_event_payload(&lease, None, None),
        now,
    )
    .await?;

    let result = LeaseResult {
        lease,
        outcome: LeaseOutcome::Acquired,
        deduped: false,
    };
    if let (Some(ref client_key), Some(ref req_digest)) = (&key, &digest) {
        record_lease_idempotency_key(tx, client_key, req_digest, &result, now).await?;
    }

    Ok(result)
}

/// Shared transactional lease release helper used by both
/// [`WriteStore::release_lease`] and single-transaction
/// [`WriteStore::release_file_claim`].
pub(crate) async fn release_lease_tx(
    tx: &Transaction<'_>,
    input: &LeaseReleaseInput,
) -> Result<LeaseResult, StoreError> {
    let lease_id = input.lease_id.trim().to_string();
    if !is_valid_lease_id(&lease_id) {
        return Err(DomainError::InvalidInput(format!(
            "lease id {lease_id:?} must match ^lse-[0-9a-f]{{12}}$"
        ))
        .into());
    }
    let task_id = require_task_id(&input.task_id, "task id")?;
    let actor = input.actor.trim().to_string();
    let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

    let res_row = tx
        .query_opt(
            "SELECT resource FROM qm.leases WHERE lease_id = $1",
            &[&lease_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lookup lease resource for release",
            source,
        })?;

    let Some(res_row) = res_row else {
        return release_superseded_lease_tx(tx, &lease_id, &task_id).await;
    };

    let resource: String = res_row.get(0);
    let res_lock = advisory_lock_id("lease", &resource);
    tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
        .await
        .map_err(|source| StoreError::Query {
            context: "acquire lease resource lock for release",
            source,
        })?;

    let row = tx
        .query_opt(
            "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                    acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
             FROM qm.leases WHERE resource = $1 FOR UPDATE",
            &[&resource],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lock lease row for release",
            source,
        })?;
    let Some(row) = row else {
        return release_superseded_lease_tx(tx, &lease_id, &task_id).await;
    };

    let current = scan_lease(&row);
    if current.lease_id != lease_id {
        return release_superseded_lease_tx(tx, &lease_id, &task_id).await;
    }
    if current.holder_task_id != task_id {
        return Err(StoreError::NotAuthorized(format!(
            "lease {lease_id} is held by {}, not {task_id}",
            current.holder_task_id
        )));
    }

    if current.state != LeaseState::Held {
        return Ok(LeaseResult {
            lease: current,
            outcome: LeaseOutcome::AlreadyEnded,
            deduped: false,
        });
    }

    let current_expires_at: SystemTime = row.get(8);
    if current_expires_at <= now {
        let expired_row = tx
            .query_one(
                "UPDATE qm.leases \
                 SET state = $2, ended_at = $3, end_reason = $4, actor = $5, updated_at = $3 \
                 WHERE resource = $1 \
                 RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                           acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
                &[
                    &resource,
                    &LEASE_STATE_EXPIRED,
                    &now,
                    &LEASE_END_TTL,
                    &actor,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "mark lease expired during release",
                source,
            })?;
        let expired = scan_lease(&expired_row);
        append_event_tx(
            tx,
            "lease.expired",
            "lease",
            &resource,
            &actor,
            &lease_event_payload(&expired, Some(LEASE_END_TTL), Some(now)),
            now,
        )
        .await?;
        return Ok(LeaseResult {
            lease: expired,
            outcome: LeaseOutcome::AlreadyEnded,
            deduped: false,
        });
    }

    let released_row = tx
        .query_one(
            "UPDATE qm.leases \
             SET state = $2, ended_at = $3, end_reason = $4, actor = $5, updated_at = $3 \
             WHERE resource = $1 \
             RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                       acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
            &[
                &resource,
                &LEASE_STATE_RELEASED,
                &now,
                &LEASE_END_RELEASED,
                &actor,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark lease released",
            source,
        })?;

    let released = scan_lease(&released_row);
    append_event_tx(
        tx,
        "lease.released",
        "lease",
        &resource,
        &actor,
        &lease_event_payload(&released, Some(LEASE_END_RELEASED), Some(now)),
        now,
    )
    .await?;

    Ok(LeaseResult {
        lease: released,
        outcome: LeaseOutcome::Released,
        deduped: false,
    })
}

/// Releases all active (`state = 'held'`) leases held by `task_id` inside an
/// existing close transaction and withdraws any linked `file_claim` messages.
pub(crate) async fn release_task_leases_on_close_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    now: SystemTime,
) -> Result<usize, StoreError> {
    let held_rows = tx
        .query(
            "SELECT resource, lease_id \
             FROM qm.leases \
             WHERE holder_task_id = $1 AND state = $2 \
             ORDER BY resource ASC",
            &[&task_id, &LEASE_STATE_HELD],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list active leases held by closing task",
            source,
        })?;

    let mut released_count = 0usize;
    for r in held_rows {
        let resource: String = r.get(0);
        let lease_id: String = r.get(1);
        let res_lock = advisory_lock_id("lease", &resource);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&res_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire lease resource lock on task close",
                source,
            })?;

        let locked = tx
            .query_opt(
                "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                        acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
                 FROM qm.leases WHERE resource = $1 FOR UPDATE",
                &[&resource],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock lease row on task close",
                source,
            })?;
        let Some(row) = locked else {
            continue;
        };
        let current = scan_lease(&row);
        if current.lease_id != lease_id
            || current.holder_task_id != task_id
            || current.state != LeaseState::Held
        {
            continue;
        }

        let updated_row = tx
            .query_one(
                "UPDATE qm.leases \
                 SET state = $2, ended_at = $3, end_reason = $4, actor = $5, updated_at = $3 \
                 WHERE resource = $1 \
                 RETURNING resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                           acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at",
                &[
                    &resource,
                    &LEASE_STATE_RELEASED,
                    &now,
                    &LEASE_END_RELEASED,
                    &actor,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "release held lease on task close",
                source,
            })?;
        let released = scan_lease(&updated_row);
        append_event_tx(
            tx,
            "lease.released",
            "lease",
            &resource,
            actor,
            &lease_event_payload(&released, Some(LEASE_END_RELEASED), Some(now)),
            now,
        )
        .await?;

        // Withdraw any linked `file_claim` messages for this lease atomically.
        let claim_msgs = tx
            .query(
                "UPDATE qm.messages \
                 SET state = $3, settled_at = $4, updated_at = $4 \
                 WHERE kind = $1 AND lease_id = $2 AND state = $5 \
                 RETURNING id",
                &[
                    &MSG_KIND_FILE_CLAIM,
                    &lease_id,
                    &MSG_STATE_WITHDRAWN,
                    &now,
                    &MSG_STATE_GRANTED,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "withdraw linked file_claim message on task close",
                source,
            })?;
        for msg_row in claim_msgs {
            let msg_id: String = msg_row.get(0);
            append_event_tx(
                tx,
                EVENT_MESSAGE_WITHDRAWN,
                "message",
                &msg_id,
                actor,
                &json!({
                    "kind": MSG_KIND_FILE_CLAIM,
                    "task_id": task_id,
                    "lease_id": lease_id,
                    "reason": "task_closed",
                }),
                now,
            )
            .await?;
        }
        released_count += 1;
    }

    Ok(released_count)
}

pub(crate) async fn append_event_tx(
    tx: &Transaction<'_>,
    kind: &str,
    entity_type: &str,
    entity_id: &str,
    actor: &str,
    payload: &Value,
    at: SystemTime,
) -> Result<String, StoreError> {
    let (event_id, _seq) =
        append_event_with_seq_tx(tx, kind, entity_type, entity_id, actor, payload, at).await?;
    Ok(event_id)
}

pub(crate) async fn append_event_with_seq_tx(
    tx: &Transaction<'_>,
    kind: &str,
    entity_type: &str,
    entity_id: &str,
    actor: &str,
    payload: &Value,
    at: SystemTime,
) -> Result<(String, i64), StoreError> {
    let event_id = mint_protocol_id("evt")?;
    let seq = append_event_with_id_tx(
        tx,
        &event_id,
        kind,
        entity_type,
        entity_id,
        actor,
        payload,
        at,
    )
    .await?;
    Ok((event_id, seq))
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn append_event_with_id_tx(
    tx: &Transaction<'_>,
    event_id: &str,
    kind: &str,
    entity_type: &str,
    entity_id: &str,
    actor: &str,
    payload: &Value,
    at: SystemTime,
) -> Result<i64, StoreError> {
    let payload_text = serde_json::to_string(payload)
        .map_err(|err| DomainError::InvalidInput(format!("serialize event payload: {err}")))?;
    let created_at = truncate_to_micros(at);

    let row = tx
        .query_one(
            "INSERT INTO qm.events \
                 (event_id, schema_v, kind, entity_type, entity_id, actor, payload, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6, $7::text::jsonb, $8) \
             RETURNING seq",
            &[
                &event_id,
                &ENVELOPE_VERSION,
                &kind,
                &entity_type,
                &entity_id,
                &actor,
                &payload_text,
                &created_at,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "append qm.events",
            source,
        })?;
    let seq: i64 = row.get(0);

    Ok(seq)
}

async fn record_lease_idempotency_key(
    tx: &Transaction<'_>,
    client_key: &str,
    request_digest: &str,
    result: &LeaseResult,
    at: SystemTime,
) -> Result<(), StoreError> {
    let result_text = serde_json::to_string(result)
        .map_err(|err| DomainError::InvalidInput(format!("serialize lease result: {err}")))?;
    tx.execute(
        "INSERT INTO qm.idempotency_keys \
             (family, client_key, schema_v, request_digest, object_id, result_json, created_at) \
         VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7) \
         ON CONFLICT (family, client_key) DO NOTHING",
        &[
            &LEASE_ACQUIRE_IDEM_FAMILY,
            &client_key,
            &ENVELOPE_VERSION,
            &request_digest,
            &result.lease.lease_id,
            &result_text,
            &at,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert qm.idempotency_keys",
        source,
    })?;
    Ok(())
}

fn lease_event_payload(
    lease: &Lease,
    end_reason_override: Option<&str>,
    ended_at_override: Option<SystemTime>,
) -> Value {
    let end_reason = end_reason_override.unwrap_or(&lease.end_reason);
    let ended_at = ended_at_override
        .map(format_system_time_rfc3339)
        .or_else(|| lease.ended_at.clone());
    let state = match end_reason_override {
        Some(LEASE_END_TTL) => LEASE_STATE_EXPIRED,
        Some(LEASE_END_RELEASED) => LEASE_STATE_RELEASED,
        _ => lease.state.as_str(),
    };
    json!({
        "lease_id": lease.lease_id,
        "holder_task_id": lease.holder_task_id,
        "fencing": lease.fencing,
        "state": state,
        "purpose": lease.purpose,
        "ttl_seconds": lease.ttl_seconds,
        "acquired_at": lease.acquired_at,
        "expires_at": lease.expires_at,
        "renewed_at": lease.renewed_at,
        "ended_at": ended_at,
        "end_reason": end_reason,
    })
}

async fn find_historical_lease_event(
    tx: &Transaction<'_>,
    lease_id: &str,
) -> Result<Option<Lease>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT entity_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'lease' AND payload->>'lease_id' = $1 \
             ORDER BY seq DESC \
             LIMIT 1",
            &[&lease_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lookup historical lease event",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };

    let resource: String = row.get(0);
    let actor: String = row.get(1);
    let raw_payload: String = row.get(2);
    let created_at: SystemTime = row.get(3);
    let payload: Value = serde_json::from_str(&raw_payload).map_err(|err| {
        DomainError::InvalidInput(format!("corrupt lease event payload json: {err}"))
    })?;

    let state_str = payload
        .get("state")
        .and_then(Value::as_str)
        .filter(|s| *s != LEASE_STATE_HELD)
        .unwrap_or(LEASE_STATE_EXPIRED);
    let state = LeaseState::parse(state_str).unwrap_or(LeaseState::Expired);
    let end_reason = payload
        .get("end_reason")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .unwrap_or(LEASE_END_TTL)
        .to_string();
    let updated_at = format_system_time_rfc3339(created_at);
    let ended_at = payload
        .get("ended_at")
        .and_then(Value::as_str)
        .map(ToString::to_string)
        .or_else(|| Some(updated_at.clone()));

    Ok(Some(Lease {
        resource,
        lease_id: lease_id.to_string(),
        holder_task_id: payload
            .get("holder_task_id")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string(),
        fencing: payload.get("fencing").and_then(Value::as_i64).unwrap_or(1),
        state,
        purpose: payload
            .get("purpose")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string(),
        ttl_seconds: payload
            .get("ttl_seconds")
            .and_then(Value::as_i64)
            .unwrap_or(LEASE_TTL_DEFAULT_SECS),
        acquired_at: payload
            .get("acquired_at")
            .and_then(Value::as_str)
            .unwrap_or(&updated_at)
            .to_string(),
        expires_at: payload
            .get("expires_at")
            .and_then(Value::as_str)
            .unwrap_or(&updated_at)
            .to_string(),
        renewed_at: payload
            .get("renewed_at")
            .and_then(Value::as_str)
            .map(ToString::to_string),
        ended_at,
        end_reason,
        actor,
        updated_at,
    }))
}

async fn release_superseded_lease_tx(
    tx: &Transaction<'_>,
    lease_id: &str,
    task_id: &str,
) -> Result<LeaseResult, StoreError> {
    let historical = find_historical_lease_event(tx, lease_id).await?;
    let Some(hist) = historical else {
        return Err(StoreError::LeaseNotFound(format!(
            "lease {lease_id} not found"
        )));
    };
    if hist.holder_task_id != task_id {
        return Err(StoreError::NotAuthorized(format!(
            "lease {lease_id} belonged to {}, not {task_id}",
            hist.holder_task_id
        )));
    }
    Ok(LeaseResult {
        lease: hist,
        outcome: LeaseOutcome::AlreadyEnded,
        deduped: false,
    })
}

fn is_unique_violation(err: &tokio_postgres::Error) -> bool {
    err.code() == Some(&SqlState::UNIQUE_VIOLATION)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn lease_acquire_digest_is_versioned_and_stable() {
        let a = lease_acquire_request_digest("iac:stack", "t-abc123", 1800, "apply").unwrap();
        let b = lease_acquire_request_digest("iac:stack", "t-abc123", 1800, "apply").unwrap();
        let c = lease_acquire_request_digest("iac:stack", "t-abc123", 900, "apply").unwrap();
        assert_eq!(a, b);
        assert_eq!(a.len(), 64);
        assert_ne!(a, c);
    }
}
