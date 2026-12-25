//! Postgres access over the clean-slate Rust-owned `qm` schema (v1+),
//! including embedded migrations, read-only [`Store`], write-capable
//! [`WriteStore`], and the one-time read-only legacy Go (`qm_core`) importer.
//!
//! tokio-postgres + deadpool-postgres rather than sqlx: sqlx's
//! compile-time-checked queries need a live database (or a prepared
//! offline cache) at build time, which fights this repo's
//! build-from-anywhere release flow. The store-behaviour and import
//! integration tests carry the safety instead.

pub mod cleanup;
pub mod close;
pub mod config;
pub mod dispatch;
pub mod error;
pub mod import;
pub mod messages;
pub mod migrate;
pub mod projections;
pub mod review;
pub mod schedules;
pub mod store;
pub mod write;

pub use cleanup::CleanupSweepLock;
pub use config::{
    check_config, default_config_path, default_schedules_dir, default_state_dir, expand_home,
    load_config, load_config_from_path, resolve_repo_path, resolve_role_instructions,
    resolve_worktree_root, HERDR_CONFIG_PATH_ENV, QM_CONFIG_ENV, QM_SCHEDULES_DIR_ENV,
    QM_STATE_DIR_ENV, QM_WORKTREES_DIR_ENV,
};
pub use dispatch::{DispatchClaimResult, DispatchFailureSummary, DispatchPreflight};
pub use error::{AlreadyClaimedInfo, ConfigError, LeaseHeldInfo, StoreError};
pub use import::import_from_legacy;
pub use migrate::{run_migrations, validate_schema_status, EmbeddedMigration, MIGRATIONS};
pub use qm_core::{
    advisory_lock_id, agent_name_for_task, branch_for_task, build_evaluation_skeleton,
    build_pane_metadata, canonical_sha256, classify_worker_pane_status, clean_labels,
    clean_posix_path, criteria_digest, detect_foreign_task_id, enumerate_criteria,
    evaluate_cleanup_worker_teardown, evaluate_criteria, evaluation_context_digest,
    extract_evidence_pointers, extract_model_from_argv, file_claim_lease_fields,
    file_claim_resource, format_attested_note, format_broadcast_note, format_cleanup_note,
    format_dispatch_attach_note, format_dispatch_failed_note, format_dispatch_note,
    format_doorbell_pointer, format_failed_note, format_grace_duration, format_pane_state_label,
    format_review_question_note, format_review_request_note, format_review_verdict_note,
    format_round_progress, format_stuck_active_note, format_system_time_rfc3339,
    format_unverifiable_note, format_verified_note, format_weak_note, generate_task_id,
    has_current_round_ready_for_verification_note, is_branch_for_task,
    is_hook_steerable_agent_kind, is_idle_or_done_worker_status, is_live_worker_status,
    is_valid_dep_type, is_valid_head_sha, is_valid_herdr_token_key, is_valid_idempotency_key,
    is_valid_lease_id, is_valid_lease_resource, is_valid_message_id, is_valid_message_kind,
    is_valid_schedule_name, is_valid_task_kind, is_valid_task_status, is_valid_verdict_id,
    is_verify_agent_name_for_task, mint_protocol_id, normalize_file_claim_path,
    parse_attestation_json, parse_cleanup_idle_grace, parse_duration_seconds,
    parse_evaluation_json, parse_rfc3339_utc, parse_task_id_from_agent_name,
    parse_timestamp_or_duration, project_effective_state, render_hook_noop, render_hook_output,
    render_steer_context, require_head_sha, require_message_id, require_task_id, review_round_key,
    reviewer_agent_name_for_task, sanitize_metadata_text, sanitize_slug, sanitize_worktree_branch,
    set_model_arg, sha256_hex, short_id_with_rng, short_title, sort_prime_dependencies,
    split_schedule_acceptance, summarize_pending_cleanup_reason, transition_task,
    truncate_to_micros, valid_task_id, validate_agent_kind, validate_attest_caller_context,
    validate_attestation, validate_claim_ttl, validate_distinct_reviewer_actor,
    validate_lease_purpose, validate_lease_ttl, validate_message_text, validate_weak_criteria,
    validate_within_bounds, validate_writable_status, ActiveDispatch, ActiveFileClaim,
    AgentSection, AnswerMessageInput, AskQuestionInput, AttachDispatchResult, AttachFenceState,
    AttachFenceStatus, AttestCloseInput, AttestationInput, AttestedCriterion,
    AttestedCriterionInput, AwaitingAttestationTask, BlockedCriterion, BranchCleanupAction,
    BranchCleanupOutcome, BranchOutcomeFingerprint, BroadcastInput, CatchupData, ClaimState,
    ClaimTaskInput, CleanupEventSummary, CleanupOutcomeFingerprint, CleanupOverallOutcome,
    CleanupSection, CleanupSweepReport, CleanupTrigger, CloseOutcome, CloseResult, CloseVerdict,
    ClosedDispatchedTask, ConfigCheck, ConfiguredSchedule, CreateTaskInput, CriteriaSet,
    CriterionEvaluation, CriterionSkeleton, CriterionStatus, DecisionState, DepType,
    DispatchFailureRecord, DispatchMode, DispatchRecord, DispatchRetrySummary, DomainError,
    DomainEvent, DoorbellOutcome, EscalationReason, EvaluateCloseInput, EvaluationInput,
    EvaluationOutcome, EvaluationRecord, EvaluationSkeleton, Event, EvidencePointers,
    FailedCriterion, FileClaimInput, FileClaimResult, HandoffInput, HerdrAgentState,
    HerdrCleanupAction, HerdrCleanupOutcome, HerdrOutcomeFingerprint, HoldState, HookClient,
    HookEvent, HookRenderOutput, ImportReport, InboxDirtyLevel, InterfaceProposalInput, Lease,
    LeaseAcquireInput, LeaseOutcome, LeaseReleaseInput, LeaseRenewInput, LeaseResult, LeaseState,
    Message, MessageKind, MessagePayload, MessageState, NeedsYouTask, OpenDecision,
    OperatorCloseInput, PaneMetadata, PaneMetadataInput, ParsedAgentTaskIdentity, PassedCriterion,
    PendingAttestation, PendingCleanupTask, PickupHandoffInput, PrimeData, PrimeDependency,
    PrimeSiblingInbox, ProfileEntry, ProfileGroup, ProjectionMismatch, ProjectionTableCheck,
    ProjectionVerificationReport, QmConfig, QuestionOutcome, RecordCleanupInput,
    RecordDispatchAttachInput, RecordDispatchFailureInput, RecordDispatchInput, RecordedCleanup,
    ReleaseFileClaimInput, RequestReviewInput, RequestReviewOutcome, RequestReviewResult,
    ReviewAskInput, ReviewAskResult, ReviewFinding, ReviewLoop, ReviewLoopState, ReviewLoopStatus,
    ReviewLoopSummary, ReviewRound, ReviewRouteResult, ReviewVerdict, ReviewVerdictInput,
    ReviewVerdictResult, RoleSection, ScheduleConfig, ScheduleEntry, ScheduleRun,
    ScheduledPaneState, SchemaMigration, SchemaStatus, SendTellInput, SetHoldInput,
    SettleMessagesReport, SiblingActivityItem, SteerDrainResult, SteerItem, StoreSection,
    StoreSideEffect, StuckScheduledTask, TableCounts, TaskAggregate, TaskClaim, TaskCleanupReport,
    TaskCommand, TaskDependency, TaskDetail, TaskEvaluationEntry, TaskHold, TaskKind,
    TaskListFilter, TaskNote, TaskRelationSummary, TaskStatus, TaskSummary, TaskTransition,
    TaskVerificationState, TransitionError, UnclaimTaskInput, ValidatedEvaluation, VerdictKind,
    VerifyPrimeData, VersionedEnvelope, WeakCriteriaCloseInput, WeakCriteriaInput, WorkerIdentity,
    WorkerTeardownDecision, WorktreeCleanupAction, WorktreeCleanupOutcome,
    WorktreeOutcomeFingerprint, WorktreePreserveReason, WorktreesSection,
    BROADCAST_DEFAULT_TTL_SECS, BROADCAST_MAX_TTL_SECS, BROADCAST_MIN_TTL_SECS,
    BROADCAST_NOTE_PREFIX, CLAIM_TTL_MAX_SECS, CLAIM_TTL_MIN_SECS, CLEANUP_NOTE_PREFIX,
    CURRENT_SCHEMA_VERSION, DEFAULT_BASE_BRANCH, DEFAULT_CLEANUP_IDLE_GRACE_SECS,
    DEFAULT_PRIME_CHILDREN_LIMIT, DEFAULT_PRIME_NOTES_LIMIT, DEFAULT_PRIME_SIBLING_LIMIT,
    DEFAULT_REVIEWER_ROLE, DEFAULT_TASK_ISSUE_TYPE, DEFAULT_TASK_PRIORITY, DEFAULT_WORKER_AGENT,
    DEP_BLOCKS, DEP_DISCOVERED_FROM, DEP_RELATED, DERIVED_GOAL_CRITERION,
    DISPATCH_FAILED_NOTE_PREFIX, DISPATCH_NOTE_PREFIX, ENVELOPE_VERSION,
    ESCALATION_AWAITING_ATTESTATION, EVENT_MESSAGE_ACKNOWLEDGED, EVENT_MESSAGE_ANSWERED,
    EVENT_MESSAGE_DEFAULTED, EVENT_MESSAGE_EXPIRED, EVENT_MESSAGE_HOOK_DELIVERED,
    EVENT_MESSAGE_PICKED_UP, EVENT_MESSAGE_SENT, EVENT_MESSAGE_WITHDRAWN, EVENT_REVIEW_ESCALATED,
    EVENT_REVIEW_REQUESTED, EVENT_REVIEW_VERDICT, EVENT_SCHEDULE_STUCK,
    EVENT_SCHEDULE_STUCK_CLEARED, EVENT_TASK_CLEANUP, EVENT_TASK_CLOSED, EVENT_TASK_DISPATCHED,
    EVENT_TASK_DISPATCH_ATTACHED, EVENT_TASK_DISPATCH_FAILED, EVENT_VERIFY_FAILED,
    EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK, EXTERNAL_DEP_PREFIX, FILE_CLAIM_DEFAULT_TTL_SECS,
    FILE_CLAIM_MAX_PATH_CHARS, HANDOFF_DEFAULT_WITHIN_SECS, HANDOFF_MAX_WITHIN_SECS,
    HERDR_METADATA_SOURCE, INBOX_DIRTY_DIR_NAME, INBOX_DIRTY_NORMAL, INBOX_DIRTY_URGENT,
    LEASE_END_RELEASED, LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED,
    LEASE_STATE_HELD, LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS,
    LEASE_TTL_MIN_SECS, MAX_CLOSE_INPUT_BYTES, MESSAGE_MAX_ANSWER_CHARS, MESSAGE_MAX_BODY_CHARS,
    MESSAGE_MAX_DEFAULT_CHARS, MSG_KIND_BROADCAST, MSG_KIND_FILE_CLAIM, MSG_KIND_HANDOFF,
    MSG_KIND_INTERFACE_PROPOSAL, MSG_KIND_QUESTION, MSG_KIND_REVIEW_QUESTION, MSG_KIND_TELL,
    MSG_META_ANSWER_HOOK_DELIVERED_BY_TASK, MSG_META_ANSWER_URGENT,
    MSG_META_HOOK_DELIVERED_BY_TASK, MSG_META_URGENT, MSG_STATE_ACKNOWLEDGED, MSG_STATE_ANSWERED,
    MSG_STATE_DEFAULTED, MSG_STATE_EXPIRED, MSG_STATE_GRANTED, MSG_STATE_OPEN, MSG_STATE_PICKED_UP,
    MSG_STATE_WITHDRAWN, PANE_METADATA_DISPLAY_AGENT_MAX_CHARS, PANE_METADATA_MAX_TOKENS,
    PANE_METADATA_TITLE_MAX_CHARS, PANE_METADATA_TOKEN_REPO_MAX_CHARS,
    PANE_METADATA_TOKEN_STATE_MAX_CHARS, PANE_METADATA_TOKEN_TITLE_MAX_CHARS, QM_WORKER_TASK_ENV,
    QUESTION_DEFAULT_WITHIN_SECS, QUESTION_MAX_WITHIN_SECS, QUESTION_MIN_WITHIN_SECS,
    READY_FOR_VERIFICATION_PREFIX, REVIEW_ESCALATED_NOTE_PREFIX, REVIEW_QUESTION_DEFAULT_ACTION,
    REVIEW_QUESTION_DEFAULT_WITHIN_SECS, REVIEW_QUESTION_MAX_WITHIN_SECS,
    REVIEW_QUESTION_NOTE_PREFIX, REVIEW_REQUEST_NOTE_PREFIX, REVIEW_STATE_CAN_MERGE,
    REVIEW_STATE_CHANGES_REQUESTED, REVIEW_STATE_ESCALATED, REVIEW_STATE_PENDING,
    REVIEW_VERDICT_CANNOT_MERGE, REVIEW_VERDICT_CAN_MERGE, REVIEW_VERDICT_NOTE_PREFIX,
    ROUTE_RESULT_ATTESTED_CLOSED, ROUTE_RESULT_AWAITING_ATTESTATION,
    ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_ESCALATED_MAX_ROUNDS,
    ROUTE_RESULT_OPERATOR_CLOSED, ROUTE_RESULT_STANDING_FAILURE, ROUTE_RESULT_VERIFIED_CLOSED,
    ROUTE_RESULT_WEAK_CRITERIA, STEER_MAX_ITEM_BODY_CHARS, STEER_MAX_TOTAL_CHARS,
    STUCK_ACTIVE_NOTE_PREFIX, TASK_ID_ATTEMPTS, TASK_ID_PREFIX, TASK_KIND_COUNCIL_HELPER,
    TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER, TASK_SHORT_ID_LEN, TOKEN_QM_MODE, TOKEN_QM_REPO,
    TOKEN_QM_STATE, TOKEN_QM_STATUS, TOKEN_QM_TASK, TOKEN_QM_TITLE, VALID_DEP_TYPES,
    VALID_MSG_KINDS, VALID_TASK_KINDS, VALID_TASK_STATUSES, VALID_VERDICT_KINDS,
    VERDICT_KIND_ATTESTED, VERDICT_KIND_LEGACY_IMPORT, VERDICT_KIND_OPERATOR,
    VERDICT_KIND_VERIFIED, VERIFY_NOTE_PREFIX,
};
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
pub use write::{lease_acquire_request_digest, WriteStore};
