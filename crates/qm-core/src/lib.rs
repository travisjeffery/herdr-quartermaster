//! Pure zero-I/O Quartermaster domain crate: task lifecycle types, fenced
//! claims, unified holds, relational leases, close verdicts, versioned
//! canonical envelopes, IDs, time helpers, and config parsing.
//!
//! No Postgres, tokio, or filesystem I/O lives here; `qm-store` and
//! `qm-herdr` are the I/O edges that depend on `qm-core`.

pub mod config;
pub mod envelope;
pub mod error;
pub mod ids;
pub mod models;
pub mod time;

pub use config::{ConfigCheck, ProfileEntry, ProfileGroup, QmConfig, StoreSection};
pub use envelope::{canonical_sha256, sha256_hex, VersionedEnvelope, ENVELOPE_VERSION};
pub use error::DomainError;
pub use ids::{
    advisory_lock_id, clean_labels, clean_posix_path, generate_task_id, is_valid_idempotency_key,
    is_valid_lease_id, is_valid_lease_resource, is_valid_verdict_id, mint_protocol_id,
    require_task_id, short_id_with_rng, valid_task_id, EXTERNAL_DEP_PREFIX, TASK_ID_ATTEMPTS,
    TASK_ID_PREFIX, TASK_SHORT_ID_LEN,
};
pub use models::{
    is_valid_dep_type, is_valid_task_kind, is_valid_task_status, validate_claim_ttl,
    validate_lease_purpose, validate_lease_ttl, validate_writable_status, CatchupData,
    ClaimTaskInput, CloseVerdict, ConfiguredSchedule, CreateTaskInput, Event, ImportReport, Lease,
    LeaseAcquireInput, LeaseReleaseInput, LeaseRenewInput, LeaseResult, NeedsYouTask, OpenDecision,
    ScheduleEntry, ScheduleRun, SchemaMigration, SchemaStatus, SetHoldInput, TableCounts,
    TaskClaim, TaskDependency, TaskDetail, TaskHold, TaskListFilter, TaskNote, TaskSummary,
    UnclaimTaskInput, CLAIM_TTL_MAX_SECS, CLAIM_TTL_MIN_SECS, CURRENT_SCHEMA_VERSION,
    DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY, DEP_BLOCKS, DEP_DISCOVERED_FROM, DEP_RELATED,
    LEASE_END_RELEASED, LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED,
    LEASE_STATE_HELD, LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS,
    LEASE_TTL_MIN_SECS, TASK_KIND_COUNCIL_HELPER, TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER,
    VALID_DEP_TYPES, VALID_TASK_KINDS, VALID_TASK_STATUSES,
};
pub use time::{
    format_system_time_rfc3339, parse_duration_seconds, parse_rfc3339_utc,
    parse_timestamp_or_duration, truncate_to_micros,
};
