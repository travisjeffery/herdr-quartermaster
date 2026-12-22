use std::collections::BTreeMap;
use std::path::Path;
use std::time::SystemTime;

use deadpool_postgres::{Manager, ManagerConfig, Pool, RecyclingMethod, Runtime};
use tokio_postgres::{Config as PgConfig, IsolationLevel, NoTls, Row};

use crate::error::StoreError;
use crate::ids::{is_valid_lease_resource, require_task_id};
use crate::models::{
    is_valid_task_status, CatchupData, DigestCheckResult, DigestMismatch, ExecutionPlanRow,
    NeedsYouTask, OpenDecision, ResourceLease, ResourceLeaseEvent, ScheduleEntry, ScheduleRun,
    SchemaMigration, SchemaStatus, TableCounts, TaskDependency, TaskDetail, TaskHold,
    TaskListFilter, TaskNote, TaskSummary, EXPECTED_SCHEMA_VERSION,
};
use crate::schedules::{discover_configured_schedules, merge_schedules};
use crate::time::format_system_time_rfc3339;
use crate::write::WriteStore;

pub const DEFAULT_PG_SOCKET: &str = "/run/user/1000/qm-pg";
pub const DEFAULT_PG_DB: &str = "quartermaster";
pub const DEFAULT_PG_USER: &str = "tj";

pub const QM_PG_SOCKET_ENV: &str = "QM_PG_SOCKET";
pub const QM_PG_DB_ENV: &str = "QM_PG_DB";
pub const QM_PG_USER_ENV: &str = "QM_PG_USER";

const DEFAULT_MAX_POOL_SIZE: usize = 4;

// Correlated subquery matching Go's `RepoKeyFromLabels`, which picks the first
// non-empty `repo:<key>` label in ascending label order.
const TASK_REPO_SUBQUERY: &str = "(SELECT substring(l.label FROM 6) \
    FROM qm_core.task_labels l \
    WHERE l.task_id = t.id AND l.label LIKE 'repo:%' AND length(l.label) > 5 \
    ORDER BY l.label ASC \
    LIMIT 1)";

/// Connection parameters for the local Quartermaster Postgres store.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConnectConfig {
    pub host: String,
    pub dbname: String,
    pub user: String,
    pub max_pool_size: usize,
}

impl Default for ConnectConfig {
    fn default() -> Self {
        Self {
            host: DEFAULT_PG_SOCKET.to_string(),
            dbname: DEFAULT_PG_DB.to_string(),
            user: DEFAULT_PG_USER.to_string(),
            max_pool_size: DEFAULT_MAX_POOL_SIZE,
        }
    }
}

impl ConnectConfig {
    pub fn new(
        host: impl Into<String>,
        dbname: impl Into<String>,
        user: impl Into<String>,
    ) -> Self {
        Self {
            host: host.into(),
            dbname: dbname.into(),
            user: user.into(),
            max_pool_size: DEFAULT_MAX_POOL_SIZE,
        }
    }

    /// Reads connection settings from `QM_PG_SOCKET`, `QM_PG_DB`, and `QM_PG_USER`,
    /// falling back to the live store defaults.
    pub fn from_env() -> Self {
        Self {
            host: env_or(QM_PG_SOCKET_ENV, DEFAULT_PG_SOCKET),
            dbname: env_or(QM_PG_DB_ENV, DEFAULT_PG_DB),
            user: env_or(QM_PG_USER_ENV, DEFAULT_PG_USER),
            max_pool_size: DEFAULT_MAX_POOL_SIZE,
        }
    }
}

fn env_or(key: &str, default: &str) -> String {
    match std::env::var(key) {
        Ok(val) if !val.trim().is_empty() => val,
        _ => default.to_string(),
    }
}

/// Read-only pooled Postgres store handle.
///
/// Every pooled connection is configured with `default_transaction_read_only=on`,
/// and multi-query reads additionally execute inside explicit `READ ONLY`
/// `REPEATABLE READ` transactions for snapshot consistency.
#[derive(Clone)]
pub struct Store {
    pool: Pool,
    config: ConnectConfig,
}

impl Store {
    /// Connects to Postgres using `config`, validates connectivity, and refuses
    /// any store whose max `qm_core.schema_migrations.version` is not
    /// [`EXPECTED_SCHEMA_VERSION`].
    pub async fn connect(config: ConnectConfig) -> Result<Self, StoreError> {
        let store = Self::connect_unchecked(config).await?;
        store.verify_schema().await?;
        Ok(store)
    }

    /// Connects using [`ConnectConfig::from_env`] and verifies schema version 16.
    pub async fn connect_env() -> Result<Self, StoreError> {
        Self::connect(ConnectConfig::from_env()).await
    }

    /// Connects to Postgres and validates connectivity without enforcing the
    /// schema version check, so diagnostics (`doctor`) can report mismatches.
    pub async fn connect_unchecked(config: ConnectConfig) -> Result<Self, StoreError> {
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&config.host);
        pg_cfg.dbname(&config.dbname);
        pg_cfg.user(&config.user);
        // Enforce read-only sessions at the server level across the entire pool.
        pg_cfg.options("-c default_transaction_read_only=on");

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
        // Eagerly establish one connection so missing sockets or auth failures
        // report immediately as `CannotConnect`.
        let _ = store.get_conn_for_connect().await?;
        Ok(store)
    }

    /// Connects using [`ConnectConfig::from_env`] without refusing mismatched
    /// schema versions.
    pub async fn connect_unchecked_env() -> Result<Self, StoreError> {
        Self::connect_unchecked(ConnectConfig::from_env()).await
    }

    /// Opens an explicitly write-capable [`WriteStore`] handle (without
    /// `default_transaction_read_only=on`), enforcing the strangler-period
    /// live-write guard and schema version 16 check.
    pub async fn connect_writer(config: ConnectConfig) -> Result<WriteStore, StoreError> {
        WriteStore::connect(config).await
    }

    /// Opens an explicitly write-capable [`WriteStore`] using
    /// [`ConnectConfig::from_env`].
    pub async fn connect_writer_env() -> Result<WriteStore, StoreError> {
        WriteStore::connect_env().await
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

    /// Returns whether the session enforces `transaction_read_only = on`.
    pub async fn is_read_only(&self) -> Result<bool, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin read-only transaction",
                source,
            })?;
        let row = tx
            .query_one("SHOW transaction_read_only", &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "check transaction_read_only",
                source,
            })?;
        let val: String = row.get(0);
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;
        Ok(val.eq_ignore_ascii_case("on"))
    }

    /// Reads all applied rows from `qm_core.schema_migrations`.
    pub async fn schema_status(&self) -> Result<SchemaStatus, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_schema_status(&mut client).await
    }

    /// Checks `qm_core.schema_migrations` and refuses any store whose max
    /// version is not [`EXPECTED_SCHEMA_VERSION`].
    pub async fn verify_schema(&self) -> Result<SchemaStatus, StoreError> {
        let status = self.schema_status().await?;
        validate_schema_status(&status)?;
        Ok(status)
    }

    /// Lists tasks matching `filter`, defaulting to non-closed tasks ordered by
    /// `priority ASC, created_at DESC, id ASC`.
    pub async fn list_tasks(
        &self,
        filter: &TaskListFilter,
    ) -> Result<Vec<TaskSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_list_tasks(&mut client, filter).await
    }

    /// Lists the `limit` most recently created tasks across all statuses,
    /// ordered by `created_at DESC, id DESC` (matching `store_snapshot.json`).
    pub async fn list_recent_tasks(&self, limit: i64) -> Result<Vec<TaskSummary>, StoreError> {
        if limit < 0 {
            return Err(StoreError::InvalidInput(
                "limit must be non-negative".to_string(),
            ));
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin read-only transaction",
                source,
            })?;

        let sql = format!(
            "SELECT t.id, t.title, t.status, t.priority, t.assignee, t.parent_id, \
                    {TASK_REPO_SUBQUERY} AS repo, t.created_at, t.updated_at, t.closed_at \
             FROM qm_core.tasks t \
             ORDER BY t.created_at DESC, t.id DESC \
             LIMIT $1"
        );
        let rows = tx
            .query(&sql, &[&limit])
            .await
            .map_err(|source| StoreError::Query {
                context: "list recent tasks",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(rows.iter().map(scan_task_summary).collect())
    }

    /// Reads one task with its labels, dependencies, and up to `note_limit`
    /// most recent notes (newest first) in a single repeatable-read snapshot.
    pub async fn task_detail(&self, id: &str, note_limit: i64) -> Result<TaskDetail, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_detail(&mut client, id, note_limit).await
    }

    /// Reads the active hold on `task_id` from `qm_core.task_holds`, if any.
    pub async fn get_task_hold(&self, task_id: &str) -> Result<Option<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_hold(&mut client, task_id).await
    }

    /// Lists all active task holds from `qm_core.task_holds`, ordered by `task_id ASC`.
    pub async fn list_task_holds(&self) -> Result<Vec<TaskHold>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_holds(&mut client).await
    }

    /// Reads the current (or last) lease for `resource` from `qm_core.resource_leases`.
    pub async fn show_lease(&self, resource: &str) -> Result<ResourceLease, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_show_lease(&mut client, resource).await
    }

    /// Lists every resource's current (or last) lease ordered by `resource ASC`.
    pub async fn list_leases(&self) -> Result<Vec<ResourceLease>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_leases(&mut client).await
    }

    /// Reads append-only lease transition events for `resource` in ascending id order.
    pub async fn list_lease_events(
        &self,
        resource: &str,
    ) -> Result<Vec<ResourceLeaseEvent>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_lease_events(&mut client, resource).await
    }

    /// Reads the operator catch-up snapshot in a single repeatable-read
    /// transaction: counts of non-closed tasks by status, `needs_me` tasks
    /// enriched with open decision / question-card metadata, any other open
    /// rows in `qm_core.decisions`, and the 10 most recently closed tasks.
    pub async fn catchup(&self) -> Result<CatchupData, StoreError> {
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

        let count_rows = tx
            .query(
                "SELECT status, COUNT(*) \
                 FROM qm_core.tasks \
                 WHERE status <> 'closed' \
                 GROUP BY status \
                 ORDER BY status ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "count non-closed tasks by status",
                source,
            })?;
        let mut status_counts = BTreeMap::new();
        let mut total_non_closed = 0i64;
        for row in count_rows {
            let status: String = row.get(0);
            let count: i64 = row.get(1);
            total_non_closed += count;
            status_counts.insert(status, count);
        }

        // Awaiting-decision tasks are represented by `tasks.status = 'needs_me'`.
        // When the ticker reconciled decisions, `qm_core.decisions` (state='open')
        // carries the decision ID, kind, and distilled question; `question_cards`
        // provides a fallback question if no open decision row exists.
        let needs_you_sql = format!(
            "SELECT t.id, t.title, t.priority, t.assignee, t.parent_id, \
                    {TASK_REPO_SUBQUERY} AS repo, t.updated_at, \
                    d.id AS decision_id, d.kind AS decision_kind, \
                    COALESCE(NULLIF(d.question, ''), NULLIF(qc.question, '')) AS question, \
                    d.opened_at \
             FROM qm_core.tasks t \
             LEFT JOIN LATERAL ( \
                 SELECT id, kind, question, opened_at \
                 FROM qm_core.decisions \
                 WHERE task_id = t.id AND state = 'open' \
                 ORDER BY opened_at DESC, id ASC \
                 LIMIT 1 \
             ) d ON TRUE \
             LEFT JOIN qm_core.question_cards qc ON qc.task_id = t.id \
             WHERE t.status = 'needs_me' \
             ORDER BY t.priority ASC, d.opened_at ASC NULLS LAST, t.updated_at ASC, t.id ASC"
        );
        let needs_you_rows =
            tx.query(&needs_you_sql, &[])
                .await
                .map_err(|source| StoreError::Query {
                    context: "read needs_me tasks",
                    source,
                })?;
        let needs_you: Vec<NeedsYouTask> = needs_you_rows
            .into_iter()
            .map(|r| {
                let updated_at: SystemTime = r.get(6);
                let opened_at: Option<SystemTime> = r.get(10);
                NeedsYouTask {
                    id: r.get(0),
                    title: r.get(1),
                    priority: r.get(2),
                    assignee: r.get(3),
                    parent_id: r.get(4),
                    repo: r.get(5),
                    updated_at: format_system_time_rfc3339(updated_at),
                    decision_id: r.get(7),
                    decision_kind: r.get(8),
                    question: r.get(9),
                    opened_at: opened_at.map(format_system_time_rfc3339),
                }
            })
            .collect();

        // Also surface open rows in `qm_core.decisions` that are not backed by
        // an open `needs_me` task (for example, unacknowledged delegation
        // `result` rows or standalone `proposal`/`plan` rows).
        let other_dec_rows = tx
            .query(
                "SELECT d.id, d.kind, d.task_id, t.status, d.subject, d.class, \
                        d.question, d.opened_at \
                 FROM qm_core.decisions d \
                 LEFT JOIN qm_core.tasks t ON t.id = d.task_id \
                 WHERE d.state = 'open' \
                   AND (d.task_id IS NULL OR t.status IS DISTINCT FROM 'needs_me') \
                 ORDER BY d.opened_at ASC, d.id ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read other open decisions",
                source,
            })?;
        let other_open_decisions: Vec<OpenDecision> = other_dec_rows
            .into_iter()
            .map(|r| {
                let opened_at: SystemTime = r.get(7);
                OpenDecision {
                    id: r.get(0),
                    kind: r.get(1),
                    task_id: r.get(2),
                    task_status: r.get(3),
                    subject: r.get(4),
                    class: r.get(5),
                    question: r.get(6),
                    opened_at: format_system_time_rfc3339(opened_at),
                }
            })
            .collect();

        let closed_sql = format!(
            "SELECT t.id, t.title, t.status, t.priority, t.assignee, t.parent_id, \
                    {TASK_REPO_SUBQUERY} AS repo, t.created_at, t.updated_at, t.closed_at \
             FROM qm_core.tasks t \
             WHERE t.status = 'closed' \
             ORDER BY t.closed_at DESC NULLS LAST, t.id DESC \
             LIMIT 10"
        );
        let closed_rows = tx
            .query(&closed_sql, &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "read recently closed tasks",
                source,
            })?;
        let recently_closed: Vec<TaskSummary> = closed_rows.iter().map(scan_task_summary).collect();

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(CatchupData {
            status_counts,
            total_non_closed,
            needs_you_count: needs_you.len(),
            needs_you,
            other_open_decisions_count: other_open_decisions.len(),
            other_open_decisions,
            recently_closed,
        })
    }

    /// Reads all rows from `qm_core.schedule_runs`.
    pub async fn schedule_runs(&self) -> Result<Vec<ScheduleRun>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin read-only transaction",
                source,
            })?;
        let rows = tx
            .query(
                "SELECT name, last_eval_at, last_outcome, last_task_id, updated_at \
                 FROM qm_core.schedule_runs \
                 ORDER BY name ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm_core.schedule_runs",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(rows
            .into_iter()
            .map(|r| {
                let last_eval_at: Option<SystemTime> = r.get(1);
                let updated_at: SystemTime = r.get(4);
                ScheduleRun {
                    name: r.get(0),
                    last_eval_at: last_eval_at.map(format_system_time_rfc3339),
                    last_outcome: r.get(2),
                    last_task_id: r.get(3),
                    updated_at: format_system_time_rfc3339(updated_at),
                }
            })
            .collect())
    }

    /// Combines configured schedule markdown files under `schedules_dir` with
    /// run state from `qm_core.schedule_runs`.
    pub async fn list_schedules(
        &self,
        schedules_dir: &Path,
    ) -> Result<Vec<ScheduleEntry>, StoreError> {
        let configured = discover_configured_schedules(schedules_dir)?;
        let runs = self.schedule_runs().await?;
        Ok(merge_schedules(configured, runs))
    }

    /// Reads core table row counts (`tasks`, `task_notes`, `execution_plans`,
    /// `delegations`) in one repeatable-read snapshot.
    pub async fn table_counts(&self) -> Result<TableCounts, StoreError> {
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
        let row = tx
            .query_one(
                "SELECT \
                    (SELECT COUNT(*) FROM qm_core.tasks), \
                    (SELECT COUNT(*) FROM qm_core.task_notes), \
                    (SELECT COUNT(*) FROM qm_core.execution_plans), \
                    (SELECT COUNT(*) FROM qm_core.delegations)",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "count core tables",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(TableCounts {
            tasks: row.get(0),
            notes: row.get(1),
            plans: row.get(2),
            delegations: row.get(3),
        })
    }

    /// Reads every row of `qm_core.execution_plans`.
    pub async fn execution_plans(&self) -> Result<Vec<ExecutionPlanRow>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin read-only transaction",
                source,
            })?;
        let rows = tx
            .query(
                "SELECT digest, task_id, actor, source, plan_json::text, created_at \
                 FROM qm_core.execution_plans \
                 ORDER BY task_id ASC NULLS FIRST, digest ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm_core.execution_plans",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(rows
            .into_iter()
            .map(|r| {
                let created_at: SystemTime = r.get(5);
                ExecutionPlanRow {
                    digest: r.get(0),
                    task_id: r.get(1),
                    actor: r.get(2),
                    source: r.get(3),
                    plan_json: r.get(4),
                    created_at: format_system_time_rfc3339(created_at),
                }
            })
            .collect())
    }

    /// Reads every row of `qm_core.execution_plans`, recomputes each digest
    /// via `qm_compat::plan_digest`, and reports matched/total plus any
    /// mismatches.
    pub async fn verify_execution_plan_digests(&self) -> Result<DigestCheckResult, StoreError> {
        let rows = self.execution_plans().await?;
        Ok(verify_plan_rows(&rows))
    }
}

pub(crate) async fn fetch_schema_status(
    client: &mut deadpool_postgres::Object,
) -> Result<SchemaStatus, StoreError> {
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT version, name, checksum_sha256, applied_at \
             FROM qm_core.schema_migrations \
             ORDER BY version ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm_core.schema_migrations",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    let mut migrations = Vec::with_capacity(rows.len());
    let mut versions = Vec::with_capacity(rows.len());
    for row in rows {
        let version: i32 = row.get(0);
        let applied_at: SystemTime = row.get(3);
        versions.push(version);
        migrations.push(SchemaMigration {
            version,
            name: row.get(1),
            checksum_sha256: row.get(2),
            applied_at: format_system_time_rfc3339(applied_at),
        });
    }
    let max_version = versions.iter().copied().max().unwrap_or(0);
    Ok(SchemaStatus {
        versions,
        migrations,
        max_version,
        expected_version: EXPECTED_SCHEMA_VERSION,
    })
}

pub(crate) async fn fetch_list_tasks(
    client: &mut deadpool_postgres::Object,
    filter: &TaskListFilter,
) -> Result<Vec<TaskSummary>, StoreError> {
    if let Some(limit) = filter.limit {
        if limit < 0 {
            return Err(StoreError::InvalidInput(
                "limit must be non-negative".to_string(),
            ));
        }
    }
    if let Some(status) = &filter.status {
        if !is_valid_task_status(status) {
            return Err(StoreError::InvalidStatus(status.clone()));
        }
    }

    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;

    let mut sql = format!(
        "SELECT t.id, t.title, t.status, t.priority, t.assignee, t.parent_id, \
                {TASK_REPO_SUBQUERY} AS repo, t.created_at, t.updated_at, t.closed_at \
         FROM qm_core.tasks t"
    );
    let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = Vec::new();
    let status_param;
    let limit_param;

    if let Some(status) = &filter.status {
        status_param = status.as_str();
        params.push(&status_param);
        sql.push_str(" WHERE t.status = $1");
    } else if !filter.include_closed {
        sql.push_str(" WHERE t.status <> 'closed'");
    }

    sql.push_str(" ORDER BY t.priority ASC, t.created_at DESC, t.id ASC");

    if let Some(limit) = filter.limit {
        limit_param = limit;
        params.push(&limit_param);
        sql.push_str(&format!(" LIMIT ${}", params.len()));
    }

    let rows = tx
        .query(&sql, &params)
        .await
        .map_err(|source| StoreError::Query {
            context: "list tasks",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    Ok(rows.iter().map(scan_task_summary).collect())
}

pub(crate) async fn fetch_task_detail(
    client: &mut deadpool_postgres::Object,
    id: &str,
    note_limit: i64,
) -> Result<TaskDetail, StoreError> {
    let id = id.trim();
    if id.is_empty() {
        return Err(StoreError::InvalidInput("task id is required".to_string()));
    }
    let note_limit = note_limit.max(0);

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

    let task_row = tx
        .query_opt(
            "SELECT id, title, status, priority, issue_type, task_kind, assignee, \
                    parent_id, description, design, acceptance_criteria, defer_until, \
                    pinned, close_reason, closed_at, created_at, updated_at \
             FROM qm_core.tasks \
             WHERE id = $1",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task",
            source,
        })?;

    let Some(row) = task_row else {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(id.to_string()));
    };

    let label_rows = tx
        .query(
            "SELECT label FROM qm_core.task_labels WHERE task_id = $1 ORDER BY label ASC",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task labels",
            source,
        })?;
    let labels: Vec<String> = label_rows.into_iter().map(|r| r.get(0)).collect();
    let repo = labels
        .iter()
        .find_map(|l| l.strip_prefix("repo:").filter(|k| !k.is_empty()))
        .map(ToString::to_string);

    let dep_rows = tx
        .query(
            "SELECT d.id, \
                    COALESCE(d.depends_on_task_id, d.depends_on_external) AS depends_on, \
                    d.depends_on_external IS NOT NULL AS is_external, \
                    d.dep_type, \
                    dep_t.status AS depends_on_status, \
                    d.created_at \
             FROM qm_core.task_dependencies d \
             LEFT JOIN qm_core.tasks dep_t ON dep_t.id = d.depends_on_task_id \
             WHERE d.task_id = $1 \
             ORDER BY d.id ASC",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task dependencies",
            source,
        })?;
    let dependencies = dep_rows
        .into_iter()
        .map(|r| {
            let created_at: SystemTime = r.get(5);
            TaskDependency {
                id: r.get(0),
                depends_on: r.get(1),
                is_external: r.get(2),
                dep_type: r.get(3),
                depends_on_status: r.get(4),
                created_at: format_system_time_rfc3339(created_at),
            }
        })
        .collect();

    let total_notes_row = tx
        .query_one(
            "SELECT COUNT(*) FROM qm_core.task_notes WHERE task_id = $1",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "count task notes",
            source,
        })?;
    let total_notes: i64 = total_notes_row.get(0);

    let note_rows = tx
        .query(
            "SELECT id, seq, actor, body, created_at \
             FROM qm_core.task_notes \
             WHERE task_id = $1 \
             ORDER BY seq DESC, id DESC \
             LIMIT $2",
            &[&id, &note_limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task notes",
            source,
        })?;
    let notes = note_rows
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
        .collect();

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    let defer_until: Option<SystemTime> = row.get(11);
    let closed_at: Option<SystemTime> = row.get(14);
    let created_at: SystemTime = row.get(15);
    let updated_at: SystemTime = row.get(16);

    Ok(TaskDetail {
        id: row.get(0),
        title: row.get(1),
        status: row.get(2),
        priority: row.get(3),
        issue_type: row.get(4),
        task_kind: row.get(5),
        assignee: row.get(6),
        parent_id: row.get(7),
        repo,
        description: row.get(8),
        design: row.get(9),
        acceptance_criteria: row.get(10),
        defer_until: defer_until.map(format_system_time_rfc3339),
        pinned: row.get(12),
        close_reason: row.get(13),
        closed_at: closed_at.map(format_system_time_rfc3339),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
        labels,
        dependencies,
        notes,
        total_notes,
    })
}

pub(crate) async fn fetch_task_hold(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<Option<TaskHold>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let row = tx
        .query_opt(
            "SELECT task_id, job_id, reason, by_actor, created_at \
             FROM qm_core.task_holds \
             WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task hold",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    Ok(row.map(|r| {
        let created_at: SystemTime = r.get(4);
        TaskHold {
            task_id: r.get(0),
            job_id: r.get(1),
            reason: r.get(2),
            by_actor: r.get(3),
            created_at: format_system_time_rfc3339(created_at),
        }
    }))
}

pub(crate) async fn fetch_task_holds(
    client: &mut deadpool_postgres::Object,
) -> Result<Vec<TaskHold>, StoreError> {
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT task_id, job_id, reason, by_actor, created_at \
             FROM qm_core.task_holds \
             ORDER BY task_id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list task holds",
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
            TaskHold {
                task_id: r.get(0),
                job_id: r.get(1),
                reason: r.get(2),
                by_actor: r.get(3),
                created_at: format_system_time_rfc3339(created_at),
            }
        })
        .collect())
}

pub(crate) async fn fetch_show_lease(
    client: &mut deadpool_postgres::Object,
    resource: &str,
) -> Result<ResourceLease, StoreError> {
    let resource = resource.trim();
    if !is_valid_lease_resource(resource) {
        return Err(StoreError::InvalidInput(format!(
            "resource {resource:?} must match ^[a-z][a-z0-9_.:/-]{{0,95}}$"
        )));
    }
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let row = tx
        .query_opt(
            "SELECT lease_json::text FROM qm_core.resource_leases WHERE resource = $1",
            &[&resource],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read resource lease",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    let raw: Option<String> = row.and_then(|r| r.get(0));
    let Some(raw) = raw.filter(|s| !s.is_empty()) else {
        return Err(StoreError::LeaseNotFound(format!(
            "{resource} has never been leased"
        )));
    };
    let lease: ResourceLease = serde_json::from_str(&raw).map_err(|err| {
        StoreError::InvalidInput(format!("corrupt lease record for {resource:?}: {err}"))
    })?;
    if lease.id.is_empty() || lease.resource != resource {
        return Err(StoreError::LeaseNotFound(format!(
            "{resource} has never been leased"
        )));
    }
    Ok(lease)
}

pub(crate) async fn fetch_leases(
    client: &mut deadpool_postgres::Object,
) -> Result<Vec<ResourceLease>, StoreError> {
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT lease_json::text \
             FROM qm_core.resource_leases \
             WHERE lease_json IS NOT NULL \
             ORDER BY resource ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list resource leases",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let raw: String = row.get(0);
        if let Ok(lease) = serde_json::from_str::<ResourceLease>(&raw) {
            if !lease.id.is_empty() {
                out.push(lease);
            }
        }
    }
    out.sort_by(|a, b| a.resource.cmp(&b.resource));
    Ok(out)
}

pub(crate) async fn fetch_lease_events(
    client: &mut deadpool_postgres::Object,
    resource: &str,
) -> Result<Vec<ResourceLeaseEvent>, StoreError> {
    let resource = resource.trim();
    if resource.is_empty() {
        return Err(StoreError::InvalidInput(
            "lease resource is required".to_string(),
        ));
    }
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin read-only transaction",
            source,
        })?;
    let rows = tx
        .query(
            "SELECT payload_json::text \
             FROM qm_core.resource_lease_events \
             WHERE resource = $1 \
             ORDER BY id ASC",
            &[&resource],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list resource lease events",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let raw: String = row.get(0);
        if let Ok(ev) = serde_json::from_str::<ResourceLeaseEvent>(&raw) {
            out.push(ev);
        }
    }
    Ok(out)
}

pub fn validate_schema_status(status: &SchemaStatus) -> Result<(), StoreError> {
    if status.max_version != EXPECTED_SCHEMA_VERSION {
        return Err(StoreError::UnsupportedSchema {
            found: status.max_version,
            expected: EXPECTED_SCHEMA_VERSION,
            versions: status.versions.clone(),
        });
    }
    Ok(())
}

pub fn verify_plan_rows(rows: &[ExecutionPlanRow]) -> DigestCheckResult {
    let mut matched = 0usize;
    let mut mismatches = Vec::new();

    for row in rows {
        let plan = match qm_compat::parse_plan(&row.plan_json) {
            Ok(p) => p,
            Err(err) => {
                mismatches.push(DigestMismatch {
                    task_id: row.task_id.clone(),
                    stored_digest: row.digest.clone(),
                    computed_digest: None,
                    error: Some(format!("parse plan_json: {err}")),
                });
                continue;
            }
        };
        let computed = match qm_compat::plan_digest(&plan) {
            Ok(d) => d,
            Err(err) => {
                mismatches.push(DigestMismatch {
                    task_id: row.task_id.clone(),
                    stored_digest: row.digest.clone(),
                    computed_digest: None,
                    error: Some(format!("compute plan digest: {err}")),
                });
                continue;
            }
        };
        if computed == row.digest {
            matched += 1;
        } else {
            mismatches.push(DigestMismatch {
                task_id: row.task_id.clone(),
                stored_digest: row.digest.clone(),
                computed_digest: Some(computed),
                error: None,
            });
        }
    }

    DigestCheckResult {
        total: rows.len(),
        matched,
        mismatches,
    }
}

fn scan_task_summary(row: &Row) -> TaskSummary {
    let created_at: SystemTime = row.get(7);
    let updated_at: SystemTime = row.get(8);
    let closed_at: Option<SystemTime> = row.get(9);
    TaskSummary {
        id: row.get(0),
        title: row.get(1),
        status: row.get(2),
        priority: row.get(3),
        assignee: row.get(4),
        parent_id: row.get(5),
        repo: row.get(6),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
        closed_at: closed_at.map(format_system_time_rfc3339),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn schema_validation_requires_exact_version_16() {
        let ok = SchemaStatus {
            versions: (1..=16).collect(),
            migrations: Vec::new(),
            max_version: 16,
            expected_version: EXPECTED_SCHEMA_VERSION,
        };
        assert!(validate_schema_status(&ok).is_ok());

        for bad_max in [0, 15, 17] {
            let status = SchemaStatus {
                versions: (1..=bad_max).collect(),
                migrations: Vec::new(),
                max_version: bad_max,
                expected_version: EXPECTED_SCHEMA_VERSION,
            };
            let err = validate_schema_status(&status).expect_err("non-16 schema must be refused");
            match err {
                StoreError::UnsupportedSchema {
                    found, expected, ..
                } => {
                    assert_eq!(found, bad_max);
                    assert_eq!(expected, 16);
                }
                other => panic!("unexpected error variant: {other:?}"),
            }
        }
    }

    #[test]
    fn verify_plan_rows_detects_matches_and_mismatches() {
        let sha = "0123456789abcdef0123456789abcdef01234567";
        let raw = format!(
            r#"{{"bead":"b-1","steps":[{{"op":"github.pr.merge","target":"github:acme/app#55","pre":{{"head_sha":"{sha}"}}}}]}}"#
        );
        let good = ExecutionPlanRow {
            digest: "17d872b25513168a56d45a35880fef76798d198210ad63725ba7564157342291".to_string(),
            task_id: Some("b-1".to_string()),
            actor: "worker".to_string(),
            source: "cli".to_string(),
            plan_json: raw.clone(),
            created_at: "2026-12-21T00:00:00Z".to_string(),
        };
        let bad = ExecutionPlanRow {
            digest: "0000000000000000000000000000000000000000000000000000000000000000".to_string(),
            task_id: Some("b-2".to_string()),
            actor: "worker".to_string(),
            source: "cli".to_string(),
            plan_json: raw,
            created_at: "2026-12-21T00:00:00Z".to_string(),
        };

        let ok_res = verify_plan_rows(std::slice::from_ref(&good));
        assert!(ok_res.ok());
        assert_eq!(ok_res.matched, 1);
        assert_eq!(ok_res.total, 1);

        let mixed = verify_plan_rows(&[good, bad]);
        assert!(!mixed.ok());
        assert_eq!(mixed.matched, 1);
        assert_eq!(mixed.total, 2);
        assert_eq!(mixed.mismatches.len(), 1);
        assert_eq!(mixed.mismatches[0].task_id.as_deref(), Some("b-2"));
        assert!(mixed.mismatches[0].computed_digest.is_some());
    }
}
