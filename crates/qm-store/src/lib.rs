//! Postgres access against the existing Quartermaster store,
//! unchanged: same schema (the Go migration chain, frozen at 16),
//! same roles and row-level security, same digest obligations.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The differential and
//! store-behaviour tests carry the safety instead.

pub mod config;
pub mod error;
pub mod models;
pub mod schedules;
pub mod store;
pub mod time;

pub use config::{
    check_config, default_config_path, default_schedules_dir, ConfigCheck, ProfileEntry,
    ProfileGroup, QmConfig, StoreSection, QM_CONFIG_ENV, QM_SCHEDULES_DIR_ENV,
};
pub use error::{ConfigError, StoreError};
pub use models::{
    is_valid_task_status, CatchupData, ConfiguredSchedule, DigestCheckResult, DigestMismatch,
    ExecutionPlanRow, NeedsYouTask, OpenDecision, ScheduleEntry, ScheduleRun, SchemaMigration,
    SchemaStatus, TableCounts, TaskDependency, TaskDetail, TaskListFilter, TaskNote, TaskSummary,
    EXPECTED_SCHEMA_VERSION, VALID_TASK_STATUSES,
};
pub use schedules::{discover_configured_schedules, merge_schedules};
pub use store::{
    validate_schema_status, verify_plan_rows, ConnectConfig, Store, DEFAULT_PG_DB,
    DEFAULT_PG_SOCKET, DEFAULT_PG_USER, QM_PG_DB_ENV, QM_PG_SOCKET_ENV, QM_PG_USER_ENV,
};
