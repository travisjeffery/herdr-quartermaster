//! Herdr socket protocol client and local git worktree management.
//!
//! Dispatching workers into Herdr panes is the only worker shape in the Rust
//! implementation (the pi-rpc transport is dropped). All programmatic Herdr
//! calls go directly over Herdr's protocol-22 Unix socket (line-delimited
//! JSON-RPC), with [`HerdrBackend`] providing a fakeable seam for tests.

pub mod client;
pub mod error;
pub mod protocol;
pub mod runner;
pub mod trust;
pub mod worktree;

pub use client::{
    HerdrPoolStats, HerdrSocketClient, DEFAULT_AGENT_START_TIMEOUT_MS, DEFAULT_RPC_TIMEOUT,
    DEFAULT_SOCKET_POOL_SIZE,
};
pub use error::HerdrError;
pub use protocol::{
    evaluate_agent_readiness, resolve_socket_path, AgentInfo, AgentReadiness, AgentViewStatus,
    OpenedTab, OpenedWorkspace, PaneInfo, PaneProcessEntry, PaneProcessInfo, StartedAgent, TabInfo,
    WorkspaceInfo, WorkspaceWorktreeInfo, WorktreeInfo, HERDR_PANE_ID_ENV, HERDR_SESSION_ENV,
    HERDR_SOCKET_PATH_ENV, RPC_CLIENT_ID,
};
pub use runner::{
    is_transient_readiness_error, parse_env_var_from_proc_environ, start_and_deliver_prompt,
    start_and_deliver_prompt_with_clock, transient_readiness_error_kind,
    transient_readiness_error_kind_for_code, AsyncClock, BoxFuture, HerdrBackend, InspectedPane,
    LaunchDeliveryError, LaunchDeliveryOutcome, LaunchFailureStage, OpenPaneRequest, OpenedPane,
    PaneFenceProbe, ReadinessPolicy, RunningAgent, SocketHerdrBackend, StartAgentRequest,
    TokioClock, DEFAULT_READY_INITIAL_BACKOFF, DEFAULT_READY_MAX_BACKOFF, DEFAULT_READY_TIMEOUT,
    QM_DISPATCH_READY_BACKOFF_MS_ENV, QM_DISPATCH_READY_TIMEOUT_MS_ENV,
    TRANSIENT_RPC_CODE_AGENT_NOT_READY, TRANSIENT_RPC_CODE_AGENT_PANE_BUSY,
};
pub use trust::{
    ensure_agy_trusted_workspace, ensure_agy_trusted_workspace_for_agent, is_agy_agent_kind,
    resolve_agy_settings_path, AgyTrustOutcome, AGY_AGENT_KIND, AGY_SETTINGS_REL_PATH,
    AGY_TRUSTED_WORKSPACES_KEY, QM_AGY_SETTINGS_PATH_ENV,
};
pub use worktree::{
    apply_handoff_checkpoint_to_worktree, apply_handoff_checkpoint_to_worktree_async,
    canonical_or_clean_path, capture_handoff_git_snapshot, capture_handoff_git_snapshot_async,
    delete_merged_branch, delete_merged_branch_async, diffstat_against_base,
    diffstat_against_base_async, git_common_dir, git_common_dir_async, inspect_branch_for_deletion,
    inspect_branch_for_deletion_async, inspect_git_checkout, inspect_git_checkout_async,
    inspect_git_worktree_state, inspect_git_worktree_state_async, inspect_worktree_for_cleanup,
    inspect_worktree_for_cleanup_async, is_candidate_branch_name, is_review_worktree_path,
    list_git_worktrees, list_git_worktrees_async, list_task_review_worktrees,
    parse_worktree_porcelain, prepare_candidate_worktree, prepare_candidate_worktree_async,
    prepare_readonly_review_worktree, prepare_readonly_review_worktree_async,
    prepare_task_worktree, prepare_task_worktree_async, prune_worktrees, prune_worktrees_async,
    remove_clean_merged_worktree, remove_clean_merged_worktree_async,
    remove_eliminated_candidate_worktree, remove_eliminated_candidate_worktree_async,
    remove_readonly_review_worktree, remove_readonly_review_worktree_async,
    review_worktree_target_path, run_git_async, run_git_with_timeout, worktree_target_path,
    BranchDeleteOutcome, BranchMergeStatus, GitCheckoutInfo, GitWorktree, WorktreeDirtySummary,
    WorktreeInspection, WorktreePrep, DEFAULT_GIT_TIMEOUT, REVIEW_WORKTREE_DIR_PREFIX,
};
