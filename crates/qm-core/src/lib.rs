//! Pure zero-I/O Quartermaster domain crate: task lifecycle types, fenced
//! claims, unified holds, relational leases, close verdicts, versioned
//! canonical envelopes, IDs, time helpers, and config parsing.
//!
//! No Postgres, tokio, or filesystem I/O lives here; `qm-store` and
//! `qm-herdr` are the I/O edges that depend on `qm-core`.

pub mod close;
pub mod config;
pub mod envelope;
pub mod error;
pub mod ids;
pub mod models;
pub mod prime;
pub mod time;

pub use close::{
    build_evaluation_skeleton, criteria_digest, enumerate_criteria, evaluate_criteria,
    evaluation_context_digest, extract_evidence_pointers, format_attested_note, format_failed_note,
    format_unverifiable_note, format_verified_note, format_weak_note, parse_attestation_json,
    parse_evaluation_json, validate_attest_caller_context, validate_attestation,
    validate_weak_criteria, AttestCloseInput, AttestationInput, AttestedCriterion,
    AttestedCriterionInput, BlockedCriterion, CloseOutcome, CloseResult, CriteriaSet,
    CriterionEvaluation, CriterionSkeleton, CriterionStatus, EvaluateCloseInput, EvaluationInput,
    EvaluationOutcome, EvaluationRecord, EvaluationSkeleton, EvidencePointers, FailedCriterion,
    OperatorCloseInput, PassedCriterion, PendingAttestation, TaskEvaluationEntry,
    TaskVerificationState, ValidatedEvaluation, WeakCriteriaCloseInput, WeakCriteriaInput,
    DERIVED_GOAL_CRITERION, EVENT_TASK_CLOSED, EVENT_VERIFY_FAILED, EVENT_VERIFY_UNVERIFIABLE,
    EVENT_VERIFY_WEAK, MAX_CLOSE_INPUT_BYTES, QM_WORKER_TASK_ENV, VALID_VERDICT_KINDS,
    VERDICT_KIND_ATTESTED, VERDICT_KIND_LEGACY_IMPORT, VERDICT_KIND_OPERATOR,
    VERDICT_KIND_VERIFIED, VERIFY_NOTE_PREFIX,
};
pub use config::{
    agent_name_for_task, branch_for_task, is_branch_for_task, sanitize_slug,
    sanitize_worktree_branch, set_model_arg, short_title, validate_agent_kind, AgentSection,
    ConfigCheck, ProfileEntry, ProfileGroup, QmConfig, StoreSection, WorktreesSection,
    DEFAULT_BASE_BRANCH, DEFAULT_WORKER_AGENT,
};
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
pub use prime::{
    format_dispatch_note, sort_prime_dependencies, ActiveDispatch, DispatchMode, DispatchRecord,
    PrimeData, PrimeDependency, RecordDispatchInput, TaskRelationSummary, VerifyPrimeData,
    WorkerIdentity, DEFAULT_PRIME_CHILDREN_LIMIT, DEFAULT_PRIME_NOTES_LIMIT, DISPATCH_NOTE_PREFIX,
    EVENT_TASK_DISPATCHED,
};
pub use time::{
    format_system_time_rfc3339, parse_duration_seconds, parse_rfc3339_utc,
    parse_timestamp_or_duration, truncate_to_micros,
};
