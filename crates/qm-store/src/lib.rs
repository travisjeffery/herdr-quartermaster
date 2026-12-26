//! Postgres access over the clean-slate Rust-owned `qm` schema (v1+),
//! including embedded migrations, read-only [`Store`], write-capable
//! [`WriteStore`], and the one-time read-only legacy Go (`qm_core`) importer.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The store-behaviour and import
//! integration tests carry the safety instead.

pub mod assistant;
pub mod candidates;
pub mod cleanup;
pub mod close;
pub mod config;
pub mod decisions;
pub mod dispatch;
pub mod drafts;
pub mod error;
pub mod import;
pub mod listen;
pub mod memory;
pub mod messages;
pub mod migrate;
pub mod notifications;
pub mod projections;
pub mod review;
pub mod schedules;
pub mod store;
pub mod submit;
pub mod trace;
pub mod watches;
pub mod write;

pub use assistant::{
    AdmitDeskInputRequest, AdmitDeskInputResult, CompleteDeskTurnRequest, CompleteDeskTurnResult,
    DeskSupervisorLock, ReconcileDeskInputResult, StartDeskTurnRequest, StartDeskTurnResult,
    StreamSnapshotData, DESK_SUPERVISOR_LOCK_NAMESPACE,
};
pub use cleanup::CleanupSweepLock;
pub use config::{
    check_config, default_config_path, default_schedules_dir, default_state_dir, expand_home,
    load_config, load_config_from_path, resolve_repo_path, resolve_role_instructions,
    resolve_worktree_root, HERDR_CONFIG_PATH_ENV, QM_CONFIG_ENV, QM_SCHEDULES_DIR_ENV,
    QM_STATE_DIR_ENV, QM_WORKTREES_DIR_ENV,
};
pub use dispatch::{DispatchClaimResult, DispatchPreflight};
pub use drafts::{
    ApproveDraftInput, BeginDraftExecuteResult, CreateDraftInput, DeskAuthSessionRecord,
    DraftListFilter, EditDraftInput, ExternalDeliveryReceiptInput, WebAuthnCredentialRecord,
};
pub use error::{AlreadyClaimedInfo, ConfigError, LeaseHeldInfo, StoreError};
pub use import::import_from_legacy;
pub use listen::{
    DeadlineKind, EventListener, QmEventNotification, ReconcileEngineLock, ScheduledDeadline,
    QM_EVENTS_CHANNEL,
};
pub use memory::{
    ApproveMemoryProposalResult, CreateMemoryNodeInput, CreateMemoryProposalInput,
    MemoryListFilter, MemorySearchRequest, SupersedeMemoryNodeInput, SupersedeMemoryNodeResult,
};
pub use migrate::{run_migrations, validate_schema_status, EmbeddedMigration, MIGRATIONS};
pub use notifications::{
    EnqueueNotificationInput, EnqueueNotificationResult, UpsertPushSubscriptionInput,
};
pub use qm_core::*;
pub use schedules::{
    discover_configured_schedules, merge_schedules, merge_schedules_with_stuck, ActiveScheduleTask,
    ActiveScheduledTaskRecord, RecordScheduleRunInput, RecordScheduleStuckInput,
    ScheduleReconcileLock, ScheduleTaskCreation, EVENT_SCHEDULE_EVALUATED, SCHEDULE_LABEL_PREFIX,
    SCHEDULE_OUTCOME_CREATED, SCHEDULE_OUTCOME_DISABLED, SCHEDULE_OUTCOME_DISPATCHED,
    SCHEDULE_OUTCOME_ERROR, SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
};
pub use store::{
    ConnectConfig, Store, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, QM_PG_DB_ENV,
    QM_PG_SOCKET_ENV, QM_PG_USER_ENV,
};
pub use watches::{
    CompleteWatchEvalInput, CompleteWatchEvalResult, CreateWatchInput, WakeSnoozedWatchResult,
    WatchListFilter, WatchProbeReceiptInput,
};
pub use write::{lease_acquire_request_digest, WriteStore};
