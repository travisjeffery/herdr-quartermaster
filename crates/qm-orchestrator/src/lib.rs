//! Shared control-plane orchestration crate (`qm-orchestrator`).
//!
//! Unifies the Herdr dispatch saga (`DispatchService`) and atomic inbox-dirty
//! sentinel helpers across `qm-cli` (`dispatch`, `review start`) and
//! `qm-schedule-runner` so work dispatches, scheduled runs, and independent
//! reviews share one launch pipeline with identical failure recording,
//! `agy` trust seeding, hook-delivery clearing, and Herdr pane metadata updates.

pub mod candidates;
pub mod dispatch;
pub mod gates;
pub mod inbox_dirty;
pub mod receipts;
pub mod reconcile;
pub mod telemetry;
pub mod trace;

pub use candidates::{
    execute_candidate_evaluate_and_review, execute_candidate_select_and_cleanup,
    execute_multi_candidate_dispatch, execute_multi_candidate_dispatch_with_clock,
    CandidateEvaluateReport, CandidateEvaluateRequest, CandidateGateOutcome, CandidateSelectReport,
    CandidateWorktreePreparer, GitCandidateWorktreePreparer, MultiCandidateDispatchReport,
    MultiCandidateDispatchRequest,
};
pub use dispatch::{
    DispatchLaunchError, DispatchLaunchOutcome, DispatchLaunchRequest, DispatchService,
    DispatchSpec, GitWorktreePreparer, OrchestratorError, PreparedWorkdir, WorkdirSpec,
    WorktreePreparer,
};
pub use gates::{
    run_pre_review_gates, CommandGateRunner, GateCommandOutput, GateRunner, PreReviewGateRequest,
};
pub use inbox_dirty::{
    clear_inbox_dirty, inbox_dirty_file_path, mark_inbox_dirty, mark_inbox_dirty_default,
    read_inbox_dirty_snapshot, sync_inbox_dirty_after_drain, InboxDirtySnapshot,
};
pub use receipts::{
    execute_command_with_receipt, ExecReceiptOutput, ExecReceiptRequest, DEFAULT_EXEC_TIMEOUT,
};
pub use reconcile::{
    compute_next_wakeup, compute_reconcile_plan, observe_snapshot, PaneSyncTarget, ReconcileAction,
    ReconcileActionHandler, ReconcileActionKind, ReconcileActionResult, ReconcileActionStatus,
    ReconcileConfig, ReconcileEngine, ReconcilePassReport, ReconcileSnapshot, ReconcileTrigger,
    WatchConfig, DEFAULT_RECONCILE_ACTION_TIMEOUT, DEFAULT_RECONCILE_CONCURRENCY,
    DEFAULT_WATCH_DEBOUNCE, DEFAULT_WATCH_POLL_INTERVAL, MAX_RECONCILE_CONCURRENCY,
};
pub use telemetry::{
    clear_telemetry_state, load_telemetry_state, probe_git_progress_fingerprint,
    record_hook_tool_telemetry, save_telemetry_state_atomic, telemetry_file_path,
    telemetry_recently_active,
};
pub use trace::{load_enriched_causal_trace, load_enriched_task_trace, run_offline_replay_eval};
