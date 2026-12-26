//! Core assistant runtime engine for Quartermaster Desk (Sprint 1).
//!
//! Provides:
//! - [`AssistantRunner`] trait with [`AgyStreamRunner`] (default) and [`PiRpcRunner`]
//! - [`ContextAssembler`] (cache-stable Tier 0 static prefix + bounded Tier 1 carry,
//!   `[quartermaster.desk-settled]`, `[quartermaster.desk-lanes]`, and `TaskDag` summary)
//! - [`TurnCoordinator`] (non-blocking idempotent turn loop with main lane,
//!   bounded parallel lanes, steering vs FIFO queue, model-free fast-path router,
//!   disposable between-turn rotation, and crash recovery to `Uncertain` with zero
//!   auto-resend).

pub mod context;
pub mod runner;
pub mod runner_agy;
pub mod runner_pi;
pub mod turn_loop;

pub use context::{AssembledContext, ContextAssembler, ContextInputs, SettledDecisionSummary};
pub use runner::{
    read_proc_start_time_ticks, redact_secrets, AssistantRunner, RunnerError, RunnerEvent,
    RunnerSessionInfo, RunnerStateSnapshot, RunnerToolRecord, RunnerTurnOutcome, RunnerTurnRequest,
};
pub use runner_agy::{AgyRunnerConfig, AgyStreamRunner};
pub use runner_pi::{PiRpcRunner, PiRunnerConfig};
pub use turn_loop::{
    AdmitMessageRequest, AdmitMessageResult, AssistantError, DeskStatus, TurnCoordinator,
};
