use std::collections::{BTreeMap, HashMap};
use std::path::Path;
use std::sync::Arc;
use std::time::SystemTime;

use deadpool_postgres::{Manager, ManagerConfig, Pool, RecyclingMethod, Runtime};
use qm_core::{
    format_system_time_rfc3339, is_valid_lease_resource, is_valid_task_status, require_task_id,
    truncate_to_micros, CatchupData, Clock, DagBlockEdge, DagTaskNode, DepType, DomainError, Event,
    Lease, LeaseState, NeedsYouTask, OpenDecision, ScheduleEntry, ScheduleRun, SchemaStatus,
    SystemClock, TableCounts, TaskClaim, TaskDag, TaskDependency, TaskDetail, TaskHold, TaskKind,
    TaskListFilter, TaskNote, TaskStatus, TaskSummary, TaskThrashAlert, VerdictKind,
    EVENT_TASK_THRASHING,
};
use serde_json::Value;
use tokio_postgres::{Config as PgConfig, IsolationLevel, NoTls, Row, Transaction};

use crate::cleanup::{load_latest_cleanup_event_tx, load_pending_cleanups_tx};
use crate::close::load_task_detail_verification_tx;
use crate::dispatch::{
    load_active_dispatches_tx, load_latest_dispatch_failure_tx, load_latest_dispatch_tx,
};
use crate::error::StoreError;
use crate::messages::load_catchup_sibling_data_tx;
use crate::migrate::{read_schema_status_from_client, validate_schema_status};
use crate::review::{load_awaiting_attestation_tasks_tx, load_review_loop_summaries_tx};
use crate::schedules::{
    discover_configured_schedules, load_active_schedule_alert_tx, load_stuck_scheduled_tasks_tx,
    merge_schedules_with_stuck,
};
use crate::submit::load_latest_submission_tx;
use crate::write::WriteStore;

pub const DEFAULT_PG_SOCKET: &str = "/run/user/1000/qm-pg";
pub const DEFAULT_PG_DB: &str = "quartermaster";
pub const DEFAULT_PG_USER: &str = "tj";

pub const QM_PG_SOCKET_ENV: &str = "QM_PG_SOCKET";
pub const QM_PG_DB_ENV: &str = "QM_PG_DB";
pub const QM_PG_USER_ENV: &str = "QM_PG_USER";

const DEFAULT_MAX_POOL_SIZE: usize = 4;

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

    /// Reads connection settings from `QM_PG_SOCKET`, `QM_PG_DB`, and `QM_PG_USER`.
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

/// Read-only pooled Postgres store handle over the Rust-owned `qm` schema.
///
/// Every pooled connection enforces `default_transaction_read_only=on`, and
/// multi-query reads run inside explicit `READ ONLY` `REPEATABLE READ`
/// transactions.
#[derive(Clone)]
pub struct Store {
    pool: Pool,
    config: ConnectConfig,
    clock: Arc<dyn Clock>,
}

impl Store {
    /// Connects read-only and refuses any database whose `qm.schema_migrations`
    /// max version does not match [`qm_core::CURRENT_SCHEMA_VERSION`].
    pub async fn connect(config: ConnectConfig) -> Result<Self, StoreError> {
        let store = Self::connect_unchecked(config).await?;
        store.verify_schema().await?;
        Ok(store)
    }

    pub async fn connect_env() -> Result<Self, StoreError> {
        Self::connect(ConnectConfig::from_env()).await
    }

    /// Connects read-only without enforcing schema version validation (for `doctor`).
    pub async fn connect_unchecked(config: ConnectConfig) -> Result<Self, StoreError> {
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&config.host);
        pg_cfg.dbname(&config.dbname);
        pg_cfg.user(&config.user);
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

        let store = Self {
            pool,
            config,
            clock: Arc::new(SystemClock),
        };
        let _ = store.get_conn_for_connect().await?;
        Ok(store)
    }

    /// Returns a clone of this read-only store handle backed by `clock` so
    /// explicit `$now` SQL predicates use simulated time in tests and DST.
    pub fn with_clock(mut self, clock: Arc<dyn Clock>) -> Self {
        self.clock = clock;
        self
    }

    pub fn now(&self) -> SystemTime {
        truncate_to_micros(self.clock.now())
    }

    pub async fn connect_unchecked_env() -> Result<Self, StoreError> {
        Self::connect_unchecked(ConnectConfig::from_env()).await
    }

    /// Opens an explicitly write-capable [`WriteStore`] (without
    /// `default_transaction_read_only=on`), and
    /// verifying `qm.schema_migrations`.
    pub async fn connect_writer(config: ConnectConfig) -> Result<WriteStore, StoreError> {
        WriteStore::connect(config).await
    }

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

    /// Returns whether the session enforces `default_transaction_read_only = on`.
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

    pub async fn schema_status(&self) -> Result<SchemaStatus, StoreError> {
        let mut client = self.get_conn().await?;
        read_schema_status_from_client(&mut client).await
    }

    pub async fn verify_schema(&self) -> Result<SchemaStatus, StoreError> {
        let status = self.schema_status().await?;
        validate_schema_status(&status)?;
        Ok(status)
    }

    pub async fn list_tasks(
        &self,
        filter: &TaskListFilter,
    ) -> Result<Vec<TaskSummary>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_list_tasks(&mut client, filter, self.now()).await
    }

    pub async fn list_recent_tasks(&self, limit: i64) -> Result<Vec<TaskSummary>, StoreError> {
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        let now = self.now();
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
                "SELECT t.id, t.title, t.status, t.priority, t.repo, t.parent_id, \
                        t.claimed_by, t.claim_fencing, \
                        (t.held_at IS NOT NULL AND (t.hold_until IS NULL OR t.hold_until > $2)) AS held, \
                        t.hold_until, t.created_at, t.updated_at, t.closed_at, \
                        v.kind AS close_verdict_kind \
                 FROM qm.tasks t \
                 LEFT JOIN qm.close_verdicts v ON v.id = t.close_verdict_id \
                 ORDER BY t.created_at DESC, t.id DESC \
                 LIMIT $1",
                &[&limit, &now],
            )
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

    pub async fn list_ready_tasks(&self, limit: i64) -> Result<Vec<TaskSummary>, StoreError> {
        self.list_ready_tasks_filtered(None, limit).await
    }

    pub async fn list_ready_tasks_filtered(
        &self,
        repo: Option<&str>,
        limit: i64,
    ) -> Result<Vec<TaskSummary>, StoreError> {
        self.list_ready_tasks_at(repo, limit, self.now()).await
    }

    /// Builds the in-memory [`TaskDag`] over all non-closed tasks and `blocks`
    /// edges evaluated at `self.now()`.
    pub async fn load_task_dag(&self) -> Result<TaskDag, StoreError> {
        self.load_task_dag_at(self.now()).await
    }

    /// Builds the in-memory [`TaskDag`] over all non-closed tasks and `blocks`
    /// edges evaluated at explicit `now`.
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

    /// Lists active thrashing alerts (`task.thrashing` events recorded on
    /// non-closed tasks).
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

    /// Evaluates task readiness strictly against explicit `now` (never SQL `now()`)
    /// and ranks ready tasks via [`TaskDag::ready_ranked`] (effective priority
    /// inheritance, critical-path depth, and direct unblock fan-out).
    pub async fn list_ready_tasks_at(
        &self,
        repo: Option<&str>,
        limit: i64,
        now: SystemTime,
    ) -> Result<Vec<TaskSummary>, StoreError> {
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        if limit == 0 {
            return Ok(Vec::new());
        }
        let now = truncate_to_micros(now);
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
        let repo_clean = repo.map(str::trim).filter(|s| !s.is_empty());
        let dag = load_task_dag_tx(&tx, now, None).await?;
        let mut ranked = dag.ready_ranked(repo_clean);
        ranked.truncate(limit as usize);
        if ranked.is_empty() {
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit read-only transaction",
                source,
            })?;
            return Ok(Vec::new());
        }

        let ranked_ids: Vec<String> = ranked.iter().map(|r| r.task_id.clone()).collect();
        let rows = tx
            .query(
                "SELECT t.id, t.title, t.status, t.priority, t.repo, t.parent_id, \
                        t.claimed_by, t.claim_fencing, \
                        FALSE AS held, t.hold_until, t.created_at, t.updated_at, t.closed_at, \
                        NULL::text AS close_verdict_kind \
                 FROM qm.tasks t \
                 WHERE t.id = ANY($1)",
                &[&ranked_ids],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "fetch ready task summaries",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        let mut by_id: HashMap<String, TaskSummary> = HashMap::with_capacity(rows.len());
        for row in &rows {
            let summary = scan_task_summary(row);
            by_id.insert(summary.id.clone(), summary);
        }

        let mut out = Vec::with_capacity(ranked.len());
        for r in ranked {
            if let Some(mut summary) = by_id.remove(&r.task_id) {
                summary.effective_priority = Some(r.effective_priority);
                summary.critical_path_depth = Some(r.critical_path_depth);
                summary.unblocks_count = Some(r.direct_unblocks_count);
                out.push(summary);
            }
        }
        Ok(out)
    }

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

    pub async fn catchup(&self) -> Result<CatchupData, StoreError> {
        let now = self.now();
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
                 FROM qm.tasks \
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

        let held_count: i64 = tx
            .query_one(
                "SELECT COUNT(*) FROM qm.tasks \
                 WHERE status <> 'closed' \
                   AND held_at IS NOT NULL \
                   AND (hold_until IS NULL OR hold_until > $1)",
                &[&now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "count held tasks",
                source,
            })?
            .get(0);

        let needs_you_rows = tx
            .query(
                "SELECT t.id, t.title, t.priority, t.claimed_by, t.parent_id, \
                        t.repo, t.updated_at, \
                        d.id AS decision_id, d.kind AS decision_kind, \
                        NULLIF(d.question, '') AS question, \
                        d.opened_at \
                 FROM qm.tasks t \
                 LEFT JOIN LATERAL ( \
                     SELECT id, kind, question, opened_at \
                     FROM qm.decisions \
                     WHERE task_id = t.id AND state = 'open' \
                     ORDER BY opened_at DESC, id ASC \
                     LIMIT 1 \
                 ) d ON TRUE \
                 WHERE t.status = 'needs_me' \
                 ORDER BY t.priority ASC, d.opened_at ASC NULLS LAST, t.updated_at ASC, t.id ASC",
                &[],
            )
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
                    claimed_by: r.get(3),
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

        let other_dec_rows = tx
            .query(
                "SELECT d.id, d.kind, d.task_id, t.status, d.subject, d.class, \
                        d.question, d.opened_at \
                 FROM qm.decisions d \
                 LEFT JOIN qm.tasks t ON t.id = d.task_id \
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
                let raw_status: Option<String> = r.get(3);
                let task_status = raw_status.as_deref().map(TaskStatus::parse).transpose()?;
                Ok(OpenDecision {
                    id: r.get(0),
                    kind: r.get(1),
                    task_id: r.get(2),
                    task_status,
                    subject: r.get(4),
                    class: r.get(5),
                    question: r.get(6),
                    opened_at: format_system_time_rfc3339(opened_at),
                })
            })
            .collect::<Result<Vec<_>, StoreError>>()?;

        let closed_rows = tx
            .query(
                "SELECT t.id, t.title, t.status, t.priority, t.repo, t.parent_id, \
                        t.claimed_by, t.claim_fencing, \
                        (t.held_at IS NOT NULL AND (t.hold_until IS NULL OR t.hold_until > $1)) AS held, \
                        t.hold_until, t.created_at, t.updated_at, t.closed_at, \
                        v.kind AS close_verdict_kind \
                 FROM qm.tasks t \
                 LEFT JOIN qm.close_verdicts v ON v.id = t.close_verdict_id \
                 WHERE t.status = 'closed' \
                 ORDER BY t.closed_at DESC NULLS LAST, t.id DESC \
                 LIMIT 10",
                &[&now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read recently closed tasks",
                source,
            })?;
        let recently_closed: Vec<TaskSummary> = closed_rows.iter().map(scan_task_summary).collect();
        let active_dispatches = load_active_dispatches_tx(&tx).await?;
        let stuck_scheduled_tasks = load_stuck_scheduled_tasks_tx(&tx).await?;
        let thrashing_tasks = load_active_thrashing_tasks_tx(&tx).await?;
        let pending_cleanups = load_pending_cleanups_tx(&tx).await?;
        let awaiting_attestation = load_awaiting_attestation_tasks_tx(&tx).await?;
        let active_review_loops = load_review_loop_summaries_tx(&tx, false).await?;
        let (overdue_handoffs, recent_sibling_activity) =
            load_catchup_sibling_data_tx(&tx, now).await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(CatchupData {
            status_counts,
            total_non_closed,
            held_count,
            needs_you_count: needs_you.len(),
            needs_you,
            awaiting_attestation,
            other_open_decisions_count: other_open_decisions.len(),
            other_open_decisions,
            active_review_loops,
            active_dispatches,
            stuck_scheduled_tasks,
            thrashing_tasks,
            pending_cleanups_count: pending_cleanups.len(),
            pending_cleanups,
            overdue_handoffs,
            recent_sibling_activity,
            recently_closed,
        })
    }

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
                 FROM qm.schedule_runs \
                 ORDER BY name ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.schedule_runs",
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

    pub async fn list_schedules(
        &self,
        schedules_dir: &Path,
    ) -> Result<Vec<ScheduleEntry>, StoreError> {
        let configured = discover_configured_schedules(schedules_dir)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_schedules transaction",
                source,
            })?;
        let rows = tx
            .query(
                "SELECT name, last_eval_at, last_outcome, last_task_id, updated_at \
                 FROM qm.schedule_runs \
                 ORDER BY name ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.schedule_runs",
                source,
            })?;
        let runs: Vec<ScheduleRun> = rows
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
            .collect();
        let stuck_tasks = load_stuck_scheduled_tasks_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_schedules transaction",
            source,
        })?;
        Ok(merge_schedules_with_stuck(configured, runs, stuck_tasks))
    }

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
                    (SELECT COUNT(*) FROM qm.tasks), \
                    (SELECT COUNT(*) FROM qm.task_notes), \
                    (SELECT COUNT(*) FROM qm.task_labels), \
                    (SELECT COUNT(*) FROM qm.task_dependencies), \
                    (SELECT COUNT(*) FROM qm.leases), \
                    (SELECT COUNT(*) FROM qm.events), \
                    (SELECT COUNT(*) FROM qm.decisions), \
                    (SELECT COUNT(*) FROM qm.close_verdicts), \
                    (SELECT COUNT(*) FROM qm.review_loops), \
                    (SELECT COUNT(*) FROM qm.schedule_runs), \
                    (to_regclass('qm.messages') IS NOT NULL)",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "count core tables",
                source,
            })?;
        let has_messages: bool = row.get(10);
        let messages_count: i64 = if has_messages {
            tx.query_one("SELECT COUNT(*) FROM qm.messages", &[])
                .await
                .map_err(|source| StoreError::Query {
                    context: "count qm.messages",
                    source,
                })?
                .get(0)
        } else {
            0
        };
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit read-only transaction",
            source,
        })?;

        Ok(TableCounts {
            tasks: row.get(0),
            notes: row.get(1),
            labels: row.get(2),
            dependencies: row.get(3),
            leases: row.get(4),
            events: row.get(5),
            decisions: row.get(6),
            close_verdicts: row.get(7),
            review_loops: row.get(8),
            schedule_runs: row.get(9),
            messages: messages_count,
        })
    }
}

// ---------------------------------------------------------------------------
// Shared read helpers used by both Store and WriteStore
// ---------------------------------------------------------------------------

pub(crate) async fn fetch_list_tasks(
    client: &mut deadpool_postgres::Object,
    filter: &TaskListFilter,
    now: SystemTime,
) -> Result<Vec<TaskSummary>, StoreError> {
    let now = truncate_to_micros(now);
    if let Some(limit) = filter.limit {
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
    }
    if let Some(status) = &filter.status {
        if !is_valid_task_status(status) {
            return Err(DomainError::InvalidStatus(status.clone()).into());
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

    let mut sql = String::from(
        "SELECT t.id, t.title, t.status, t.priority, t.repo, t.parent_id, \
                t.claimed_by, t.claim_fencing, \
                (t.held_at IS NOT NULL AND (t.hold_until IS NULL OR t.hold_until > $1)) AS held, \
                t.hold_until, t.created_at, t.updated_at, t.closed_at, \
                v.kind AS close_verdict_kind \
         FROM qm.tasks t \
         LEFT JOIN qm.close_verdicts v ON v.id = t.close_verdict_id",
    );
    let mut conds: Vec<String> = Vec::new();
    let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = vec![&now];
    let status_param;
    let repo_param;
    let limit_param;

    if let Some(status) = &filter.status {
        status_param = status.as_str();
        params.push(&status_param);
        conds.push(format!("t.status = ${}", params.len()));
    } else if !filter.include_closed {
        conds.push("t.status <> 'closed'".to_string());
    }
    if let Some(repo) = filter
        .repo
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        repo_param = repo;
        params.push(&repo_param);
        conds.push(format!("t.repo = ${}", params.len()));
    }

    if !conds.is_empty() {
        sql.push_str(" WHERE ");
        sql.push_str(&conds.join(" AND "));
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
    let id = require_task_id(id, "task id")?;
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
            "SELECT id, title, status, priority, issue_type, task_kind, repo, parent_id, \
                    incarnation, claimed_by, claim_fencing, claimed_at, claim_expires_at, \
                    hold_reason, hold_by, hold_until, held_at, \
                    description, design, acceptance_criteria, \
                    close_verdict_id, close_reason, closed_at, created_at, updated_at \
             FROM qm.tasks \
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
        return Err(StoreError::TaskNotFound(id));
    };

    let label_rows = tx
        .query(
            "SELECT label FROM qm.task_labels WHERE task_id = $1 ORDER BY label ASC",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task labels",
            source,
        })?;
    let labels: Vec<String> = label_rows.into_iter().map(|r| r.get(0)).collect();

    let dep_rows = tx
        .query(
            "SELECT d.id, \
                    COALESCE(d.depends_on_task_id, d.depends_on_external) AS depends_on, \
                    d.depends_on_external IS NOT NULL AS is_external, \
                    d.dep_type, \
                    dep_t.status AS depends_on_status, \
                    d.created_at \
             FROM qm.task_dependencies d \
             LEFT JOIN qm.tasks dep_t ON dep_t.id = d.depends_on_task_id \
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
            let raw_dep_type: String = r.get(3);
            let raw_dep_status: Option<String> = r.get(4);
            Ok(TaskDependency {
                id: r.get(0),
                depends_on: r.get(1),
                is_external: r.get(2),
                dep_type: DepType::parse(&raw_dep_type)?,
                depends_on_status: raw_dep_status
                    .as_deref()
                    .map(TaskStatus::parse)
                    .transpose()?,
                created_at: format_system_time_rfc3339(created_at),
            })
        })
        .collect::<Result<Vec<_>, StoreError>>()?;

    let total_notes: i64 = tx
        .query_one(
            "SELECT COUNT(*) FROM qm.task_notes WHERE task_id = $1",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "count task notes",
            source,
        })?
        .get(0);

    let note_rows = tx
        .query(
            "SELECT id, seq, actor, body, created_at \
             FROM qm.task_notes \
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

    let task_id: String = row.get(0);
    let title: String = row.get(1);
    let status_raw: String = row.get(2);
    let status = TaskStatus::parse(&status_raw)?;
    let task_kind_raw: String = row.get(5);
    let task_kind = TaskKind::parse(&task_kind_raw)?;
    let claimed_at: Option<SystemTime> = row.get(11);
    let claim_expires_at: Option<SystemTime> = row.get(12);
    let hold_reason: String = row.get(13);
    let hold_by: String = row.get(14);
    let hold_until: Option<SystemTime> = row.get(15);
    let held_at: Option<SystemTime> = row.get(16);
    let description: String = row.get(17);
    let design: String = row.get(18);
    let acceptance_criteria: String = row.get(19);
    let close_verdict_id: Option<String> = row.get(20);
    let close_reason: String = row.get(21);
    let closed_at: Option<SystemTime> = row.get(22);
    let created_at: SystemTime = row.get(23);
    let updated_at: SystemTime = row.get(24);

    let (close_verdict, latest_evaluation, pending_attestation) = load_task_detail_verification_tx(
        &tx,
        &task_id,
        &title,
        &description,
        &acceptance_criteria,
        status.as_str(),
        close_verdict_id.as_deref(),
        None,
    )
    .await?;

    let latest_dispatch = load_latest_dispatch_tx(&tx, &task_id).await?;
    let latest_dispatch_failure = load_latest_dispatch_failure_tx(&tx, &task_id).await?;
    let latest_cleanup = load_latest_cleanup_event_tx(&tx, &task_id).await?;
    let active_schedule_alert = load_active_schedule_alert_tx(&tx, &task_id).await?;
    let latest_submission = load_latest_submission_tx(&tx, &task_id).await?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    let hold = held_at.map(|at| TaskHold {
        task_id: task_id.clone(),
        reason: hold_reason,
        by_actor: hold_by,
        until: hold_until.map(format_system_time_rfc3339),
        held_at: format_system_time_rfc3339(at),
    });

    Ok(TaskDetail {
        id: task_id,
        title,
        status,
        priority: row.get(3),
        issue_type: row.get(4),
        task_kind,
        repo: row.get(6),
        parent_id: row.get(7),
        incarnation: row.get(8),
        claim: TaskClaim {
            claimed_by: row.get(9),
            fencing: row.get(10),
            claimed_at: claimed_at.map(format_system_time_rfc3339),
            expires_at: claim_expires_at.map(format_system_time_rfc3339),
        },
        hold,
        description,
        design,
        acceptance_criteria,
        close_verdict_id,
        close_verdict,
        close_reason,
        closed_at: closed_at.map(format_system_time_rfc3339),
        latest_evaluation,
        pending_attestation,
        latest_dispatch,
        latest_dispatch_failure,
        latest_cleanup,
        active_schedule_alert,
        latest_submission,
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
        labels,
        dependencies,
        notes,
        total_notes,
    })
}

pub(crate) async fn fetch_notes(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
) -> Result<Vec<TaskNote>, StoreError> {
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
    let rows = tx
        .query(
            "SELECT id, seq, actor, body, created_at \
             FROM qm.task_notes \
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

pub(crate) async fn fetch_note_by_seq(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
    seq: i32,
) -> Result<Option<TaskNote>, StoreError> {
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
            "SELECT id, seq, actor, body, created_at \
             FROM qm.task_notes \
             WHERE task_id = $1 AND seq = $2",
            &[&task_id, &seq],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task note by seq",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    Ok(row.map(|r| {
        let created_at: SystemTime = r.get(4);
        TaskNote {
            id: r.get(0),
            seq: r.get(1),
            actor: r.get(2),
            body: r.get(3),
            created_at: format_system_time_rfc3339(created_at),
        }
    }))
}

pub(crate) async fn fetch_hold(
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
            "SELECT id, hold_reason, hold_by, hold_until, held_at \
             FROM qm.tasks \
             WHERE id = $1 AND held_at IS NOT NULL",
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
    Ok(row.map(scan_task_hold))
}

pub(crate) async fn fetch_holds(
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
            "SELECT id, hold_reason, hold_by, hold_until, held_at \
             FROM qm.tasks \
             WHERE held_at IS NOT NULL \
             ORDER BY id ASC",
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
    Ok(rows.into_iter().map(scan_task_hold).collect())
}

pub(crate) async fn fetch_show_lease(
    client: &mut deadpool_postgres::Object,
    resource: &str,
) -> Result<Lease, StoreError> {
    let resource = resource.trim();
    if !is_valid_lease_resource(resource) {
        return Err(DomainError::InvalidInput(format!(
            "resource {resource:?} must match ^[a-z][a-z0-9_.:/-]{{0,95}}$"
        ))
        .into());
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
            "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                    acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
             FROM qm.leases \
             WHERE resource = $1",
            &[&resource],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read lease",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    let Some(row) = row else {
        return Err(StoreError::LeaseNotFound(format!(
            "{resource} has never been leased"
        )));
    };
    Ok(scan_lease(&row))
}

pub(crate) async fn fetch_leases(
    client: &mut deadpool_postgres::Object,
) -> Result<Vec<Lease>, StoreError> {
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
            "SELECT resource, lease_id, holder_task_id, fencing, state, purpose, ttl_seconds, \
                    acquired_at, expires_at, renewed_at, ended_at, end_reason, actor, updated_at \
             FROM qm.leases \
             ORDER BY resource ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list leases",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;
    Ok(rows.iter().map(scan_lease).collect())
}

pub(crate) async fn fetch_events(
    client: &mut deadpool_postgres::Object,
    after_seq: i64,
    entity_type: Option<&str>,
    entity_id: Option<&str>,
    limit: i64,
) -> Result<Vec<Event>, StoreError> {
    if limit < 0 {
        return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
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
    let et = entity_type.unwrap_or("");
    let eid = entity_id.unwrap_or("");
    let rows = tx
        .query(
            "SELECT seq, event_id, schema_v, kind, entity_type, entity_id, actor, \
                    payload::text, created_at \
             FROM qm.events \
             WHERE seq > $1 \
               AND ($2 = '' OR entity_type = $2) \
               AND ($3 = '' OR entity_id = $3) \
             ORDER BY seq ASC \
             LIMIT $4",
            &[&after_seq, &et, &eid, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.events",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit read-only transaction",
        source,
    })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let raw_payload: String = row.get(7);
        let payload: Value = serde_json::from_str(&raw_payload).map_err(|err| {
            DomainError::InvalidInput(format!("corrupt event payload json: {err}"))
        })?;
        let created_at: SystemTime = row.get(8);
        out.push(Event {
            seq: row.get(0),
            event_id: row.get(1),
            schema_v: row.get(2),
            kind: row.get(3),
            entity_type: row.get(4),
            entity_id: row.get(5),
            actor: row.get(6),
            payload,
            created_at: format_system_time_rfc3339(created_at),
        });
    }
    Ok(out)
}

fn scan_task_summary(row: &Row) -> TaskSummary {
    let hold_until: Option<SystemTime> = row.get(9);
    let created_at: SystemTime = row.get(10);
    let updated_at: SystemTime = row.get(11);
    let closed_at: Option<SystemTime> = row.get(12);
    let status_raw: String = row.get(2);
    let status = TaskStatus::parse(&status_raw).unwrap_or(TaskStatus::Open);
    let close_verdict_kind_raw: Option<String> = row.get(13);
    let close_verdict_kind = close_verdict_kind_raw
        .as_deref()
        .and_then(|k| VerdictKind::parse(k).ok());
    TaskSummary {
        id: row.get(0),
        title: row.get(1),
        status,
        priority: row.get(3),
        repo: row.get(4),
        parent_id: row.get(5),
        claimed_by: row.get(6),
        claim_fencing: row.get(7),
        held: row.get(8),
        hold_until: hold_until.map(format_system_time_rfc3339),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
        closed_at: closed_at.map(format_system_time_rfc3339),
        close_verdict_kind,
        effective_priority: None,
        critical_path_depth: None,
        unblocks_count: None,
    }
}

/// Loads all non-closed tasks (plus optionally one specific closed task such as
/// the task being closed right now) and their `blocks` edges inside an active
/// transaction to construct a [`TaskDag`].
pub(crate) async fn load_task_dag_tx(
    tx: &Transaction<'_>,
    now: SystemTime,
    include_task_id: Option<&str>,
) -> Result<TaskDag, StoreError> {
    let task_rows = if let Some(tid) = include_task_id {
        tx.query(
            "SELECT id, status, priority, task_kind, repo, parent_id, \
                    (claimed_by <> '' AND (claim_expires_at IS NULL OR claim_expires_at > $1)) AS claimed, \
                    (held_at IS NOT NULL AND (hold_until IS NULL OR hold_until > $1)) AS held, \
                    created_at \
             FROM qm.tasks \
             WHERE status <> 'closed' OR id = $2",
            &[&now, &tid],
        )
        .await
    } else {
        tx.query(
            "SELECT id, status, priority, task_kind, repo, parent_id, \
                    (claimed_by <> '' AND (claim_expires_at IS NULL OR claim_expires_at > $1)) AS claimed, \
                    (held_at IS NOT NULL AND (hold_until IS NULL OR hold_until > $1)) AS held, \
                    created_at \
             FROM qm.tasks \
             WHERE status <> 'closed'",
            &[&now],
        )
        .await
    }
    .map_err(|source| StoreError::Query {
        context: "load tasks for TaskDag",
        source,
    })?;

    let mut nodes = Vec::with_capacity(task_rows.len());
    for row in &task_rows {
        let status_raw: String = row.get(1);
        let kind_raw: String = row.get(3);
        let created_at: SystemTime = row.get(8);
        nodes.push(DagTaskNode {
            id: row.get(0),
            status: TaskStatus::parse(&status_raw).unwrap_or(TaskStatus::Open),
            priority: row.get(2),
            task_kind: TaskKind::parse(&kind_raw).unwrap_or(TaskKind::Task),
            repo: row.get(4),
            parent_id: row.get(5),
            claimed: row.get(6),
            held: row.get(7),
            created_at: format_system_time_rfc3339(created_at),
        });
    }

    let edge_rows = tx
        .query(
            "SELECT d.task_id, d.depends_on_task_id, d.depends_on_external \
             FROM qm.task_dependencies d \
             JOIN qm.tasks t ON t.id = d.task_id \
             WHERE d.dep_type = 'blocks' AND t.status <> 'closed'",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load blocks edges for TaskDag",
            source,
        })?;

    let mut edges = Vec::with_capacity(edge_rows.len());
    for row in &edge_rows {
        edges.push(DagBlockEdge {
            task_id: row.get(0),
            depends_on_task_id: row.get(1),
            depends_on_external: row.get(2),
        });
    }

    Ok(TaskDag::build(nodes, &edges))
}

/// Loads the latest `task.thrashing` alert per non-closed task where the alert
/// has not been superseded by a newer `task.closed`, `task.submitted`, or
/// `task.status_changed` event.
pub(crate) async fn load_active_thrashing_tasks_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<TaskThrashAlert>, StoreError> {
    let rows = tx
        .query(
            "SELECT DISTINCT ON (e.entity_id) \
                    e.entity_id, e.event_id, e.payload::text, e.created_at \
             FROM qm.events e \
             JOIN qm.tasks t ON t.id = e.entity_id \
             WHERE e.entity_type = 'task' \
               AND e.kind = $1 \
               AND t.status <> 'closed' \
               AND NOT EXISTS ( \
                   SELECT 1 FROM qm.events newer \
                   WHERE newer.entity_type = 'task' \
                     AND newer.entity_id = e.entity_id \
                     AND newer.seq > e.seq \
                     AND newer.kind IN ('task.closed', 'task.submitted', 'task.status_changed', 'review.verdict') \
               ) \
             ORDER BY e.entity_id ASC, e.seq DESC",
            &[&EVENT_TASK_THRASHING],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load active thrashing task alerts",
            source,
        })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let task_id: String = row.get(0);
        let event_id: String = row.get(1);
        let payload_raw: String = row.get(2);
        let created_at: SystemTime = row.get(3);
        let payload: Value = serde_json::from_str(&payload_raw).unwrap_or(Value::Null);
        let reason_code = payload
            .get("reason_code")
            .and_then(Value::as_str)
            .unwrap_or("thrash_loop_detected")
            .to_string();
        let summary = payload
            .get("summary")
            .and_then(Value::as_str)
            .unwrap_or("worker thrashing detected by hook loop guard")
            .to_string();
        let tool_calls_total = payload
            .get("tool_calls_total")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        let consecutive_failures = payload
            .get("consecutive_failures")
            .and_then(Value::as_u64)
            .unwrap_or(0) as u32;
        out.push(TaskThrashAlert {
            task_id,
            reason_code,
            summary,
            tool_calls_total,
            consecutive_failures,
            event_id,
            detected_at: format_system_time_rfc3339(created_at),
        });
    }
    out.sort_by(|a, b| {
        b.detected_at
            .cmp(&a.detected_at)
            .then_with(|| a.task_id.cmp(&b.task_id))
    });
    Ok(out)
}

fn scan_task_hold(row: Row) -> TaskHold {
    let until: Option<SystemTime> = row.get(3);
    let held_at: SystemTime = row.get(4);
    TaskHold {
        task_id: row.get(0),
        reason: row.get(1),
        by_actor: row.get(2),
        until: until.map(format_system_time_rfc3339),
        held_at: format_system_time_rfc3339(held_at),
    }
}

pub(crate) fn scan_lease(row: &Row) -> Lease {
    let acquired_at: SystemTime = row.get(7);
    let expires_at: SystemTime = row.get(8);
    let renewed_at: Option<SystemTime> = row.get(9);
    let ended_at: Option<SystemTime> = row.get(10);
    let updated_at: SystemTime = row.get(13);
    let state_raw: String = row.get(4);
    let state = LeaseState::parse(&state_raw).unwrap_or(LeaseState::Held);
    Lease {
        resource: row.get(0),
        lease_id: row.get(1),
        holder_task_id: row.get(2),
        fencing: row.get(3),
        state,
        purpose: row.get(5),
        ttl_seconds: row.get(6),
        acquired_at: format_system_time_rfc3339(acquired_at),
        expires_at: format_system_time_rfc3339(expires_at),
        renewed_at: renewed_at.map(format_system_time_rfc3339),
        ended_at: ended_at.map(format_system_time_rfc3339),
        end_reason: row.get(11),
        actor: row.get(12),
        updated_at: format_system_time_rfc3339(updated_at),
    }
}

#[cfg(test)]
mod tests {
    use qm_core::CURRENT_SCHEMA_VERSION;

    use super::*;

    #[test]
    fn schema_validation_requires_exact_current_version() {
        let ok = SchemaStatus {
            versions: vec![1, CURRENT_SCHEMA_VERSION],
            migrations: Vec::new(),
            max_version: CURRENT_SCHEMA_VERSION,
            expected_version: CURRENT_SCHEMA_VERSION,
        };
        assert!(validate_schema_status(&ok).is_ok());

        for bad in [
            0,
            1,
            CURRENT_SCHEMA_VERSION - 1,
            CURRENT_SCHEMA_VERSION + 1,
            16,
        ] {
            let status = SchemaStatus {
                versions: vec![bad],
                migrations: Vec::new(),
                max_version: bad,
                expected_version: CURRENT_SCHEMA_VERSION,
            };
            let err =
                validate_schema_status(&status).expect_err("non-current schema must be refused");
            assert!(matches!(
                err,
                StoreError::UnsupportedSchema {
                    found,
                    expected: CURRENT_SCHEMA_VERSION,
                    ..
                } if found == bad
            ));
        }
    }
}
