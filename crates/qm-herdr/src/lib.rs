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
pub mod worktree;

pub use client::{HerdrSocketClient, DEFAULT_AGENT_START_TIMEOUT_MS, DEFAULT_RPC_TIMEOUT};
pub use error::HerdrError;
pub use protocol::{
    resolve_socket_path, AgentInfo, OpenedTab, OpenedWorkspace, PaneInfo, StartedAgent, TabInfo,
    WorkspaceInfo, WorkspaceWorktreeInfo, WorktreeInfo, HERDR_SESSION_ENV, HERDR_SOCKET_PATH_ENV,
    RPC_CLIENT_ID,
};
pub use runner::{
    BoxFuture, HerdrBackend, OpenPaneRequest, OpenedPane, RunningAgent, SocketHerdrBackend,
    StartAgentRequest,
};
pub use worktree::{
    list_git_worktrees, parse_worktree_porcelain, prepare_task_worktree, worktree_target_path,
    GitWorktree, WorktreePrep,
};
