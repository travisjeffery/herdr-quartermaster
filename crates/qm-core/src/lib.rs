//! Pure zero-I/O Quartermaster domain crate: task lifecycle types, fenced
//! claims, unified holds, relational leases, close verdicts, versioned
//! canonical envelopes, IDs, time helpers, and config parsing.
//!
//! No Postgres, tokio, or filesystem I/O lives here; `qm-store` and
//! `qm-herdr` are the I/O edges that depend on `qm-core`.

pub mod assistant;
pub mod candidates;
pub mod cleanup;
pub mod close;
pub mod config;
pub mod dag;
pub mod decisions;
pub mod drafts;
pub mod envelope;
pub mod error;
pub mod failure;
pub mod ids;
pub mod memory;
pub mod messages;
pub mod models;
pub mod pane_metadata;
pub mod prime;
pub mod redact;
pub mod review;
pub mod runtime;
pub mod schedules;
pub mod session;
pub mod state;
pub mod submit;
pub mod telemetry;
pub mod time;
pub mod trace;
pub mod watches;

pub use assistant::{
    admit_input, compute_input_payload_sha256, is_valid_input_id, is_valid_stream_id,
    is_valid_thread_id, is_valid_turn_id, transition_input, transition_thread,
    transition_turn_lane, truncate_head_tail, AdmitInputCommand, AssistantConfig, CarryExchange,
    CarryRing, DeskInput, DeskInputAggregate, DeskStreamEvent, DeskThread, DeskTurn,
    FastPathCommand, InputCommand, InputMode, InputSource, InputState, InputTransition,
    ParallelFoldback, ReconcileAction, ReplyToRef, RunnerKind, RunnerProcessFence, StreamCursor,
    StreamEventKind, ThreadAggregate, ThreadCommand, ThreadTransition, TurnLaneAggregate,
    TurnLaneCommand, TurnLaneState, TurnLaneTransition, TurnState,
    DEFAULT_ASSISTANT_CONTEXT_BUDGET_CHARS, DEFAULT_ASSISTANT_MODEL, DEFAULT_DESK_BIND,
    DEFAULT_PARALLEL_LANES, DEFAULT_ROTATE_THRESHOLD_TOKENS, DEFAULT_STREAM_CATCHUP_LIMIT,
    DEFAULT_TAILSCALED_SOCKET, MAX_CARRY_EXCHANGE_BYTES, MAX_CARRY_FOLDBACKS,
    MAX_CARRY_OPERATOR_EXCHANGES, MAX_CLIENT_ID_BYTES, MAX_INPUT_ATTACHMENTS, MAX_INPUT_ID_BYTES,
    MAX_INPUT_TEXT_BYTES, MAX_PARALLEL_LANES,
};
pub use candidates::{
    candidate_agent_name, candidate_branch_name, comparative_reviewer_agent_name,
    is_valid_candidate_id, is_valid_candidate_run_id, resolve_candidate_slots,
    validate_candidate_count, CandidateCleanupItem, CandidateEntry, CandidateRun,
    CandidateRunState, CandidateSlotSpec, CandidateState, CreateCandidateRunInput,
    RecordCandidateGateInput, RecordCandidateInput, SelectCandidateWinnerInput,
    EVENT_CANDIDATE_CLEANED, EVENT_CANDIDATE_DISPATCHED, EVENT_CANDIDATE_GATED,
    EVENT_CANDIDATE_REVIEW_STARTED, EVENT_CANDIDATE_RUN_FAILED, EVENT_CANDIDATE_RUN_STARTED,
    EVENT_CANDIDATE_SELECTED, MAX_CANDIDATES, MIN_CANDIDATES, QM_CANDIDATE_ID_ENV,
    QM_CANDIDATE_INDEX_ENV, QM_CANDIDATE_RUN_ENV,
};

pub use cleanup::{
    evaluate_cleanup_worker_teardown, format_cleanup_note, format_grace_duration,
    is_idle_or_done_worker_status, is_live_worker_status, summarize_pending_cleanup_reason,
    BranchCleanupAction, BranchCleanupOutcome, BranchOutcomeFingerprint, CleanupEventSummary,
    CleanupOutcomeFingerprint, CleanupOverallOutcome, CleanupSweepReport, CleanupTrigger,
    ClosedDispatchedTask, HerdrCleanupAction, HerdrCleanupOutcome, HerdrOutcomeFingerprint,
    PendingCleanupTask, RecordCleanupInput, RecordedCleanup, TaskCleanupReport,
    WorkerTeardownDecision, WorktreeCleanupAction, WorktreeCleanupOutcome,
    WorktreeOutcomeFingerprint, WorktreePreserveReason, CLEANUP_NOTE_PREFIX,
    DEFAULT_CLEANUP_IDLE_GRACE_SECS, EVENT_TASK_CLEANUP,
};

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
    agent_name_for_task, branch_for_task, detect_foreign_task_id, extract_model_from_argv,
    is_branch_for_task, is_verify_agent_name_for_task, parse_cleanup_idle_grace,
    reviewer_agent_name_for_task, sanitize_slug, sanitize_worktree_branch, set_model_arg,
    short_title, split_schedule_acceptance, validate_agent_kind, AgentSection, AssistantSection,
    CleanupSection, ConfigCheck, DeskAuthSection, DeskSection, LoopGuardSection, ProfileEntry,
    ProfileGroup, QmConfig, ReviewGateCommand, ReviewGateSection, RoleSection, ScheduleConfig,
    StoreSection, WorktreesSection, DEFAULT_BASE_BRANCH, DEFAULT_WORKER_AGENT,
};
pub use dag::{DagAnomalies, DagBlockEdge, DagTaskNode, RankedReadyTask, TaskDag, UnblockCascade};
pub use decisions::{
    require_decision_id, validate_decision_text, AnswerDecisionInput, Decision,
    WithdrawDecisionInput, DECISION_MAX_ACTOR_CHARS, DECISION_MAX_ANSWER_CHARS,
    DECISION_MAX_VIA_CHARS, EVENT_DECISION_ANSWERED, EVENT_DECISION_WITHDRAWN,
};
pub use drafts::{
    compute_draft_payload_sha256, create_draft_aggregate, draft_lease_resource,
    draft_send_idempotency_key, is_explicit_high_risk_action, is_valid_draft_id, require_draft_id,
    transition_draft, CreateDraftCommand, DraftAction, DraftAggregate, DraftCommand,
    DraftConnector, DraftReconcileOutcome, DraftState, DraftTransition, PasskeyPolicy,
    PasskeyPolicyConfig, PolicyClass, PolicyDecision, PolicyEngine, ToolCallSpec,
    DEFAULT_DRAFT_EXPIRY_SECS, DEFAULT_PASSKEY_HIGH_RISK_THRESHOLD, DRAFT_SEND_IDEM_FAMILY,
    EVENT_DRAFT_APPROVED, EVENT_DRAFT_CANCELED, EVENT_DRAFT_EDITED, EVENT_DRAFT_EXPIRED,
    EVENT_DRAFT_FAILED, EVENT_DRAFT_PENDING_REVIEW, EVENT_DRAFT_RECONCILED, EVENT_DRAFT_REJECTED,
    EVENT_DRAFT_SENDING, EVENT_DRAFT_SEND_UNCERTAIN, EVENT_DRAFT_SENT,
    MAX_DRAFT_ERROR_DETAIL_BYTES, MAX_DRAFT_RATIONALE_BYTES, MAX_DRAFT_TARGET_SUMMARY_BYTES,
};
pub use envelope::{canonical_sha256, sha256_hex, VersionedEnvelope, ENVELOPE_VERSION};
pub use error::DomainError;
pub use failure::{FailureClass, RemediationAction, RemediationPolicy};
pub use ids::{
    advisory_lock_id, clean_labels, clean_posix_path, file_claim_resource, generate_task_id,
    is_valid_decision_id, is_valid_head_sha, is_valid_idempotency_key, is_valid_lease_id,
    is_valid_lease_resource, is_valid_message_id, is_valid_schedule_name, is_valid_verdict_id,
    mint_protocol_id, require_task_id, short_id_with_rng, valid_task_id, EXTERNAL_DEP_PREFIX,
    TASK_ID_ATTEMPTS, TASK_ID_PREFIX, TASK_SHORT_ID_LEN,
};
pub use memory::{
    compute_hybrid_memory_score, expand_two_hop_graph, extract_seed_entities,
    is_valid_memory_node_id, is_valid_memory_proposal_id, is_valid_skill_name,
    normalize_memory_tags, parse_skill_frontmatter, require_memory_node_id,
    require_memory_proposal_id, transition_memory_proposal, trigram_similarity,
    validate_canonical_key, validate_edge_weight, validate_memory_body, validate_memory_confidence,
    validate_memory_summary, MemoryEdge, MemoryEdgeRelation, MemoryEdgeSpec, MemoryNode,
    MemoryNodeDetail, MemoryNodeKind, MemoryNodeStatus, MemoryProposal, MemoryProposalAggregate,
    MemoryProposalCommand, MemoryProposalState, MemoryProposalTransition, MemorySearchHit,
    MemorySearchResult, SkillDocument, SkillSummary, DEFAULT_MEMORY_SEARCH_LIMIT,
    DEFAULT_TIER2_BUDGET_CHARS, EVENT_MEMORY_EDGE_ADDED, EVENT_MEMORY_NODE_CREATED,
    EVENT_MEMORY_NODE_PINNED, EVENT_MEMORY_NODE_SUPERSEDED, EVENT_MEMORY_PROPOSAL_APPROVED,
    EVENT_MEMORY_PROPOSAL_CREATED, EVENT_MEMORY_PROPOSAL_DISMISSED, EVENT_SKILL_LOADED,
    MAX_MEMORY_BODY_BYTES, MAX_MEMORY_CANONICAL_KEY_BYTES, MAX_MEMORY_SEARCH_HOPS,
    MAX_MEMORY_SUMMARY_BYTES, MAX_MEMORY_TAGS, MAX_SKILL_BODY_BYTES, MAX_SKILL_CATALOG_DESC_CHARS,
    MAX_TIER2_FULL_BODY_HITS,
};
pub use messages::{
    file_claim_lease_fields, format_broadcast_note, format_doorbell_pointer,
    is_hook_steerable_agent_kind, is_valid_message_kind, normalize_file_claim_path,
    project_effective_state, render_hook_noop, render_hook_output, render_hook_output_with_warning,
    render_steer_context, require_message_id, validate_message_text, validate_within_bounds,
    ActiveFileClaim, AnswerMessageInput, AskQuestionInput, BroadcastInput, DoorbellOutcome,
    FileClaimInput, FileClaimResult, HandoffCheckpoint, HandoffInput, HandoffResumeStatus,
    HookClient, HookEvent, HookRenderOutput, InboxDirtyLevel, InterfaceProposalInput, Message,
    PickupHandoffInput, PrimeSiblingInbox, ReleaseFileClaimInput, SendTellInput,
    SettleMessagesReport, SiblingActivityItem, SteerDrainResult, SteerItem,
    BROADCAST_DEFAULT_TTL_SECS, BROADCAST_MAX_TTL_SECS, BROADCAST_MIN_TTL_SECS,
    BROADCAST_NOTE_PREFIX, DEFAULT_PRIME_SIBLING_LIMIT, EVENT_MESSAGE_ACKNOWLEDGED,
    EVENT_MESSAGE_ANSWERED, EVENT_MESSAGE_DEFAULTED, EVENT_MESSAGE_EXPIRED,
    EVENT_MESSAGE_HOOK_DELIVERED, EVENT_MESSAGE_PICKED_UP, EVENT_MESSAGE_SENT,
    EVENT_MESSAGE_WITHDRAWN, FILE_CLAIM_DEFAULT_TTL_SECS, FILE_CLAIM_MAX_PATH_CHARS,
    HANDOFF_DEFAULT_WITHIN_SECS, HANDOFF_MAX_DIFFSTAT_BYTES, HANDOFF_MAX_LIST_ITEMS,
    HANDOFF_MAX_WIP_PATCH_BYTES, HANDOFF_MAX_WITHIN_SECS, INBOX_DIRTY_DIR_NAME, INBOX_DIRTY_NORMAL,
    INBOX_DIRTY_URGENT, MESSAGE_MAX_ANSWER_CHARS, MESSAGE_MAX_BODY_CHARS,
    MESSAGE_MAX_DEFAULT_CHARS, MSG_KIND_BROADCAST, MSG_KIND_FILE_CLAIM, MSG_KIND_HANDOFF,
    MSG_KIND_INTERFACE_PROPOSAL, MSG_KIND_QUESTION, MSG_KIND_REVIEW_QUESTION, MSG_KIND_TELL,
    MSG_META_ANSWER_HOOK_DELIVERED_BY_TASK, MSG_META_ANSWER_URGENT,
    MSG_META_HOOK_DELIVERED_BY_TASK, MSG_META_URGENT, MSG_STATE_ACKNOWLEDGED, MSG_STATE_ANSWERED,
    MSG_STATE_DEFAULTED, MSG_STATE_EXPIRED, MSG_STATE_GRANTED, MSG_STATE_OPEN, MSG_STATE_PICKED_UP,
    MSG_STATE_WITHDRAWN, QUESTION_DEFAULT_WITHIN_SECS, QUESTION_MAX_WITHIN_SECS,
    QUESTION_MIN_WITHIN_SECS, REVIEW_QUESTION_DEFAULT_ACTION, REVIEW_QUESTION_DEFAULT_WITHIN_SECS,
    REVIEW_QUESTION_MAX_WITHIN_SECS, STEER_MAX_ITEM_BODY_CHARS, STEER_MAX_TOTAL_CHARS,
    VALID_MSG_KINDS,
};
pub use models::{
    is_valid_dep_type, is_valid_task_kind, is_valid_task_status, validate_claim_ttl,
    validate_lease_purpose, validate_lease_ttl, validate_writable_status, CatchupData,
    ClaimTaskInput, CloseVerdict, ConfiguredSchedule, CreateTaskInput, Event, ImportReport, Lease,
    LeaseAcquireInput, LeaseReleaseInput, LeaseRenewInput, LeaseResult, NeedsYouTask, OpenDecision,
    ProjectionMismatch, ProjectionTableCheck, ProjectionVerificationReport, ScheduleEntry,
    ScheduleRun, SchemaMigration, SchemaStatus, SetHoldInput, TableCounts, TaskClaim,
    TaskDependency, TaskDetail, TaskHold, TaskListFilter, TaskNote, TaskSummary, UnclaimTaskInput,
    CLAIM_TTL_MAX_SECS, CLAIM_TTL_MIN_SECS, CURRENT_SCHEMA_VERSION, DEFAULT_TASK_ISSUE_TYPE,
    DEFAULT_TASK_PRIORITY, DEP_BLOCKS, DEP_DISCOVERED_FROM, DEP_RELATED, LEASE_END_RELEASED,
    LEASE_END_TTL, LEASE_PURPOSE_MAX_CHARS, LEASE_STATE_EXPIRED, LEASE_STATE_HELD,
    LEASE_STATE_RELEASED, LEASE_TTL_DEFAULT_SECS, LEASE_TTL_MAX_SECS, LEASE_TTL_MIN_SECS,
    TASK_KIND_COUNCIL_HELPER, TASK_KIND_DEFAULT, TASK_KIND_REVIEW_HELPER, VALID_DEP_TYPES,
    VALID_TASK_KINDS, VALID_TASK_STATUSES,
};
pub use pane_metadata::{
    build_pane_metadata, format_pane_state_label, is_valid_herdr_token_key,
    parse_task_id_from_agent_name, sanitize_metadata_text, PaneMetadata, PaneMetadataInput,
    ParsedAgentTaskIdentity, HERDR_METADATA_SOURCE, PANE_METADATA_DISPLAY_AGENT_MAX_CHARS,
    PANE_METADATA_MAX_TOKENS, PANE_METADATA_TITLE_MAX_CHARS, PANE_METADATA_TOKEN_REPO_MAX_CHARS,
    PANE_METADATA_TOKEN_STATE_MAX_CHARS, PANE_METADATA_TOKEN_TITLE_MAX_CHARS, TOKEN_QM_MODE,
    TOKEN_QM_REPO, TOKEN_QM_STATE, TOKEN_QM_STATUS, TOKEN_QM_TASK, TOKEN_QM_TITLE,
};
pub use prime::{
    format_dispatch_attach_note, format_dispatch_failed_note, format_dispatch_note,
    is_legacy_operational_note, sort_prime_dependencies, ActiveDispatch, AttachDispatchResult,
    AttachFenceState, AttachFenceStatus, DispatchFailureRecord, DispatchFailureSummary,
    DispatchMode, DispatchRecord, DispatchRetrySummary, GitWorktreeState, PrimeData,
    PrimeDependency, RecordDispatchAttachInput, RecordDispatchFailureInput, RecordDispatchInput,
    TaskRelationSummary, VerifyPrimeData, WorkerIdentity, DEFAULT_PRIME_BUDGET_CHARS,
    DEFAULT_PRIME_CHILDREN_LIMIT, DEFAULT_PRIME_NOTES_LIMIT, DISPATCH_FAILED_NOTE_PREFIX,
    DISPATCH_NOTE_PREFIX, EVENT_TASK_DISPATCHED, EVENT_TASK_DISPATCH_ATTACHED,
    EVENT_TASK_DISPATCH_FAILED, PRIME_NOTE_SOFT_CAP_CHARS,
};
pub use redact::{
    is_sensitive_json_key, redact_json_secrets, redact_secrets, redact_trace_attributes,
};
pub use review::{
    format_review_question_note, format_review_request_note, format_review_verdict_note,
    format_round_progress, require_head_sha, review_round_key, validate_distinct_reviewer_actor,
    AwaitingAttestationTask, RequestReviewInput, RequestReviewOutcome, RequestReviewResult,
    ReviewAskInput, ReviewAskResult, ReviewFinding, ReviewLoop, ReviewLoopSummary, ReviewRound,
    ReviewVerdictInput, ReviewVerdictNote, ReviewVerdictResult, DEFAULT_REVIEWER_ROLE,
    DEFAULT_REVIEW_MAX_ROUNDS, ESCALATION_AWAITING_ATTESTATION, EVENT_REVIEW_ESCALATED,
    EVENT_REVIEW_REQUESTED, EVENT_REVIEW_VERDICT, REVIEW_ESCALATED_NOTE_PREFIX,
    REVIEW_QUESTION_NOTE_PREFIX, REVIEW_REQUEST_NOTE_PREFIX, REVIEW_STATE_CAN_MERGE,
    REVIEW_STATE_CHANGES_REQUESTED, REVIEW_STATE_ESCALATED, REVIEW_STATE_PENDING,
    REVIEW_VERDICT_CANNOT_MERGE, REVIEW_VERDICT_CAN_MERGE, REVIEW_VERDICT_NOTE_PREFIX,
    ROUTE_RESULT_ATTESTED_CLOSED, ROUTE_RESULT_AWAITING_ATTESTATION,
    ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_ESCALATED_MAX_ROUNDS, ROUTE_RESULT_GATE_FAILED,
    ROUTE_RESULT_STANDING_FAILURE, ROUTE_RESULT_VERIFIED_CLOSED, ROUTE_RESULT_WEAK_CRITERIA,
};
pub use runtime::{Clock, IdSource, RandomIdSource, SystemClock};
pub use schedules::{
    classify_worker_pane_status, format_stuck_active_note,
    has_current_round_ready_for_verification_note, ScheduledPaneState, StuckScheduledTask,
    EVENT_SCHEDULE_STUCK, EVENT_SCHEDULE_STUCK_CLEARED, READY_FOR_VERIFICATION_PREFIX,
    STUCK_ACTIVE_NOTE_PREFIX,
};
pub use session::{
    authorize_attest_with_session, authorize_operator_close_with_session,
    authorize_review_action_with_session, authorize_submit_with_session, hash_session_token,
    is_valid_session_token_format, mint_session_token, mint_session_token_with_rng,
    DispatchSession, SessionRole, QM_SESSION_TOKEN_ENV, SESSION_TOKEN_BYTES, SESSION_TOKEN_PREFIX,
};
pub use state::{
    transition_task, ClaimState, DecisionState, DepType, DomainEvent, EscalationReason,
    HerdrAgentState, HoldState, LeaseOutcome, LeaseState, MessageKind, MessagePayload,
    MessageState, QuestionOutcome, ReviewLoopState, ReviewLoopStatus, ReviewRouteResult,
    ReviewVerdict, StoreSideEffect, TaskAggregate, TaskCommand, TaskKind, TaskStatus,
    TaskTransition, TransitionError, VerdictKind, ROUTE_RESULT_OPERATOR_CLOSED,
};
pub use submit::{
    compute_evidence_receipt_sha256, extract_artifact_id_ref, has_current_round_submission,
    is_valid_artifact_id, is_valid_submission_id, truncate_snippet,
    validate_criterion_artifact_bindings, verify_evidence_artifact_receipt, BoundEvidenceArtifact,
    EvidenceArtifact, EvidenceArtifactKind, GateSuiteReport, RecordEvidenceArtifactInput,
    SubmitTaskInput, TaskSubmission, EVENT_COMMAND_RECEIPT, EVENT_EXTERNAL_DELIVERY,
    EVENT_REVIEW_GATE_FAILED, EVENT_REVIEW_GATE_PASSED, EVENT_TASK_SUBMITTED, EVENT_WATCH_PROBE,
    MAX_ARTIFACT_SNIPPET_BYTES,
};
pub use telemetry::{
    evaluate_hook_telemetry, hash_tool_call, parse_hook_stdin_sample, should_probe_git_progress,
    HookToolSample, LoopGuardConfig, LoopGuardDecision, TaskTelemetryState, TaskThrashAlert,
    ThrashReason, ToolCallFingerprint, DEFAULT_LOOP_GUARD_CONSECUTIVE_FAILURES,
    DEFAULT_LOOP_GUARD_MAX_TOOL_CALLS, DEFAULT_LOOP_GUARD_REPEAT_THRESHOLD,
    DEFAULT_LOOP_GUARD_REPEAT_WINDOW, EVENT_TASK_THRASHING, TELEMETRY_DIR_NAME, TELEMETRY_RING_LEN,
};
pub use time::{
    format_system_time_rfc3339, parse_duration_seconds, parse_rfc3339_utc,
    parse_timestamp_or_duration, truncate_to_micros,
};
pub use trace::{
    build_causal_trace, build_task_trace, deterministic_span_id, deterministic_trace_id,
    evaluate_assistant_replay, evaluate_replay_corpus, evaluate_replay_corpus_with_assistant,
    render_causal_trace_jsonl, render_causal_trace_otel_json, render_trace_jsonl,
    render_trace_otel_json, replay_task_metrics, AgentModelRoi, AssistantReplayInput,
    AssistantReplayMetrics, CausalCorrelationSummary, CausalTrace, CausalTraceInput,
    ReplayEvalReport, RepoEvalSummary, SpanStatus, TaskReplayMetrics, TaskTrace, TaskTraceInput,
    TraceSpan, TraceTaskInfo,
};
pub use watches::{
    arm_watch, coalesce_notification_batch, compute_watch_backoff_secs, detect_notification,
    evaluate_wake_storm, format_ingress_envelopes, is_valid_episode_id, is_valid_push_sub_id,
    is_valid_watch_id, require_episode_id, require_push_sub_id, require_watch_id,
    transition_notification, transition_watch, wrap_external_untrusted, ArmWatchCommand,
    CoalescedNotificationBatch, CronExpr, DetectNotificationCommand, ExternalIngressEnvelope,
    NotificationAggregate, NotificationCategory, NotificationCommand, NotificationEpisode,
    NotificationState, NotificationTransition, NotificationUrgency, PushSubscriptionRecord,
    PushSubscriptionSummary, QuietHoursConfig, WakeStormDecision, WakeWindow, WatchAggregate,
    WatchCommand, WatchEvalOutcome, WatchEvaluationRecord, WatchOnTrigger, WatchProbeKind,
    WatchRecord, WatchState, WatchTransition, DEFAULT_NOTIFY_COOLDOWN_SECS,
    DEFAULT_WATCH_CONCURRENCY, DEFAULT_WATCH_INTERVAL_SECS, DEFAULT_WATCH_PROBE_TIMEOUT_SECS,
    EVENT_NOTIFICATION_CANCELED, EVENT_NOTIFICATION_DETECTED, EVENT_NOTIFICATION_FAILED,
    EVENT_NOTIFICATION_HELD_QUIET, EVENT_NOTIFICATION_SUBMITTED, EVENT_NOTIFICATION_SUPERSEDED,
    EVENT_NOTIFICATION_UNKNOWN, EVENT_WATCH_ARMED, EVENT_WATCH_CANCELED, EVENT_WATCH_ERROR,
    EVENT_WATCH_EXPIRED, EVENT_WATCH_PAUSED, EVENT_WATCH_RESUMED, EVENT_WATCH_SNOOZED,
    EVENT_WATCH_TRIGGERED, EVENT_WATCH_WAKE_STORM_BLOCKED, MAX_CAUSAL_DEPTH,
    MAX_COALESCED_NOTIFY_ITEMS, MAX_NOTIFY_RETRIES, MAX_WAKES_PER_ROOT, MAX_WATCH_BACKOFF_SECS,
    MAX_WATCH_CONCURRENCY, MAX_WATCH_LABEL_BYTES, MAX_WATCH_PROBE_TIMEOUT_SECS,
    MIN_WATCH_INTERVAL_SECS, WAKE_STORM_WINDOW_SECS, WATCH_FAILURE_ALERT_THRESHOLD,
};
