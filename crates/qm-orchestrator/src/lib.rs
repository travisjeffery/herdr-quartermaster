//! Shared control-plane orchestration crate (`qm-orchestrator`).
//!
//! Unifies the Herdr dispatch saga (`DispatchService`) and atomic inbox-dirty
//! sentinel helpers across `qm-cli` (`dispatch`, `review start`) and
//! `qm-schedule-runner` so work dispatches, scheduled runs, and independent
//! reviews share one launch pipeline with identical failure recording,
//! `agy` trust seeding, hook-delivery clearing, and Herdr pane metadata updates.

pub mod dispatch;
pub mod gates;
pub mod inbox_dirty;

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
