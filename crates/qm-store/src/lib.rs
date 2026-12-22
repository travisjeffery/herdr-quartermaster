//! Postgres access over the clean-slate Rust-owned `qm` schema (v1),
//! including embedded migrations, read-only [`Store`], write-capable
//! [`WriteStore`], and the one-time read-only legacy Go (`qm_core`) importer.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The store-behaviour and import
//! integration tests carry the safety instead.

pub mod close;
pub mod config;
pub mod dispatch;
pub mod error;
pub mod import;
pub mod migrate;
pub mod schedules;
pub mod store;
pub mod write;

pub use config::{
    check_config, default_config_path, default_schedules_dir, expand_home, load_config,
    load_config_from_path, resolve_repo_path, resolve_worktree_root, HERDR_CONFIG_PATH_ENV,
    QM_CONFIG_ENV, QM_SCHEDULES_DIR_ENV, QM_WORKTREES_DIR_ENV,
};
pub use dispatch::{DispatchClaimResult, DispatchPreflight};
pub use error::{AlreadyClaimedInfo, ConfigError, LeaseHeldInfo, StoreError};
pub use import::import_from_legacy;
pub use migrate::{run_migrations, validate_schema_status, EmbeddedMigration, MIGRATIONS};
pub use qm_core::{
    advisory_lock_id, agent_name_for_task, branch_for_task, build_evaluation_skeleton,
    canonical_sha256, clean_labels, clean_posix_path, criteria_digest, enumerate_criteria,
    evaluate_criteria, evaluation_context_digest, extract_evidence_pointers, format_attested_note,
    format_dispatch_note, format_failed_note, format_system_time_rfc3339, format_unverifiable_note,
    format_verified_note, format_weak_note, generate_task_id, is_branch_for_task,
    is_valid_dep_type, is_valid_idempotency_key, is_valid_lease_id, is_valid_lease_resource,
    is_valid_task_kind, is_valid_task_status, is_valid_verdict_id, mint_protocol_id,
    parse_attestation_json, parse_duration_seconds, parse_evaluation_json, parse_rfc3339_utc,
    parse_timestamp_or_duration, require_task_id, sanitize_slug, sanitize_worktree_branch,
    set_model_arg, sha256_hex, short_id_with_rng, short_title, sort_prime_dependencies,
    truncate_to_micros, valid_task_id, validate_agent_kind, validate_attest_caller_context,
    validate_attestation, validate_claim_ttl, validate_lease_purpose, validate_lease_ttl,
    validate_weak_criteria, validate_writable_status, ActiveDispatch, AgentSection,
    AttestCloseInput, AttestationInput, AttestedCriterion, AttestedCriterionInput,
    BlockedCriterion, CatchupData, ClaimTaskInput, CloseOutcome, CloseResult, CloseVerdict,
    ConfigCheck, ConfiguredSchedule, CreateTaskInput, CriteriaSet, CriterionEvaluation,
    CriterionSkeleton, CriterionStatus, DispatchMode, DispatchRecord, DomainError,
    EvaluateCloseInput, EvaluationInput, EvaluationOutcome, EvaluationRecord, EvaluationSkeleton,
    Event, EvidencePointers, FailedCriterion, ImportReport, Lease, LeaseAcquireInput,
    LeaseReleaseInput, LeaseRenewInput, LeaseResult, NeedsYouTask, OpenDecision,
    OperatorCloseInput, PassedCriterion, PendingAttestation, PrimeData, PrimeDependency,
    ProfileEntry, ProfileGroup, QmConfig, RecordDispatchInput, ScheduleEntry, ScheduleRun,
    SchemaMigration, SchemaStatus, SetHoldInput, StoreSection, TableCounts, TaskClaim,
    TaskDependency, TaskDetail, TaskEvaluationEntry, TaskHold, TaskListFilter, TaskNote,
    TaskRelationSummary, TaskSummary, TaskVerificationState, UnclaimTaskInput, ValidatedEvaluation,
    VerifyPrimeData, VersionedEnvelope, WeakCriteriaCloseInput, WeakCriteriaInput, WorkerIdentity,
    WorktreesSection, CLAIM_TTL_MAX_SECS, CLAIM_TTL_MIN_SECS, CURRENT_SCHEMA_VERSION,
    DEFAULT_BASE_BRANCH, DEFAULT_PRIME_CHILDREN_LIMIT, DEFAULT_PRIME_NOTES_LIMIT,
    DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY, DEFAULT_WORKER_AGENT, DEP_BLOCKS,
    DEP_DISCOVERED_FROM, DEP_RELATED, DERIVED_GOAL_CRITERION, DISPATCH_NOTE_PREFIX,
    ENVELOPE_VERSION, EVENT_TASK_CLOSED, EVENT_TASK_DISPATCHED, EVENT_VERIFY_FAILED,
    EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK, EXTERNAL_DEP_PREFIX, LEASE_END_RELEASED,
    LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED, LEASE_STATE_HELD,
    LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS, LEASE_TTL_MIN_SECS,
    MAX_CLOSE_INPUT_BYTES, QM_WORKER_TASK_ENV, TASK_ID_ATTEMPTS, TASK_ID_PREFIX,
    TASK_KIND_COUNCIL_HELPER, TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER, TASK_SHORT_ID_LEN,
    VALID_DEP_TYPES, VALID_TASK_KINDS, VALID_TASK_STATUSES, VALID_VERDICT_KINDS,
    VERDICT_KIND_ATTESTED, VERDICT_KIND_LEGACY_IMPORT, VERDICT_KIND_OPERATOR,
    VERDICT_KIND_VERIFIED, VERIFY_NOTE_PREFIX,
};
pub use schedules::{discover_configured_schedules, merge_schedules};
pub use store::{
    ConnectConfig, Store, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, QM_PG_DB_ENV,
    QM_PG_SOCKET_ENV, QM_PG_USER_ENV,
};
pub use write::{
    check_live_write_guard, lease_acquire_request_digest, WriteStore, QM_ALLOW_LIVE_WRITES_ENV,
};
