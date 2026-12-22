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
pub mod ids;
pub mod models;
pub mod schedules;
pub mod store;
pub mod time;
pub mod write;

pub use config::{
    check_config, default_config_path, default_schedules_dir, ConfigCheck, ProfileEntry,
    ProfileGroup, QmConfig, StoreSection, QM_CONFIG_ENV, QM_SCHEDULES_DIR_ENV,
};
pub use error::{ConfigError, LeaseHeldInfo, StoreError};
pub use ids::{
    clean_labels, generate_short_id, id_prefix, is_valid_idempotency_key, is_valid_lease_id,
    is_valid_lease_resource, normalize_task_id_prefix, repo_key_from_labels, short_id_with_rng,
    valid_task_id, EXTERNAL_DEP_PREFIX, FALLBACK_TASK_ID_PREFIX, MAX_TASK_ID_PREFIX_LEN,
    REPO_LABEL_PREFIX, TASK_SHORT_ID_LEN,
};
pub use models::{
    is_valid_dep_type, is_valid_task_kind, is_valid_task_status, CatchupData, ConfiguredSchedule,
    CreateTaskInput, DigestCheckResult, DigestMismatch, EventRow, ExecutionPlanRow, JournalEntry,
    LeaseAcquireInput, LeaseActor, LeaseAttestation, LeaseHolder, LeaseReleaseInput,
    LeaseRenewInput, LeaseResult, NeedsYouTask, OpenDecision, ResourceLease, ResourceLeaseEvent,
    ScheduleEntry, ScheduleRun, SchemaMigration, SchemaStatus, SetTaskHoldInput, TableCounts,
    TaskDependency, TaskDetail, TaskHold, TaskListFilter, TaskNote, TaskSummary,
    DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY, DEP_BLOCKS, DEP_DISCOVERED_FROM,
    DEP_PARENT_CHILD, DEP_RELATED, EXPECTED_SCHEMA_VERSION, LEASE_END_RELEASED, LEASE_END_TTL,
    LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED, LEASE_STATE_HELD, LEASE_STATE_RELEASED,
    LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS, LEASE_TTL_MIN_SECS, PROTOCOL_VERSION,
    TASK_KIND_COUNCIL_HELPER, TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER, VALID_DEP_TYPES,
    VALID_TASK_KINDS, VALID_TASK_STATUSES,
};
pub use schedules::{discover_configured_schedules, merge_schedules};
pub use store::{
    validate_schema_status, verify_plan_rows, ConnectConfig, Store, DEFAULT_PG_DB,
    DEFAULT_PG_SOCKET, DEFAULT_PG_USER, QM_PG_DB_ENV, QM_PG_SOCKET_ENV, QM_PG_USER_ENV,
};
pub use time::{
    format_system_time_rfc3339, parse_duration_seconds, parse_rfc3339_utc, truncate_to_micros,
};
pub use write::{
    check_live_write_guard, lease_acquire_request_digest, WriteStore, QM_ALLOW_LIVE_WRITES_ENV,
};
