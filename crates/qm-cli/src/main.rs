//! Rust Quartermaster CLI (`quartermaster-rs`).
//!
//! Backed by the clean-slate Rust-owned `qm` Postgres schema (v1). Read
//! commands stay on forced read-only sessions ([`Store`]); write commands open
//! an explicit [`WriteStore`].

mod cleanup;
mod desk;
mod dispatch;
mod draft;
mod frontier;
mod herdr_metadata;
mod memory;
mod messages;
mod reconcile;
mod render;
mod review;
mod schedules;
mod store_ops;
mod watch;

use std::fs;
use std::io::{self, IsTerminal, Read, Write as _};
use std::path::PathBuf;
use std::process::ExitCode;
use std::time::{Duration, SystemTime};

use clap::{Parser, Subcommand};
use cleanup::{execute_cleanup_sweep, execute_cleanup_task, run_post_close_cleanup, CleanupStore};
use dispatch::{
    execute_dispatch, execute_dispatch_attach, execute_dispatch_with_options, execute_focus,
    AttachDispatchRequest, CliError, DispatchOptions, DispatchRequest, GitWorktreePreparer,
};
use frontier::{
    render_candidate_dispatch_brief, render_candidate_evaluate_report, render_candidate_run_detail,
    render_candidate_runs_list, render_candidate_select_report, render_comparative_review_brief,
    render_evidence_artifact_detail, render_evidence_artifacts_list, render_exec_receipt_output,
    render_multi_candidate_report, render_replay_eval_report_text, render_task_trace_text,
};
use herdr_metadata::{
    execute_herdr_sort, execute_herdr_sync, refresh_prime_pane_best_effort,
    refresh_task_panes_best_effort, render_herdr_sort_output, render_herdr_sync_report,
    HerdrSortMode,
};
use messages::{
    clear_telemetry_state, execute_answer_message, execute_ask_question, execute_broadcast,
    execute_claim_file, execute_handoff, execute_msg_hook_with_options, execute_pickup_handoff,
    execute_propose_interface, execute_release_file_claim, execute_send_tell,
    read_inbox_dirty_snapshot, sync_inbox_dirty_after_drain,
};
use qm_herdr::{
    capture_handoff_git_snapshot_async, inspect_git_worktree_state_async, ReadinessPolicy,
    SocketHerdrBackend,
};
use qm_orchestrator::{
    execute_candidate_evaluate_and_review, execute_candidate_select_and_cleanup,
    execute_command_with_receipt, execute_multi_candidate_dispatch, load_enriched_task_trace,
    run_offline_replay_eval, CandidateEvaluateRequest, CommandGateRunner, ExecReceiptRequest,
    GitCandidateWorktreePreparer, MultiCandidateDispatchRequest, ReconcileConfig, WatchConfig,
    DEFAULT_EXEC_TIMEOUT, DEFAULT_RECONCILE_ACTION_TIMEOUT, DEFAULT_RECONCILE_CONCURRENCY,
    DEFAULT_WATCH_DEBOUNCE, DEFAULT_WATCH_POLL_INTERVAL,
};
use qm_store::{
    build_evaluation_skeleton, check_config, default_config_path, default_schedules_dir,
    default_state_dir, is_valid_artifact_id, is_valid_head_sha, is_valid_task_status,
    load_config_from_path, parse_attestation_json, parse_cleanup_idle_grace,
    parse_duration_seconds, parse_evaluation_json, parse_rfc3339_utc, parse_timestamp_or_duration,
    render_trace_jsonl, render_trace_otel_json, resolve_repo_path, resolve_worktree_root,
    validate_writable_status, AnswerDecisionInput, AnswerMessageInput, AskQuestionInput,
    AttestCloseInput, BroadcastInput, ClaimTaskInput, CleanupTrigger, CloseResult, ConnectConfig,
    CreateTaskInput, DispatchMode, DomainError, EvaluateCloseInput, FileClaimInput,
    HandoffCheckpoint, HandoffInput, HookClient, HookEvent, InterfaceProposalInput,
    LeaseAcquireInput, LeaseReleaseInput, LeaseRenewInput, OperatorCloseInput, PickupHandoffInput,
    QmConfig, ReleaseFileClaimInput, ReviewAskInput, ReviewVerdictInput,
    SelectCandidateWinnerInput, SendTellInput, SetHoldInput, Store, StoreError, SubmitTaskInput,
    TaskCleanupReport, TaskListFilter, UnclaimTaskInput, WeakCriteriaCloseInput, WeakCriteriaInput,
    WithdrawDecisionInput, WorkerIdentity, WriteStore, DEFAULT_PG_DB, DEFAULT_PRIME_BUDGET_CHARS,
    DEFAULT_PRIME_NOTES_LIMIT, DEFAULT_REVIEWER_ROLE, MAX_CLOSE_INPUT_BYTES, QM_CONFIG_ENV,
    QM_SESSION_TOKEN_ENV, QM_WORKER_TASK_ENV,
};
use reconcile::{execute_reconcile_once, execute_reconcile_watch, render_reconcile_pass_report};
use render::{
    build_workflow_prime, render_added_note, render_catchup, render_claimed, render_cleanup_report,
    render_cleanup_sweep_report, render_close_result, render_created_task, render_decision,
    render_decisions_list, render_dep_change, render_dispatch_output, render_doctor, render_events,
    render_file_claim_result, render_focus_output, render_hold_clear, render_hold_set,
    render_hold_show, render_holds, render_import, render_init, render_label_change,
    render_lease_line, render_lease_result, render_leases, render_message_detail,
    render_message_output, render_messages_list, render_notes_list, render_post_close_cleanup,
    render_prime_with_budget, render_review_ask_output, render_review_loop_detail,
    render_review_loop_summaries, render_review_start_output, render_review_verdict_output,
    render_schedule_reconcile, render_schedules, render_settle_report, render_status_change,
    render_steer_drain_result, render_submission, render_task_detail, render_tasks,
    render_unclaimed, render_verification_state, render_verify_prime, render_workflow_prime,
    DepChangeOutput, DoctorConnection, DoctorReport, HoldClearOutput, LabelChangeOutput,
    TaskClaimOutput, TaskStatusOutput,
};
use review::{
    execute_review_ask, execute_review_start, execute_review_verdict, ReviewStartRequest,
};
use schedules::{execute_schedule_reconcile, ScheduleReconcileRequest};
use serde::Serialize;

const DEFAULT_NOTES_LIMIT: i64 = 20;
const DEFAULT_EVENTS_LIMIT: i64 = 50;

#[derive(Debug, Serialize)]
struct CloseCommandOutput {
    #[serde(flatten)]
    close: CloseResult,
    #[serde(skip_serializing_if = "Option::is_none")]
    cleanup: Option<TaskCleanupReport>,
}

#[derive(Debug, Parser)]
#[command(
    name = "quartermaster-rs",
    about = "Quartermaster CLI backed by the v1 qm Postgres store",
    version
)]
struct Cli {
    /// Emit machine-readable JSON instead of human-formatted text
    #[arg(long, global = true)]
    json: bool,

    #[command(subcommand)]
    command: Command,
}

#[derive(Debug, Subcommand)]
enum Command {
    /// Initialize or migrate the target database to the Rust-owned qm v1 schema
    Init,
    /// Manage the dedicated PostgreSQL store (backup, restore-verify, WAL archiving)
    Store {
        #[command(subcommand)]
        action: store_ops::StoreCommand,
    },
    /// One-time read-only import from a legacy Go qm_core database into an empty qm v1 store
    Import {
        /// Legacy Postgres socket directory (default: $QM_PG_SOCKET or /run/user/1000/qm-pg)
        #[arg(long)]
        from_socket: Option<String>,
        /// Legacy database name to read from (strictly read-only)
        #[arg(long)]
        from_db: String,
        /// Legacy Postgres user (default: $QM_PG_USER or tj)
        #[arg(long)]
        from_user: Option<String>,
    },
    /// List tasks (non-closed by default)
    Tasks {
        /// Filter by status (open, in_progress, blocked, needs_me, closed, or all)
        #[arg(long)]
        status: Option<String>,
        /// Filter by repository key
        #[arg(long)]
        repo: Option<String>,
        /// Maximum number of tasks to return
        #[arg(long)]
        limit: Option<i64>,
    },
    /// List open tasks ready to pick up (unclaimed, unheld, unblocked, excluding helpers)
    Ready {
        /// Filter by repository key
        #[arg(long)]
        repo: Option<String>,
        /// Maximum number of ready tasks to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
    },
    /// Show detailed information for one task
    Task {
        /// Task identifier
        id: String,
        /// Maximum number of recent notes to include (newest first)
        #[arg(long, default_value_t = DEFAULT_NOTES_LIMIT)]
        notes_limit: i64,
    },
    /// Show operator catch-up summary: status counts, holds, needs-you queue, recently closed
    Catchup,
    /// List configured schedules alongside run state from qm.schedule_runs (or reconcile active scheduled tasks)
    Schedules {
        #[command(subcommand)]
        action: Option<SchedulesCommand>,
    },
    /// Inspect the canonical append-only qm.events log (read-only)
    Events {
        /// Only return events with seq > after_seq
        #[arg(long, default_value_t = 0)]
        after_seq: i64,
        /// Filter by entity type (task, lease, store, ...)
        #[arg(long)]
        entity_type: Option<String>,
        /// Filter by entity ID
        #[arg(long)]
        entity_id: Option<String>,
        /// Maximum number of events to return
        #[arg(long, default_value_t = DEFAULT_EVENTS_LIMIT)]
        limit: i64,
    },
    /// Check store connectivity, qm schema version, table counts, and config parsing
    Doctor,

    /// Create a new open task with a flat opaque ID (t-<6>)
    Create {
        /// Task title
        #[arg(required = true, num_args = 1..)]
        title: Vec<String>,
        /// Issue type (default: task)
        #[arg(short = 't', long = "type")]
        issue_type: Option<String>,
        /// Priority 0-4 or P0-P4 (default: 2)
        #[arg(short = 'p', long)]
        priority: Option<String>,
        /// Task description
        #[arg(short = 'd', long, allow_hyphen_values = true)]
        description: Option<String>,
        /// Design notes
        #[arg(long, allow_hyphen_values = true)]
        design: Option<String>,
        /// Acceptance criteria
        #[arg(long, allow_hyphen_values = true)]
        acceptance: Option<String>,
        /// First-class repository key (inherited from parent when omitted)
        #[arg(long)]
        repo: Option<String>,
        /// Parent task ID (stored on tasks.parent_id)
        #[arg(long)]
        parent: Option<String>,
        /// Initial claim holder (starts at claim_fencing = 1)
        #[arg(long)]
        claimed_by: Option<String>,
        /// Labels (repeatable or comma-separated)
        #[arg(short = 'l', long = "label")]
        labels: Vec<String>,
        /// Blocking dependency task IDs (repeatable or comma-separated)
        #[arg(long = "dep")]
        deps: Vec<String>,
        /// Explicit exact task ID (fails on collision)
        #[arg(long)]
        id: Option<String>,
        /// Actor recorded in the audit event
        #[arg(long)]
        actor: Option<String>,
    },
    /// Append a note to a task
    Note {
        /// Task identifier
        id: String,
        /// Note text
        #[arg(required = true, num_args = 1..)]
        text: Vec<String>,
        /// Actor recorded on the note (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
    },
    /// Read engineering notes for a task (or fetch one note by --seq)
    Notes {
        /// Task identifier
        id: String,
        /// Fetch a single note by sequence number
        #[arg(long)]
        seq: Option<i32>,
    },
    /// Submit completed work at an exact git head SHA for independent review (replaces scraping prose notes)
    Submit {
        /// Task identifier (defaults to $QUARTERMASTER_TASK when omitted)
        id: Option<String>,
        /// 40-char git head SHA (auto-resolved from worktree or current git HEAD when omitted)
        #[arg(long)]
        head: Option<String>,
        /// Concise summary of completed work and verification
        #[arg(long, allow_hyphen_values = true)]
        summary: String,
        /// Actor submitting the task (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
    },
    /// Change a task's status (open, in_progress, blocked, needs_me; refuses closed and paused)
    Status {
        /// Task identifier
        id: String,
        /// New status
        status: String,
        /// Actor recorded in the audit event
        #[arg(long)]
        actor: Option<String>,
    },
    /// Atomically claim a task with a monotonic fencing token and optional TTL
    Claim {
        /// Task identifier
        id: String,
        /// Actor claiming the task (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
        /// Optional claim lease TTL (1m to 7d, e.g. 30m, 4h)
        #[arg(long)]
        ttl: Option<String>,
    },
    /// Release a task claim (optionally guarded by fencing token)
    Unclaim {
        /// Task identifier
        id: String,
        /// Expected current claim_fencing token (fails on mismatch)
        #[arg(long)]
        fencing: Option<i64>,
        /// Actor recorded in the audit event
        #[arg(long)]
        actor: Option<String>,
    },
    /// Manage task labels
    Label {
        #[command(subcommand)]
        action: LabelCommand,
    },
    /// Manage task dependencies (blocks, related, discovered-from)
    Dep {
        #[command(subcommand)]
        action: DepCommand,
    },
    /// Manage unified task holds (replaces paused, task_holds, defer_until, pinned)
    Hold {
        #[command(subcommand)]
        action: HoldCommand,
    },
    /// Manage step-scoped relational resource leases with monotonic fencing tokens
    Lease {
        #[command(subcommand)]
        action: LeaseCommand,
    },
    /// Close a task via verification evaluation, attestation, operator override, or flag weak criteria
    Close {
        /// Task identifier
        id: String,
        /// Structured per-criterion evaluation JSON file (or `-` for stdin)
        #[arg(long = "eval", visible_alias = "evaluation", value_name = "FILE|-")]
        eval: Option<String>,
        /// Structured attestation JSON file (or `-` for stdin)
        #[arg(long = "attest", value_name = "FILE|-")]
        attest: Option<String>,
        /// Close directly as operator (requires --reason; no evaluation or attestation)
        #[arg(long = "by-operator")]
        by_operator: bool,
        /// Mark the task's acceptance criteria set as weak (standalone or with --eval)
        #[arg(long = "weak", value_name = "WHY", allow_hyphen_values = true)]
        weak: Option<String>,
        /// Suggested replacement/additional criterion (repeatable; requires --weak)
        #[arg(long = "suggest", value_name = "CRITERION", allow_hyphen_values = true)]
        suggest: Vec<String>,
        /// Close reason (required for --by-operator; optional for other close modes)
        #[arg(short = 'r', long, allow_hyphen_values = true)]
        reason: Option<String>,
        /// Actor recorded on the verdict/evaluation (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
        /// Require every `passed` criterion's `source` to cite a verified passing `art-...` receipt in `qm.evidence_artifacts`
        #[arg(long = "require-receipts")]
        require_receipts: bool,
    },
    /// Show close verdicts, evaluation history, and pending attestation state for a task (read-only)
    Verdicts {
        /// Task identifier
        id: String,
    },
    /// Render everything a fresh session needs for one task (read-only; succeeds `task prime`)
    #[command(
        long_about = "Render a bounded, read-only priming brief for one v1 task (or a short workflow primer when called without a task ID and with QUARTERMASTER_TASK unset).\n\nVerification hand-off flow:\n  1. Run `quartermaster-rs prime <id> --verify` (or `--verify --skeleton > eval.json`) to emit the enumerated criteria, evidence pointers, context digest, and 1:1 evaluation skeleton.\n  2. Fill each criterion's status (`passed`, `failed`, or `blocked`) plus `evidence`/`source` (or `blocked_by`).\n  3. Submit with `quartermaster-rs close <id> --eval eval.json`.\n\nSessions with QUARTERMASTER_TASK set are workers and can never attest a close (`close --attest` is coordinator/operator-only)."
    )]
    Prime {
        /// Task identifier (defaults to $QUARTERMASTER_TASK when omitted)
        id: Option<String>,
        /// Maximum number of recent notes to render (bound is noted when truncated)
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Maximum character budget for progressive-disclosure prime output
        #[arg(long = "budget-chars", default_value_t = DEFAULT_PRIME_BUDGET_CHARS)]
        budget_chars: usize,
        /// Verification hand-off mode: emit criteria, evidence pointers, context digest, and 1:1 evaluation skeleton for `close --eval`
        #[arg(long)]
        verify: bool,
        /// With --verify, print only the raw evaluation skeleton JSON ready to edit and pass to `close --eval`
        #[arg(long, requires = "verify")]
        skeleton: bool,
    },
    /// Claim a task, prepare/reuse its git worktree, start a worker pane in Herdr, and record the dispatch
    Dispatch {
        /// Task identifier
        id: String,
        /// Bind an existing Herdr pane and worktree to this task's claim instead of starting a new pane
        #[arg(long = "attach", value_name = "PANE_ID")]
        attach: Option<String>,
        /// Agent kind (claude, codex, muse, pi, agy, ...; defaults to config worker_agent)
        #[arg(long = "agent", visible_alias = "kind")]
        agent: Option<String>,
        /// Optional model override passed to the agent CLI (no quota routing or fallback chains)
        #[arg(long)]
        model: Option<String>,
        /// Prime the dispatched pane in verification mode (`prime --verify`); worker attestation fence remains armed
        #[arg(long)]
        verify: bool,
        /// Focus the workspace/pane in Herdr when created or already running
        #[arg(long)]
        focus: bool,
        /// Actor claiming the task and recorded on the dispatch event/note (defaults to agent kind, or verifier:<kind> with --verify)
        #[arg(long)]
        actor: Option<String>,
        /// Optional claim lease TTL (1m to 7d, e.g. 2h)
        #[arg(long)]
        ttl: Option<String>,
        /// Maximum number of recent notes included in the dispatched prime brief
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Speculative multi-candidate dispatch: fan out N (2..=8) isolated worktrees under this task
        #[arg(long, value_name = "N", conflicts_with_all = ["attach", "verify", "from_handoff"])]
        candidates: Option<usize>,
        /// Optional per-candidate agent kinds (repeatable or comma-separated; cycles across --candidates N)
        #[arg(long = "candidate-agent", requires = "candidates")]
        candidate_agents: Vec<String>,
        /// Optional per-candidate model overrides (repeatable or comma-separated; cycles across --candidates N)
        #[arg(long = "candidate-model", requires = "candidates")]
        candidate_models: Vec<String>,
        /// Bootstrap continuation pane from a recorded handoff artifact (`msg-<12 hex>`)
        #[arg(long = "from-handoff", value_name = "MSG_ID", conflicts_with_all = ["attach", "candidates"])]
        from_handoff: Option<String>,
    },
    /// Resolve a task to its recorded Herdr dispatch and focus it (with --json, reports without focusing)
    Focus {
        /// Task identifier
        id: String,
    },
    /// Clean up Herdr workspaces/panes and git worktrees/branches for closed tasks
    Cleanup {
        /// Closed task identifier to clean up (required unless --sweep is set)
        id: Option<String>,
        /// Scan closed tasks whose dispatch records still have live machinery
        #[arg(long)]
        sweep: bool,
        /// Preview what cleanup would close, remove, preserve, or skip without mutating Herdr, git, or the store
        #[arg(long)]
        dry_run: bool,
        /// With --sweep, restrict scan to tasks for one repository key
        #[arg(long, requires = "sweep")]
        repo: Option<String>,
        /// With --sweep, maximum number of closed dispatched tasks to scan
        #[arg(long, requires = "sweep")]
        limit: Option<i64>,
        /// Grace window after task close before idle/done Herdr panes are torn down (default: config [cleanup].idle_grace or 1h)
        #[arg(long = "idle-grace")]
        idle_grace: Option<String>,
        /// Actor recorded on cleanup events and notes (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
    },
    /// Independent review loop on Phase 3 close/evaluation and Phase 4 Herdr hand-off
    Review {
        #[command(subcommand)]
        action: ReviewCommand,
    },
    /// Store-and-forward sibling messaging lite (migration 0002; prime delivery + optional one-line Herdr doorbell)
    Msg {
        #[command(subcommand)]
        action: MsgCommand,
    },
    /// Herdr integration helpers (sync pane metadata and manage agent sidebar sort)
    Herdr {
        #[command(subcommand)]
        action: HerdrCommand,
    },
    /// Unified level-triggered control-plane reconciler (deadlines, schedules, cleanup, pane metadata)
    Reconcile {
        /// Run a single reconciliation pass and exit (default when --watch is not set)
        #[arg(long, conflicts_with = "watch")]
        once: bool,
        /// Stay running, waking on PostgreSQL `LISTEN qm_events` notifications and upcoming deadlines
        #[arg(long, conflicts_with = "once")]
        watch: bool,
        /// Preview planned reconciliation actions without mutating Herdr, git, or the store
        #[arg(long)]
        dry_run: bool,
        /// Maximum concurrent per-task/per-pane actions per pass (1..=16, default: 4)
        #[arg(long, default_value_t = DEFAULT_RECONCILE_CONCURRENCY)]
        concurrency: usize,
        /// Per-action timeout duration (e.g. 45s, 2m; default: 45s)
        #[arg(long = "action-timeout")]
        action_timeout: Option<String>,
        /// Fallback poll interval in --watch mode when no event or earlier deadline arrives (default: 5m)
        #[arg(long = "poll-interval")]
        poll_interval: Option<String>,
        /// Notification coalesce debounce in milliseconds for --watch mode (default: 150)
        #[arg(long = "debounce-ms", default_value_t = DEFAULT_WATCH_DEBOUNCE.as_millis() as u64)]
        debounce_ms: u64,
        /// Optional maximum number of passes in --watch mode (omit to run until Ctrl-C)
        #[arg(long = "max-passes")]
        max_passes: Option<usize>,
        /// Grace window after task close before idle/done Herdr panes are torn down (default: config [cleanup].idle_grace or 1h)
        #[arg(long = "idle-grace")]
        idle_grace: Option<String>,
        /// Reviewer role override for scheduled task handoffs (default: reviewer)
        #[arg(long)]
        reviewer_role: Option<String>,
        /// Agent kind override for spawned reviewers
        #[arg(long)]
        agent: Option<String>,
        /// Model override for spawned reviewers
        #[arg(long)]
        model: Option<String>,
        /// Maximum recent task notes included in spawned reviewer briefs
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Actor recorded on reconcile events and actions
        #[arg(long)]
        actor: Option<String>,
    },
    /// Inspect, answer, or withdraw operator decisions in `qm.decisions`
    #[command(visible_alias = "decisions")]
    Decision {
        #[command(subcommand)]
        action: DecisionCommand,
    },
    /// Execute a command directly and optionally record a cryptographic receipt in `qm.evidence_artifacts` (T3.1)
    Exec {
        /// Task identifier (defaults to $QUARTERMASTER_TASK when omitted)
        #[arg(long)]
        task: Option<String>,
        /// Persist a cryptographic command receipt (`art-<12 hex>`) into `qm.evidence_artifacts`
        #[arg(long)]
        receipt: bool,
        /// Optional 40-char git HEAD override (auto-resolved from cwd when omitted)
        #[arg(long)]
        head: Option<String>,
        /// Optional logical label / gate name for the receipt
        #[arg(long = "gate-name", default_value = "")]
        gate_name: String,
        /// Working directory to execute the command in (defaults to current directory)
        #[arg(long)]
        cwd: Option<PathBuf>,
        /// Command execution timeout duration (e.g. 5m, 30s; default: 10m)
        #[arg(long)]
        timeout: Option<String>,
        /// Actor recorded on the evidence artifact (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
        /// Command and arguments to execute (passed after `--`)
        #[arg(required = true, last = true, num_args = 1..)]
        argv: Vec<String>,
    },
    /// Inspect recorded evidence artifacts for a task or verify one receipt by `art-<12 hex>` ID (read-only)
    #[command(visible_alias = "evidence")]
    Receipts {
        /// Task identifier (`t-...`) or single evidence artifact ID (`art-<12 hex>`)
        target: String,
        /// Optional 40-char git HEAD filter when listing by task
        #[arg(long)]
        head: Option<String>,
        /// Maximum number of artifacts to return when listing by task
        #[arg(long, default_value_t = 50)]
        limit: i64,
    },
    /// Manage speculative multi-candidate runs: gate filtering, comparative review, winner selection & cleanup (T3.2)
    Candidates {
        #[command(subcommand)]
        action: CandidatesCommand,
    },
    /// Emit a structured OpenTelemetry / JSONL task execution trace from `qm.events` + hook telemetry (T3.3)
    Trace {
        /// Task identifier
        id: String,
        /// Output format: `text`, `jsonl`, or `otel` (OTLP/JSON)
        #[arg(long, default_value = "text")]
        format: String,
        /// Optional file path to write the trace output to
        #[arg(short = 'o', long)]
        output: Option<PathBuf>,
    },
    /// Run the offline replay evaluation harness over historical tasks, reviews, verdicts, and hook telemetry (T3.3)
    Eval {
        /// Optional repository key filter
        #[arg(long)]
        repo: Option<String>,
        /// Only include tasks updated since this RFC 3339 timestamp or lookback duration (e.g. 7d, 30d)
        #[arg(long)]
        since: Option<String>,
        /// Maximum number of tasks to replay (default: 500)
        #[arg(long, default_value_t = 500)]
        limit: i64,
        /// Output format: `text`, `json`, or `jsonl`
        #[arg(long, default_value = "text")]
        format: String,
    },
    /// Interact with the local Quartermaster Desk assistant server over Unix socket
    Desk {
        #[command(subcommand)]
        action: desk::DeskCommand,
    },
    /// Manage draft-before-send external action approvals via qm-desk
    Draft {
        #[command(subcommand)]
        action: draft::DraftCommand,
    },
    /// Manage read-only watches and cron routines via qm-desk
    Watch {
        #[command(subcommand)]
        action: watch::WatchCommand,
    },
    /// Manage the bi-temporal memory graph and pending memory proposals via qm-desk
    Memory {
        #[command(subcommand)]
        action: memory::MemoryCommand,
    },
}

#[derive(Debug, Subcommand)]
enum CandidatesCommand {
    /// Run deterministic conformance gates on candidates and dispatch a single comparative reviewer over passing candidates
    #[command(visible_alias = "review")]
    Evaluate {
        /// Task identifier
        id: String,
        /// Reviewer role label (default: reviewer)
        #[arg(long = "reviewer-role", default_value = DEFAULT_REVIEWER_ROLE)]
        reviewer_role: String,
        /// Agent kind override for comparative reviewer
        #[arg(long = "agent", visible_alias = "kind")]
        agent: Option<String>,
        /// Model override for comparative reviewer
        #[arg(long)]
        model: Option<String>,
        /// Filter candidates through gates without launching a comparative reviewer pane
        #[arg(long)]
        no_dispatch: bool,
        /// Skip deterministic conformance gates
        #[arg(long)]
        skip_gates: bool,
        /// Focus the comparative reviewer pane in Herdr
        #[arg(long)]
        focus: bool,
        /// Maximum recent task notes included in comparative review brief
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Actor performing gate evaluation
        #[arg(long)]
        actor: Option<String>,
    },
    /// Select one winning candidate and automatically clean up losing candidates' panes and worktrees
    Select {
        /// Task identifier
        id: String,
        /// Winning candidate ID (`cand-<12 hex>`)
        candidate_id: String,
        /// Reason this candidate was selected
        #[arg(short = 'r', long, default_value = "", allow_hyphen_values = true)]
        reason: String,
        /// Allow selecting a candidate that failed deterministic conformance gates
        #[arg(long)]
        force: bool,
        /// Skip automatic cleanup of losing candidates' panes and worktrees
        #[arg(long)]
        no_cleanup: bool,
        /// Actor selecting the winner
        #[arg(long)]
        actor: Option<String>,
    },
    /// Inspect candidate run(s) (read-only)
    Status {
        /// Optional task identifier (omit to list recent candidate runs)
        id: Option<String>,
        /// Include completed/failed runs when listing
        #[arg(long)]
        all: bool,
        /// Maximum runs to list
        #[arg(long, default_value_t = 20)]
        limit: i64,
    },
}

#[derive(Debug, Subcommand)]
enum DecisionCommand {
    /// Answer an open operator decision (`state: open -> answered`)
    Answer {
        /// Decision ID (`dec-<12 hex>`)
        id: String,
        /// Answer text
        #[arg(required = true, num_args = 1..)]
        answer: Vec<String>,
        /// Actor answering the decision (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
        /// Channel or surface through which the decision was answered (default: cli)
        #[arg(long, default_value = "cli")]
        via: String,
    },
    /// Withdraw an open operator decision (`state: open -> withdrawn`)
    Withdraw {
        /// Decision ID (`dec-<12 hex>`)
        id: String,
        /// Optional reason for withdrawing the decision
        #[arg(short = 'r', long, default_value = "", allow_hyphen_values = true)]
        reason: String,
        /// Actor withdrawing the decision (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
        /// Channel or surface through which the decision was withdrawn (default: cli)
        #[arg(long, default_value = "cli")]
        via: String,
    },
    /// Show a single decision by ID (read-only)
    Show {
        /// Decision ID (`dec-<12 hex>`)
        id: String,
    },
    /// List operator decisions (open by default; read-only)
    List {
        /// Optional task ID filter
        #[arg(long)]
        task: Option<String>,
        /// Include already answered/withdrawn/expired decisions
        #[arg(long)]
        all: bool,
        /// Maximum number of decisions to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
    },
}

#[derive(Debug, Subcommand)]
enum HerdrCommand {
    /// Push current Quartermaster task metadata (`pane.report_metadata`) to all matching live Herdr panes
    Sync {
        /// Preview which live Herdr panes would be updated without calling `pane.report_metadata`
        #[arg(long)]
        dry_run: bool,
    },
    /// Set (`recent`: most recently prompted/finished first) or clear Herdr's agent sidebar sort view
    Sort {
        /// Sort mode: `recent` (`state_change_seq desc`) or `clear` (restore config default)
        mode: String,
    },
}

#[derive(Debug, Subcommand)]
enum SchedulesCommand {
    /// Reconcile active scheduled tasks: hand off ready workers to independent review and alert on stuck tasks
    Reconcile {
        /// Preview actions without starting reviews or writing stuck alerts
        #[arg(long)]
        dry_run: bool,
        /// Reviewer role override (default: reviewer)
        #[arg(long)]
        reviewer_role: Option<String>,
        /// Agent kind override for spawned reviewers
        #[arg(long)]
        agent: Option<String>,
        /// Model override for spawned reviewers
        #[arg(long)]
        model: Option<String>,
        /// Maximum recent task notes included in the reviewer brief
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Actor recorded on reconcile alerts and review requests
        #[arg(long)]
        actor: Option<String>,
    },
}

#[derive(Debug, Subcommand)]
enum ReviewCommand {
    /// Observe worker state and start a fresh reviewing session (never clears or forces a live worker)
    #[command(visible_alias = "request")]
    Start {
        /// Task identifier to review
        id: String,
        /// 40-char head commit SHA (defaults to worktree HEAD or context digest prefix)
        #[arg(long)]
        head: Option<String>,
        /// Optional PR URL associated with this review round
        #[arg(long, default_value = "")]
        pr_url: String,
        /// Reviewer role label recorded on the loop (default: reviewer)
        #[arg(long, default_value = DEFAULT_REVIEWER_ROLE)]
        role: String,
        /// Explicit reviewer actor identity (must differ from task worker/dispatch actor)
        #[arg(long = "reviewer-actor")]
        reviewer_actor: Option<String>,
        /// Agent kind for dispatching the fresh reviewing session
        #[arg(long = "agent", visible_alias = "kind")]
        agent: Option<String>,
        /// Optional model override for the reviewing session
        #[arg(long)]
        model: Option<String>,
        /// Optional max rounds cap (default: 3; 0 = uncapped)
        #[arg(long)]
        max_rounds: Option<i32>,
        /// Operator reset for an escalated review loop
        #[arg(long)]
        reset: bool,
        /// Record the pending review round without dispatching a Herdr pane
        #[arg(long)]
        no_dispatch: bool,
        /// Focus the fresh reviewer pane in Herdr
        #[arg(long)]
        focus: bool,
        /// Skip deterministic pre-review conformance gates (operator override)
        #[arg(long)]
        skip_gates: bool,
        /// Maximum number of recent notes included in the reviewer brief
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
        /// Actor requesting the review
        #[arg(long)]
        actor: Option<String>,
    },
    /// Ask the task worker one bounded question before flagging inside an active review round
    Ask {
        /// Target task identifier under review
        id: String,
        /// Question for the worker
        #[arg(required = true, num_args = 1..)]
        question: Vec<String>,
        /// Concrete finding you are about to flag if unanswered
        #[arg(long, allow_hyphen_values = true)]
        flagging: String,
        /// Action taken on silence/timeout (default: "I'll flag it as written")
        #[arg(long, allow_hyphen_values = true)]
        default: Option<String>,
        /// Wait duration before default stands (1m to 2h, default: 30m)
        #[arg(long)]
        within: Option<String>,
        /// Reviewer actor identity (must differ from task worker/dispatch actor)
        #[arg(long)]
        actor: Option<String>,
        /// Skip the optional one-line Herdr doorbell
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Submit a reviewer's Phase 3 evaluation JSON (`close --eval` shape) through the review loop
    Verdict {
        /// Task identifier
        id: String,
        /// Structured per-criterion evaluation JSON file (or `-` for stdin)
        #[arg(long = "eval", visible_alias = "evaluation", value_name = "FILE|-")]
        eval: String,
        /// Optional 40-char head SHA check against the pending review round
        #[arg(long)]
        head: Option<String>,
        /// Concise review summary recorded on the round
        #[arg(long, default_value = "", allow_hyphen_values = true)]
        summary: String,
        /// Non-blocking follow-up item (repeatable)
        #[arg(long = "later", allow_hyphen_values = true)]
        later: Vec<String>,
        /// Flag explicit acceptance criteria as weak alongside --eval
        #[arg(long = "weak", value_name = "WHY", allow_hyphen_values = true)]
        weak: Option<String>,
        /// Suggested replacement/additional criterion (requires --weak)
        #[arg(long = "suggest", value_name = "CRITERION", allow_hyphen_values = true)]
        suggest: Vec<String>,
        /// Optional close/verdict reason
        #[arg(short = 'r', long, allow_hyphen_values = true)]
        reason: Option<String>,
        /// Reviewer actor identity (must differ from task worker/dispatch actor)
        #[arg(long)]
        actor: Option<String>,
        /// Skip the optional one-line Herdr doorbell on changes_requested feedback
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Inspect one task's review loop or list active review loops (read-only)
    Status {
        /// Optional task identifier; omit to list active review loops
        id: Option<String>,
        /// Include closed tasks when listing all review loops
        #[arg(long)]
        all: bool,
    },
}

#[derive(Debug, Subcommand)]
enum MsgCommand {
    /// Send a store-and-forward direct message (`tell`) to a task
    #[command(visible_alias = "tell")]
    Send {
        /// Recipient task identifier
        to: String,
        /// Message text
        #[arg(required = true, num_args = 1..)]
        text: Vec<String>,
        /// Sender task ID (defaults to $QUARTERMASTER_TASK if set)
        #[arg(long)]
        from_task: Option<String>,
        /// Sender actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark urgent so PreToolUse hooks deny the worker's next tool call with this steer
        #[arg(long)]
        urgent: bool,
        /// Skip the optional one-line Herdr doorbell
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Ask another task a question with a mandatory default and lazy deadline
    Ask {
        /// Recipient task identifier
        to: String,
        /// Question text
        #[arg(required = true, num_args = 1..)]
        question: Vec<String>,
        /// Mandatory default action taken if unanswered by deadline
        #[arg(long, allow_hyphen_values = true)]
        default: String,
        /// Deadline duration (1m to 24h, default: 30m)
        #[arg(long)]
        within: Option<String>,
        /// Asking task ID (defaults to $QUARTERMASTER_TASK if set)
        #[arg(long)]
        from_task: Option<String>,
        /// Asking actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark urgent so PreToolUse hooks intercept the recipient's next tool call
        #[arg(long)]
        urgent: bool,
        /// Skip the optional one-line Herdr doorbell
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Record a lightweight interface proposal with mandatory default (turn-latency store record)
    Propose {
        /// Recipient task identifier
        to: String,
        /// Proposed interface or contract
        #[arg(required = true, num_args = 1..)]
        proposal: Vec<String>,
        /// File/symbol/boundary location (`--at`)
        #[arg(long, allow_hyphen_values = true)]
        at: String,
        /// Mandatory default action taken if unanswered by deadline
        #[arg(long, allow_hyphen_values = true)]
        default: String,
        /// Deadline duration (1m to 24h, default: 30m)
        #[arg(long)]
        within: Option<String>,
        /// Proposing task ID (defaults to $QUARTERMASTER_TASK if set)
        #[arg(long)]
        from_task: Option<String>,
        /// Proposing actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark urgent so PreToolUse hooks intercept the recipient's next tool call
        #[arg(long)]
        urgent: bool,
        /// Skip the optional one-line Herdr doorbell
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Answer an open (or lazily defaulted, recorded as late) question or proposal
    Answer {
        /// Message ID (msg-<12 hex>)
        id: String,
        /// Answer text
        #[arg(required = true, num_args = 1..)]
        answer: Vec<String>,
        /// Answering actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark answer urgent so PreToolUse hooks intercept the asker's next tool call
        #[arg(long)]
        urgent: bool,
        /// Skip the optional one-line Herdr doorbell to the asker/reviewer
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Acknowledge a direct tell message so it leaves the pending prime inbox
    Ack {
        /// Message ID (msg-<12 hex>)
        id: String,
        /// Actor acknowledging the message
        #[arg(long)]
        actor: Option<String>,
    },
    /// Broadcast a durable correction to a plan task and all its descendants at prime
    Broadcast {
        /// Plan/parent task identifier
        plan: String,
        /// Broadcast message text
        #[arg(required = true, num_args = 1..)]
        text: Vec<String>,
        /// Broadcast lifetime (1m to 30d, default: 7d)
        #[arg(long)]
        ttl: Option<String>,
        /// Sender task ID (optional)
        #[arg(long)]
        from_task: Option<String>,
        /// Sender actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark urgent so PreToolUse hooks intercept active descendant workers
        #[arg(long)]
        urgent: bool,
        /// Also ring the plan task's pane if live (off by default for broadcasts)
        #[arg(long)]
        doorbell: bool,
    },
    /// Withdraw an open broadcast, tell, or handoff
    Withdraw {
        /// Message ID (msg-<12 hex>)
        id: String,
        /// Actor withdrawing the message
        #[arg(long)]
        actor: Option<String>,
    },
    /// Claim a file path riding `qm.leases` (`file:<hash>`) with monotonic fencing
    Claim {
        /// File path to claim
        path: String,
        /// Short reason for claiming the file
        #[arg(long, allow_hyphen_values = true)]
        why: String,
        /// Claiming task ID (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Lease TTL (1m to 24h, default: 2h)
        #[arg(long)]
        ttl: Option<String>,
        /// Actor claiming the file
        #[arg(long)]
        actor: Option<String>,
    },
    /// Release a file claim by path or message ID (releases the underlying store lease)
    ReleaseClaim {
        /// File path or message ID (msg-<12 hex>)
        target: String,
        /// Holder task ID (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Actor releasing the file claim
        #[arg(long)]
        actor: Option<String>,
    },
    /// Record a partial-work handoff with mandatory proven/unproven/stopped caveats
    Handoff {
        /// Recipient task or parent/plan task identifier
        to: String,
        /// Summary of partial work
        #[arg(required = true, num_args = 1..)]
        summary: Vec<String>,
        /// What has been verified (sender claim)
        #[arg(long, allow_hyphen_values = true)]
        proven: String,
        /// What has NOT been verified
        #[arg(long, allow_hyphen_values = true)]
        unproven: String,
        /// Exact place work stopped
        #[arg(long, allow_hyphen_values = true)]
        stopped: String,
        /// Optional branch name
        #[arg(long)]
        branch: Option<String>,
        /// Optional HEAD commit SHA
        #[arg(long)]
        head: Option<String>,
        /// Optional worktree path
        #[arg(long)]
        worktree: Option<String>,
        /// Auto-capture WIP git snapshot (branch, HEAD, diffstat, untracked files, bounded WIP patch + SHA-256)
        #[arg(long)]
        capture: bool,
        /// Failing test name(s) to record in the handoff checkpoint (repeatable)
        #[arg(long = "failing-test", allow_hyphen_values = true)]
        failing_tests: Vec<String>,
        /// Evidence receipt ID(s) (`art-<12 hex>`) to attach to the handoff checkpoint (repeatable)
        #[arg(long = "receipt")]
        receipts: Vec<String>,
        /// Duration before handoff surfaces as overdue unclaimed (1m to 7d, default: 24h)
        #[arg(long)]
        within: Option<String>,
        /// Sending task ID (defaults to $QUARTERMASTER_TASK if set)
        #[arg(long)]
        from_task: Option<String>,
        /// Sending actor identity
        #[arg(long)]
        actor: Option<String>,
        /// Mark urgent so PreToolUse hooks intercept the recipient's next tool call
        #[arg(long)]
        urgent: bool,
        /// Skip the optional one-line Herdr doorbell
        #[arg(long)]
        no_doorbell: bool,
    },
    /// Claim ownership of a pending or overdue partial-work handoff
    Pickup {
        /// Handoff message ID (msg-<12 hex>)
        id: String,
        /// Task ID taking ownership (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Actor taking ownership
        #[arg(long)]
        actor: Option<String>,
    },
    /// Show one message by ID with lazy deadline projection (read-only; doorbell target)
    Show {
        /// Message ID (msg-<12 hex>)
        id: String,
    },
    /// List sibling messages (pending by default, read-only with lazy deadline projection)
    List {
        /// Optional task filter (matches recipient or sender task)
        #[arg(long)]
        task: Option<String>,
        /// Optional kind filter (tell, question, review_question, broadcast, file_claim, handoff, interface_proposal)
        #[arg(long)]
        kind: Option<String>,
        /// Include already settled/answered/withdrawn messages
        #[arg(long)]
        all: bool,
        /// Maximum number of messages to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
    },
    /// Materialize lazily overdue message deadlines into `qm.messages` on demand
    Settle {
        /// Optional task ID filter (omit to settle all overdue messages)
        #[arg(long)]
        task: Option<String>,
    },
    /// Atomically drain undelivered mid-turn messages for a task (marks hook-delivered)
    Drain {
        /// Task identifier (defaults to $QUARTERMASTER_TASK)
        task: Option<String>,
        /// Only drain urgent messages (leaving normal ones pending)
        #[arg(long)]
        urgent_only: bool,
        /// Caller actor identity (defaults to $QUARTERMASTER_ACTOR)
        #[arg(long)]
        actor: Option<String>,
    },
    /// Fast-path, fail-open harness hook adapter for mid-turn steering (claude, codex, agy)
    Hook {
        /// Harness client (`claude`, `codex`, or `agy`)
        #[arg(long)]
        client: String,
        /// Hook event (`pre-tool-use`, `post-tool-use`, or `pre-invocation`)
        #[arg(long)]
        event: String,
        /// Optional task ID override (defaults to $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Optional actor override (defaults to $QUARTERMASTER_ACTOR)
        #[arg(long)]
        actor: Option<String>,
    },
}

#[derive(Debug, Subcommand)]
enum LabelCommand {
    /// Add one or more labels to a task
    Add {
        id: String,
        #[arg(required = true, num_args = 1..)]
        labels: Vec<String>,
        #[arg(long)]
        actor: Option<String>,
    },
    /// Remove one or more labels from a task
    #[command(visible_alias = "rm")]
    Remove {
        id: String,
        #[arg(required = true, num_args = 1..)]
        labels: Vec<String>,
        #[arg(long)]
        actor: Option<String>,
    },
    /// List labels on a task (read-only)
    List { id: String },
}

#[derive(Debug, Subcommand)]
enum DepCommand {
    /// Add a dependency edge (id depends on depends_on)
    Add {
        id: String,
        depends_on: String,
        /// Dependency type: blocks (default), related, discovered-from
        #[arg(short = 't', long = "type")]
        dep_type: Option<String>,
        #[arg(long)]
        actor: Option<String>,
    },
    /// Remove a dependency edge
    #[command(visible_alias = "rm")]
    Remove {
        id: String,
        depends_on: String,
        /// Optional dependency type filter (omit to remove all matching types)
        #[arg(short = 't', long = "type")]
        dep_type: Option<String>,
        #[arg(long)]
        actor: Option<String>,
    },
}

#[derive(Debug, Subcommand)]
enum HoldCommand {
    /// Place or update a scheduling hold on a task
    Set {
        id: String,
        #[arg(long, default_value = "", allow_hyphen_values = true)]
        reason: String,
        /// Optional hold expiry (RFC 3339 timestamp or duration like 2h, 1d)
        #[arg(long)]
        until: Option<String>,
        #[arg(long)]
        actor: Option<String>,
    },
    /// Clear any hold on a task
    Clear {
        id: String,
        #[arg(long)]
        actor: Option<String>,
    },
    /// Show hold for one task (read-only)
    Show { id: String },
    /// List all held tasks (read-only)
    List,
}

#[derive(Debug, Subcommand)]
enum LeaseCommand {
    /// Acquire a step-scoped lease on a resource
    Acquire {
        /// Resource name (e.g. iac:<stack>, deploy:<service>, ci:<workflow>)
        resource: String,
        /// Holder task ID (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Lease TTL duration (1m to 24h, default: 30m)
        #[arg(long)]
        ttl: Option<String>,
        /// Short human-readable purpose (max 200 chars)
        #[arg(long, allow_hyphen_values = true)]
        purpose: Option<String>,
        /// Optional idempotency key
        #[arg(long)]
        key: Option<String>,
        /// Actor recorded on the lease
        #[arg(long)]
        actor: Option<String>,
    },
    /// Extend an active lease while keeping its fencing token
    Renew {
        /// Lease ID (lse-<12 hex>)
        lease_id: String,
        /// Holder task ID (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// New TTL duration from now (default: keep current TTL)
        #[arg(long)]
        ttl: Option<String>,
        /// Actor recorded on the renewal
        #[arg(long)]
        actor: Option<String>,
    },
    /// Release an active lease
    Release {
        /// Lease ID (lse-<12 hex>)
        lease_id: String,
        /// Holder task ID (default: $QUARTERMASTER_TASK)
        #[arg(long)]
        task: Option<String>,
        /// Actor recorded on the release
        #[arg(long)]
        actor: Option<String>,
    },
    /// Show one resource's lease or list all leases (read-only)
    Show {
        /// Optional resource name; omit to list all leases
        resource: Option<String>,
    },
}

#[tokio::main]
async fn main() -> ExitCode {
    let cli = Cli::parse();
    match run(cli).await {
        Ok(code) => code,
        Err(err) => {
            eprintln!("error: {err}");
            ExitCode::FAILURE
        }
    }
}

async fn run(cli: Cli) -> Result<ExitCode, CliError> {
    let as_json = cli.json;
    match cli.command {
        Command::Store { action } => store_ops::execute(action, as_json).await,
        Command::Init => {
            let writer = connect_writer_unchecked_for_cli().await?;
            let status = writer.migrate().await?;
            if as_json {
                print_json(&status)?;
            } else {
                print!("{}", render_init(&status));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Import {
            from_socket,
            from_db,
            from_user,
        } => {
            let defaults = ConnectConfig::from_env();
            let legacy_cfg = ConnectConfig::new(
                from_socket
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .unwrap_or(&defaults.host),
                from_db.trim(),
                from_user
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .unwrap_or(&defaults.user),
            );
            let writer = connect_writer_for_cli().await?;
            let report = writer.import_from_legacy(&legacy_cfg).await?;
            if as_json {
                print_json(&report)?;
            } else {
                print!("{}", render_import(&report));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Tasks {
            status,
            repo,
            limit,
        } => {
            let filter = build_task_filter(status, repo, limit)?;
            let store = Store::connect_env().await?;
            let tasks = store.list_tasks(&filter).await?;
            if as_json {
                print_json(&tasks)?;
            } else {
                print!("{}", render_tasks(&tasks));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Ready { repo, limit } => {
            let store = Store::connect_env().await?;
            let tasks = match repo.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                Some(r) => store.list_ready_tasks_filtered(Some(r), limit).await?,
                None => store.list_ready_tasks(limit).await?,
            };
            if as_json {
                print_json(&tasks)?;
            } else if tasks.is_empty() {
                println!("No ready tasks.");
            } else {
                print!("{}", render_tasks(&tasks));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Task { id, notes_limit } => {
            let store = Store::connect_env().await?;
            let detail = store.task_detail(&id, notes_limit).await?;
            if as_json {
                print_json(&detail)?;
            } else {
                print!("{}", render_task_detail(&detail));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Catchup => {
            let store = Store::connect_env().await?;
            let catchup = store.catchup().await?;
            if as_json {
                print_json(&catchup)?;
            } else {
                print!("{}", render_catchup(&catchup));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Schedules { action } => match action {
            None => {
                let store = Store::connect_env().await?;
                let schedules_dir = default_schedules_dir()?;
                let entries = store.list_schedules(&schedules_dir).await?;
                if as_json {
                    print_json(&entries)?;
                } else {
                    print!("{}", render_schedules(&entries));
                }
                Ok(ExitCode::SUCCESS)
            }
            Some(SchedulesCommand::Reconcile {
                dry_run,
                reviewer_role,
                agent,
                model,
                notes_limit,
                actor,
            }) => {
                let cfg_path = default_config_path()?;
                let cfg = load_config_from_path(&cfg_path)?;
                let state_dir = default_state_dir()?;
                let writer = WriteStore::connect_env().await?;
                let herdr = SocketHerdrBackend::from_env(None);
                let resolved_actor = actor
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string)
                    .unwrap_or_else(|| "schedule-reconcile".to_string());
                let report = execute_schedule_reconcile(
                    &writer,
                    &cfg,
                    &state_dir,
                    &herdr,
                    &ScheduleReconcileRequest {
                        dry_run,
                        actor: resolved_actor,
                        reviewer_role: reviewer_role
                            .unwrap_or_else(|| DEFAULT_REVIEWER_ROLE.to_string()),
                        agent_kind: agent,
                        model,
                        notes_limit,
                    },
                )
                .await?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_schedule_reconcile(&report));
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Events {
            after_seq,
            entity_type,
            entity_id,
            limit,
        } => {
            let store = Store::connect_env().await?;
            let events = store
                .list_events(
                    after_seq,
                    entity_type.as_deref(),
                    entity_id.as_deref(),
                    limit,
                )
                .await?;
            if as_json {
                print_json(&events)?;
            } else {
                print!("{}", render_events(&events));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Doctor => {
            let store = Store::connect_unchecked_env().await?;
            let read_only = store.is_read_only().await?;
            let schema = store.schema_status().await?;
            let counts = store.table_counts().await?;
            let config = check_config(None);

            let ok = schema.is_supported() && config.ok;
            let cfg = store.config();
            let report = DoctorReport {
                ok,
                connection: DoctorConnection {
                    socket: cfg.host.clone(),
                    database: cfg.dbname.clone(),
                    user: cfg.user.clone(),
                    read_only,
                },
                schema,
                counts,
                config,
            };

            if as_json {
                print_json(&report)?;
            } else {
                print!("{}", render_doctor(&report));
            }

            if ok {
                Ok(ExitCode::SUCCESS)
            } else {
                Ok(ExitCode::FAILURE)
            }
        }

        Command::Create {
            title,
            issue_type,
            priority,
            description,
            design,
            acceptance,
            repo,
            parent,
            claimed_by,
            labels,
            deps,
            id,
            actor,
        } => {
            let parsed_priority = match priority {
                Some(raw) => Some(parse_priority(&raw)?),
                None => None,
            };
            let split_labels = split_csv_args(&labels);
            let split_deps = split_csv_args(&deps);

            let cfg = load_optional_config()?;
            if let Some(repo_raw) = &repo {
                let repo_key = repo_raw.trim();
                if repo_key.is_empty() {
                    return Err(DomainError::InvalidInput(
                        "--repo needs a non-empty repository key".to_string(),
                    )
                    .into());
                }
                if !cfg.repos.is_empty() && !cfg.repos.contains_key(repo_key) {
                    return Err(DomainError::InvalidInput(format!(
                        "--repo {repo_key:?} is not a configured [repos] key"
                    ))
                    .into());
                }
            }

            let resolved_repo = repo
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .or_else(|| {
                    if parent.is_none() {
                        cfg.default_repo_key()
                    } else {
                        None
                    }
                });

            let writer = connect_writer_for_cli().await?;
            let created = writer
                .create_task(&CreateTaskInput {
                    title: title.join(" "),
                    description: description.unwrap_or_default(),
                    design: design.unwrap_or_default(),
                    acceptance_criteria: acceptance.unwrap_or_default(),
                    issue_type,
                    task_kind: None,
                    priority: parsed_priority,
                    repo: resolved_repo,
                    parent,
                    claimed_by,
                    labels: split_labels,
                    blocked_by: split_deps,
                    actor: resolve_actor(actor.as_deref()),
                    explicit_id: id,
                })
                .await?;

            if as_json {
                print_json(&created)?;
            } else {
                print!("{}", render_created_task(&created));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Note { id, text, actor } => {
            let actor = resolve_actor(actor.as_deref());
            let body = text.join(" ");
            let writer = connect_writer_for_cli().await?;
            let note = writer.add_note(&id, &actor, &body).await?;
            if as_json {
                print_json(&note)?;
            } else {
                print!("{}", render_added_note(&id, &note));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Notes { id, seq } => {
            let store = Store::connect_env().await?;
            if let Some(note_seq) = seq {
                let Some(note) = store.get_note_by_seq(&id, note_seq).await? else {
                    return Err(
                        StoreError::NotFound(format!("note #{note_seq} on task {id}")).into(),
                    );
                };
                if as_json {
                    print_json(&note)?;
                } else {
                    print!("{}", render_notes_list(&id, &[note]));
                }
            } else {
                let notes = store.list_notes(&id).await?;
                if as_json {
                    print_json(&notes)?;
                } else {
                    print!("{}", render_notes_list(&id, &notes));
                }
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Submit {
            id,
            head,
            summary,
            actor,
        } => {
            let task_id = id
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .or_else(|| {
                    std::env::var(QM_WORKER_TASK_ENV)
                        .ok()
                        .map(|v| v.trim().to_string())
                        .filter(|v| !v.is_empty())
                })
                .ok_or_else(|| {
                    DomainError::InvalidInput(format!(
                        "submit requires a task ID (positional argument or {QM_WORKER_TASK_ENV})"
                    ))
                })?;
            let session_token = read_session_token_env();
            let actor = resolve_actor(actor.as_deref());
            let writer = connect_writer_for_cli().await?;
            let resolved_head = match head.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                Some(h) => h.to_string(),
                None => resolve_git_head_for_submit(&writer, &task_id).await?,
            };
            let submission = writer
                .submit_task(&SubmitTaskInput {
                    task_id,
                    actor,
                    head_sha: resolved_head,
                    summary,
                    session_token,
                    now: None,
                })
                .await?;
            if as_json {
                print_json(&submission)?;
            } else {
                print!("{}", render_submission(&submission));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Status { id, status, actor } => {
            let validated = validate_writable_status(&status)?;
            let actor = resolve_actor(actor.as_deref());
            let writer = connect_writer_for_cli().await?;
            let updated = writer.set_status(&id, validated, &actor).await?;
            let herdr_socket = load_optional_config().ok().and_then(|c| c.herdr_socket);
            refresh_task_panes_best_effort(&writer, herdr_socket.as_deref(), &updated.id).await;
            let out = TaskStatusOutput {
                id: updated.id,
                status: updated.status.to_string(),
                claimed_by: updated.claim.claimed_by,
                claim_fencing: updated.claim.fencing,
                updated_at: updated.updated_at,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_status_change(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Claim { id, actor, ttl } => {
            let actor = resolve_actor(actor.as_deref());
            let ttl_seconds = match ttl {
                Some(raw) => Some(
                    parse_duration_seconds(&raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                ),
                None => None,
            };
            let writer = connect_writer_for_cli().await?;
            let updated = writer
                .claim_task(&ClaimTaskInput {
                    task_id: id,
                    actor,
                    ttl_seconds,
                    now: None,
                })
                .await?;
            let out = TaskClaimOutput {
                id: updated.id,
                status: updated.status.to_string(),
                claimed_by: updated.claim.claimed_by,
                fencing: updated.claim.fencing,
                expires_at: updated.claim.expires_at,
                updated_at: updated.updated_at,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_claimed(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Unclaim { id, fencing, actor } => {
            let actor = resolve_actor(actor.as_deref());
            let writer = connect_writer_for_cli().await?;
            let updated = writer
                .unclaim_task(&UnclaimTaskInput {
                    task_id: id,
                    actor,
                    expected_fencing: fencing,
                })
                .await?;
            let out = TaskClaimOutput {
                id: updated.id,
                status: updated.status.to_string(),
                claimed_by: updated.claim.claimed_by,
                fencing: updated.claim.fencing,
                expires_at: updated.claim.expires_at,
                updated_at: updated.updated_at,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_unclaimed(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Label { action } => match action {
            LabelCommand::Add { id, labels, actor } => {
                let labels = split_csv_args(&labels);
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let current_labels = writer.set_labels(&id, &labels, true, &actor).await?;
                let out = LabelChangeOutput {
                    id,
                    action: "add".to_string(),
                    labels,
                    current_labels,
                };
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_label_change(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            LabelCommand::Remove { id, labels, actor } => {
                let labels = split_csv_args(&labels);
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let current_labels = writer.set_labels(&id, &labels, false, &actor).await?;
                let out = LabelChangeOutput {
                    id,
                    action: "remove".to_string(),
                    labels,
                    current_labels,
                };
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_label_change(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            LabelCommand::List { id } => {
                let store = Store::connect_env().await?;
                let detail = store.task_detail(&id, 0).await?;
                if as_json {
                    print_json(&detail.labels)?;
                } else if detail.labels.is_empty() {
                    println!("No labels.");
                } else {
                    for l in detail.labels {
                        println!("{l}");
                    }
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Dep { action } => match action {
            DepCommand::Add {
                id,
                depends_on,
                dep_type,
                actor,
            } => {
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                writer
                    .add_dep(&id, &depends_on, dep_type.as_deref(), &actor)
                    .await?;
                let out = DepChangeOutput {
                    id,
                    action: "add".to_string(),
                    depends_on,
                    dep_type: Some(
                        dep_type
                            .filter(|s| !s.trim().is_empty())
                            .unwrap_or_else(|| "blocks".to_string()),
                    ),
                };
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_dep_change(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            DepCommand::Remove {
                id,
                depends_on,
                dep_type,
                actor,
            } => {
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                writer
                    .remove_dep(&id, &depends_on, dep_type.as_deref(), &actor)
                    .await?;
                let out = DepChangeOutput {
                    id,
                    action: "remove".to_string(),
                    depends_on,
                    dep_type: dep_type.filter(|s| !s.trim().is_empty()),
                };
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_dep_change(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Hold { action } => match action {
            HoldCommand::Set {
                id,
                reason,
                until,
                actor,
            } => {
                let now = SystemTime::now();
                let parsed_until = match until {
                    Some(raw) => Some(
                        parse_timestamp_or_duration(&raw, now)
                            .map_err(|e| DomainError::InvalidInput(format!("--until: {e}")))?,
                    ),
                    None => None,
                };
                let by_actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let hold = writer
                    .set_hold(&SetHoldInput {
                        task_id: id,
                        reason,
                        by_actor,
                        until: parsed_until,
                        now: Some(now),
                    })
                    .await?;
                let herdr_socket = load_optional_config().ok().and_then(|c| c.herdr_socket);
                refresh_task_panes_best_effort(&writer, herdr_socket.as_deref(), &hold.task_id)
                    .await;
                if as_json {
                    print_json(&hold)?;
                } else {
                    print!("{}", render_hold_set(&hold));
                }
                Ok(ExitCode::SUCCESS)
            }
            HoldCommand::Clear { id, actor } => {
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let cleared = writer.clear_hold(&id, &actor).await?;
                let herdr_socket = load_optional_config().ok().and_then(|c| c.herdr_socket);
                refresh_task_panes_best_effort(&writer, herdr_socket.as_deref(), &id).await;
                let out = HoldClearOutput {
                    task_id: id,
                    cleared,
                };
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_hold_clear(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            HoldCommand::Show { id } => {
                let store = Store::connect_env().await?;
                let hold = store.get_hold(&id).await?;
                if as_json {
                    print_json(&hold)?;
                } else {
                    print!("{}", render_hold_show(&id, hold.as_ref()));
                }
                Ok(ExitCode::SUCCESS)
            }
            HoldCommand::List => {
                let store = Store::connect_env().await?;
                let holds = store.list_holds().await?;
                if as_json {
                    print_json(&holds)?;
                } else {
                    print!("{}", render_holds(&holds));
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Lease { action } => match action {
            LeaseCommand::Acquire {
                resource,
                task,
                ttl,
                purpose,
                key,
                actor,
            } => {
                let holder_task = resolve_lease_task(task.as_deref())?;
                let ttl_seconds = match ttl {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .acquire_lease(&LeaseAcquireInput {
                        resource,
                        task_id: holder_task,
                        ttl_seconds,
                        purpose,
                        key,
                        actor,
                        now: None,
                    })
                    .await?;
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_lease_result(&res));
                }
                Ok(ExitCode::SUCCESS)
            }
            LeaseCommand::Renew {
                lease_id,
                task,
                ttl,
                actor,
            } => {
                let holder_task = resolve_lease_task(task.as_deref())?;
                let ttl_seconds = match ttl {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .renew_lease(&LeaseRenewInput {
                        lease_id,
                        task_id: holder_task,
                        ttl_seconds,
                        actor,
                        now: None,
                    })
                    .await?;
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_lease_result(&res));
                }
                Ok(ExitCode::SUCCESS)
            }
            LeaseCommand::Release {
                lease_id,
                task,
                actor,
            } => {
                let holder_task = resolve_lease_task(task.as_deref())?;
                let actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .release_lease(&LeaseReleaseInput {
                        lease_id,
                        task_id: holder_task,
                        actor,
                        now: None,
                    })
                    .await?;
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_lease_result(&res));
                }
                Ok(ExitCode::SUCCESS)
            }
            LeaseCommand::Show { resource } => {
                let store = Store::connect_env().await?;
                if let Some(res_name) = resource {
                    let lease = store.show_lease(&res_name).await?;
                    if as_json {
                        print_json(&lease)?;
                    } else {
                        print!("{}", render_lease_line(&lease));
                    }
                } else {
                    let leases = store.list_leases().await?;
                    if as_json {
                        print_json(&leases)?;
                    } else {
                        print!("{}", render_leases(&leases));
                    }
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Close {
            id,
            eval,
            attest,
            by_operator,
            weak,
            suggest,
            reason,
            actor,
            require_receipts,
        } => {
            let mode_count = usize::from(eval.is_some())
                + usize::from(attest.is_some())
                + usize::from(by_operator);
            if mode_count > 1 {
                return Err(DomainError::InvalidInput(
                    "specify only one of --eval, --attest, or --by-operator".to_string(),
                )
                .into());
            }
            if weak.is_some() && (attest.is_some() || by_operator) {
                return Err(DomainError::InvalidInput(
                    "--weak cannot be combined with --attest or --by-operator".to_string(),
                )
                .into());
            }
            if !suggest.is_empty() && weak.is_none() {
                return Err(DomainError::InvalidInput(
                    "--suggest requires --weak <why>".to_string(),
                )
                .into());
            }
            if mode_count == 0 && weak.is_none() {
                return Err(DomainError::InvalidInput(
                    "close requires one of --eval <file|->, --attest <file|->, --by-operator, or --weak <why>"
                        .to_string(),
                )
                .into());
            }

            let actor = resolve_actor(actor.as_deref());
            let reason = reason.unwrap_or_default();
            let session_token = read_session_token_env();

            let (writer, res) = if by_operator {
                if reason.trim().is_empty() {
                    return Err(DomainError::InvalidInput(
                        "--by-operator requires a non-empty --reason".to_string(),
                    )
                    .into());
                }
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .close_by_operator(&OperatorCloseInput {
                        task_id: id,
                        actor: actor.clone(),
                        reason,
                        session_token,
                        now: None,
                    })
                    .await?;
                (writer, res)
            } else if let Some(attest_path) = attest {
                let caller_worker_task = std::env::var(QM_WORKER_TASK_ENV)
                    .ok()
                    .map(|v| v.trim().to_string())
                    .filter(|v| !v.is_empty());
                let raw = read_close_input(&attest_path)?;
                let attestation = parse_attestation_json(&raw)?;
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .attest_close(&AttestCloseInput {
                        task_id: id,
                        actor: actor.clone(),
                        reason,
                        attestation,
                        caller_worker_task,
                        session_token,
                        now: None,
                    })
                    .await?;
                (writer, res)
            } else if let Some(eval_path) = eval {
                let raw = read_close_input(&eval_path)?;
                let mut evaluation = parse_evaluation_json(&raw)?;
                if let Some(why) = weak {
                    if evaluation.weak.is_some() {
                        return Err(DomainError::InvalidInput(
                            "weak criteria specified both in evaluation JSON and via --weak"
                                .to_string(),
                        )
                        .into());
                    }
                    evaluation.weak = Some(WeakCriteriaInput { why, suggest });
                }
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .evaluate_close_with_options(
                        &EvaluateCloseInput {
                            task_id: id,
                            actor: actor.clone(),
                            reason,
                            evaluation,
                            session_token,
                            now: None,
                        },
                        require_receipts,
                    )
                    .await?;
                (writer, res)
            } else {
                let why = weak.expect("checked above");
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .record_weak_criteria(&WeakCriteriaCloseInput {
                        task_id: id,
                        actor: actor.clone(),
                        reason,
                        weak: WeakCriteriaInput { why, suggest },
                        session_token,
                        now: None,
                    })
                    .await?;
                (writer, res)
            };

            // Strictly post-close, best-effort cleanup in the CLI layer after
            // any successful close (verified, attested, or operator) commits.
            // Never blocks, fails, or reopens the close.
            let cfg = load_optional_config().unwrap_or_default();
            let cleanup = if res.closed {
                if let Ok(sd) = default_state_dir() {
                    clear_telemetry_state(&sd, &res.task_id);
                }
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                run_post_close_cleanup(&writer, &cfg, &herdr, &res.task_id, &actor).await
            } else {
                None
            };
            refresh_task_panes_best_effort(&writer, cfg.herdr_socket.as_deref(), &res.task_id)
                .await;

            let closed = res.closed;
            let out = CloseCommandOutput {
                close: res,
                cleanup,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_close_result(&out.close));
                if let Some(ref rep) = out.cleanup {
                    print!("{}", render_post_close_cleanup(rep));
                }
            }
            if closed {
                Ok(ExitCode::SUCCESS)
            } else {
                Ok(ExitCode::FAILURE)
            }
        }

        Command::Verdicts { id } => {
            let store = Store::connect_env().await?;
            let state = store.task_verification_state(&id).await?;
            if as_json {
                print_json(&state)?;
            } else {
                print!("{}", render_verification_state(&state));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Prime {
            id,
            notes_limit,
            budget_chars,
            verify,
            skeleton,
        } => {
            if notes_limit < 0 {
                return Err(DomainError::InvalidInput(
                    "--notes-limit must be non-negative".to_string(),
                )
                .into());
            }
            let worker_task_env = std::env::var(QM_WORKER_TASK_ENV)
                .ok()
                .map(|v| v.trim().to_string())
                .filter(|v| !v.is_empty());
            let target_id = id
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .or_else(|| worker_task_env.clone());

            let Some(task_id) = target_id else {
                if verify || skeleton {
                    return Err(DomainError::InvalidInput(format!(
                        "prime --verify requires a task ID (positional argument or {QM_WORKER_TASK_ENV})"
                    ))
                    .into());
                }
                let worker = WorkerIdentity::from_env_value(None, worker_task_env.as_deref());
                let out = build_workflow_prime(worker);
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_workflow_prime(&out));
                }
                return Ok(ExitCode::SUCCESS);
            };

            let store = Store::connect_env().await?;
            let mut data = store
                .task_prime_data(&task_id, notes_limit, worker_task_env.as_deref())
                .await?;

            // Attach live git worktree snapshot for L0 orientation (T2.3).
            let cfg_opt = load_optional_config().ok();
            let base_branch = cfg_opt
                .as_ref()
                .map(|c| c.base_branch().to_string())
                .unwrap_or_else(|| "main".to_string());
            let git_probe_path = data
                .latest_dispatch
                .as_ref()
                .map(|d| PathBuf::from(&d.worktree_path))
                .filter(|p| p.is_dir())
                .or_else(|| {
                    cfg_opt
                        .as_ref()
                        .and_then(|c| resolve_repo_path(c, data.repo.as_deref()).ok())
                        .map(|(_, p)| p)
                        .filter(|p| p.is_dir())
                });
            if let Some(probe) = git_probe_path {
                data.git_state = inspect_git_worktree_state_async(probe, base_branch).await;
            }

            // Only tag the calling Herdr pane when this session IS that task's
            // worker/reviewer (`$QUARTERMASTER_TASK == data.id`), never when an
            // operator inspects another task from an unrelated pane.
            if worker_task_env.as_deref() == Some(data.id.as_str()) {
                let herdr_socket = cfg_opt.and_then(|c| c.herdr_socket);
                refresh_prime_pane_best_effort(herdr_socket.as_deref(), &data, verify).await;
            }

            if skeleton {
                let sk = build_evaluation_skeleton(&data.criteria);
                print_json(&sk)?;
            } else if verify {
                if as_json {
                    let vp = data.to_verify_prime();
                    print_json(&vp)?;
                } else {
                    print!("{}", render_verify_prime(&data));
                }
            } else if as_json {
                print_json(&data)?;
            } else {
                print!("{}", render_prime_with_budget(&data, budget_chars));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Dispatch {
            id,
            attach,
            agent,
            model,
            verify,
            focus,
            actor,
            ttl,
            notes_limit,
            candidates,
            candidate_agents,
            candidate_models,
            from_handoff,
        } => {
            let ttl_seconds = match ttl {
                Some(raw) => Some(
                    parse_duration_seconds(&raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                ),
                None => None,
            };
            let cfg = load_optional_config()?;
            let worktree_root = resolve_worktree_root(&cfg)?;
            let writer = connect_writer_for_cli().await?;
            let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());

            if let Some(count) = candidates {
                let split_csv = |items: Vec<String>| -> Vec<String> {
                    items
                        .into_iter()
                        .flat_map(|s| {
                            s.split(',')
                                .map(|p| p.trim().to_string())
                                .filter(|p| !p.is_empty())
                                .collect::<Vec<_>>()
                        })
                        .collect()
                };
                let worktrees = GitCandidateWorktreePreparer;
                let report = execute_multi_candidate_dispatch(
                    &writer,
                    &cfg,
                    &worktree_root,
                    &herdr,
                    &worktrees,
                    &MultiCandidateDispatchRequest {
                        task_id: id,
                        count,
                        agent_kind: agent,
                        model,
                        candidate_agents: split_csv(candidate_agents),
                        candidate_models: split_csv(candidate_models),
                        focus,
                        actor,
                        ttl_seconds,
                        notes_limit,
                        readiness: ReadinessPolicy::from_env(),
                        agy_settings_path: None,
                    },
                    render_candidate_dispatch_brief,
                )
                .await
                .map_err(CliError::from)?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_multi_candidate_report(&report));
                }
                return Ok(if report.launched > 0 {
                    ExitCode::SUCCESS
                } else {
                    ExitCode::FAILURE
                });
            }

            let mode = if verify {
                DispatchMode::Verify
            } else {
                DispatchMode::Work
            };
            let out = if let Some(pane_id) = attach {
                execute_dispatch_attach(
                    &writer,
                    &cfg,
                    &worktree_root,
                    &herdr,
                    &AttachDispatchRequest {
                        task_id: id,
                        pane_id,
                        agent_kind: agent,
                        model,
                        mode,
                        focus,
                        actor,
                        ttl_seconds,
                    },
                )
                .await?
            } else if from_handoff.is_some() {
                let worktrees = GitWorktreePreparer;
                execute_dispatch_with_options(
                    &writer,
                    &cfg,
                    &worktree_root,
                    &herdr,
                    &worktrees,
                    &DispatchRequest {
                        task_id: id,
                        agent_kind: agent,
                        model,
                        mode,
                        focus,
                        actor,
                        ttl_seconds,
                        notes_limit,
                    },
                    DispatchOptions {
                        readiness: ReadinessPolicy::from_env(),
                        agy_settings_path: None,
                        from_handoff,
                    },
                )
                .await?
            } else {
                let worktrees = GitWorktreePreparer;
                execute_dispatch(
                    &writer,
                    &cfg,
                    &worktree_root,
                    &herdr,
                    &worktrees,
                    &DispatchRequest {
                        task_id: id,
                        agent_kind: agent,
                        model,
                        mode,
                        focus,
                        actor,
                        ttl_seconds,
                        notes_limit,
                    },
                )
                .await?
            };

            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_dispatch_output(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Focus { id } => {
            let store = Store::connect_env().await?;
            let cfg = load_optional_config()?;
            let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
            let out = execute_focus(&store, &herdr, &id, as_json).await?;
            if as_json {
                print_json(&out)?;
                Ok(ExitCode::SUCCESS)
            } else {
                print!("{}", render_focus_output(&out));
                if out.dispatched {
                    Ok(ExitCode::SUCCESS)
                } else {
                    Ok(ExitCode::FAILURE)
                }
            }
        }

        Command::Cleanup {
            id,
            sweep,
            dry_run,
            repo,
            limit,
            idle_grace,
            actor,
        } => {
            if sweep && id.is_some() {
                return Err(DomainError::InvalidInput(
                    "specify either a task ID or --sweep, not both".to_string(),
                )
                .into());
            }
            if !sweep && id.is_none() {
                return Err(DomainError::InvalidInput(
                    "cleanup requires either <task-id> or --sweep".to_string(),
                )
                .into());
            }
            let idle_grace_override = match idle_grace.as_deref() {
                Some(raw) => Some(parse_cleanup_idle_grace(raw)?),
                None => None,
            };
            let actor = resolve_actor(actor.as_deref());
            let cfg = load_optional_config()?;
            let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());

            if sweep {
                let report = if dry_run {
                    let store = Store::connect_env().await?;
                    execute_cleanup_sweep(
                        CleanupStore::Read(&store),
                        &cfg,
                        &herdr,
                        repo.as_deref(),
                        limit,
                        &actor,
                        true,
                        idle_grace_override,
                    )
                    .await?
                } else {
                    let writer = connect_writer_for_cli().await?;
                    execute_cleanup_sweep(
                        CleanupStore::Write(&writer),
                        &cfg,
                        &herdr,
                        repo.as_deref(),
                        limit,
                        &actor,
                        false,
                        idle_grace_override,
                    )
                    .await?
                };
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_cleanup_sweep_report(&report));
                }
                if report.failed > 0 {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            } else {
                let task_id = id.expect("checked above");
                let report = if dry_run {
                    let store = Store::connect_env().await?;
                    execute_cleanup_task(
                        CleanupStore::Read(&store),
                        &cfg,
                        &herdr,
                        &task_id,
                        &actor,
                        CleanupTrigger::Manual,
                        true,
                        idle_grace_override,
                        None,
                        None,
                    )
                    .await?
                } else {
                    let writer = connect_writer_for_cli().await?;
                    execute_cleanup_task(
                        CleanupStore::Write(&writer),
                        &cfg,
                        &herdr,
                        &task_id,
                        &actor,
                        CleanupTrigger::Manual,
                        false,
                        idle_grace_override,
                        None,
                        None,
                    )
                    .await?
                };
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_cleanup_report(&report));
                }
                if report.has_failure() {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            }
        }

        Command::Review { action } => match action {
            ReviewCommand::Start {
                id,
                head,
                pr_url,
                role,
                reviewer_actor,
                agent,
                model,
                max_rounds,
                reset,
                no_dispatch,
                focus,
                skip_gates,
                notes_limit,
                actor,
            } => {
                let cfg = load_optional_config()?;
                let state_dir = default_state_dir()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let session_token = read_session_token_env();
                let out = execute_review_start(
                    &writer,
                    &cfg,
                    &state_dir,
                    &herdr,
                    &ReviewStartRequest {
                        task_id: id,
                        head_sha: head,
                        pr_url,
                        reviewer_role: role,
                        reviewer_actor,
                        agent_kind: agent,
                        model,
                        max_rounds,
                        reset,
                        no_dispatch,
                        focus,
                        notes_limit,
                        requested_by: resolve_actor(actor.as_deref()),
                        allow_idle_worker: false,
                        skip_gates,
                        session_token,
                    },
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_review_start_output(&out));
                }
                if out.outcome == review::ReviewStartOutcome::GateFailed {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            }
            ReviewCommand::Ask {
                id,
                question,
                flagging,
                default,
                within,
                actor,
                no_doorbell,
            } => {
                let within_seconds = match within {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--within: {e}")))?,
                    ),
                    None => None,
                };
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_review_ask(
                    &writer,
                    &herdr,
                    &ReviewAskInput {
                        task_id: id,
                        reviewer_actor: resolve_actor(actor.as_deref()),
                        question: question.join(" "),
                        flagging,
                        default_action: default,
                        within_seconds,
                        session_token: read_session_token_env(),
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_review_ask_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            ReviewCommand::Verdict {
                id,
                eval,
                head,
                summary,
                later,
                weak,
                suggest,
                reason,
                actor,
                no_doorbell,
            } => {
                if !suggest.is_empty() && weak.is_none() {
                    return Err(DomainError::InvalidInput(
                        "--suggest requires --weak <why>".to_string(),
                    )
                    .into());
                }
                let raw = read_close_input(&eval)?;
                let evaluation = parse_evaluation_json(&raw)?;
                let weak_override = weak.map(|why| WeakCriteriaInput { why, suggest });
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_review_verdict(
                    &writer,
                    &cfg,
                    &herdr,
                    &ReviewVerdictInput {
                        task_id: id,
                        actor: resolve_actor(actor.as_deref()),
                        head_sha: head,
                        summary,
                        later_items: later,
                        reason: reason.unwrap_or_default(),
                        evaluation,
                        weak_override,
                        session_token: read_session_token_env(),
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_review_verdict_output(&out));
                }
                if out.verdict.close.closed {
                    Ok(ExitCode::SUCCESS)
                } else {
                    Ok(ExitCode::FAILURE)
                }
            }
            ReviewCommand::Status { id, all } => {
                let store = Store::connect_env().await?;
                if let Some(task_id) = id {
                    let lp = store.review_loop(&task_id).await?;
                    if as_json {
                        print_json(&lp)?;
                    } else {
                        print!("{}", render_review_loop_detail(&task_id, lp.as_ref()));
                    }
                } else {
                    let loops = store.list_review_loops(all).await?;
                    if as_json {
                        print_json(&loops)?;
                    } else {
                        print!("{}", render_review_loop_summaries(&loops));
                    }
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Msg { action } => match action {
            MsgCommand::Send {
                to,
                text,
                from_task,
                actor,
                urgent,
                no_doorbell,
            } => {
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_send_tell(
                    &writer,
                    &herdr,
                    &SendTellInput {
                        to_task_id: to,
                        from_task_id: resolve_optional_from_task(from_task.as_deref()),
                        from_actor: resolve_actor(actor.as_deref()),
                        body: text.join(" "),
                        urgent,
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Ask {
                to,
                question,
                default,
                within,
                from_task,
                actor,
                urgent,
                no_doorbell,
            } => {
                let within_seconds = match within {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--within: {e}")))?,
                    ),
                    None => None,
                };
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_ask_question(
                    &writer,
                    &herdr,
                    &AskQuestionInput {
                        to_task_id: to,
                        from_task_id: resolve_optional_from_task(from_task.as_deref()),
                        from_actor: resolve_actor(actor.as_deref()),
                        question: question.join(" "),
                        default_action: default,
                        within_seconds,
                        urgent,
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Propose {
                to,
                proposal,
                at,
                default,
                within,
                from_task,
                actor,
                urgent,
                no_doorbell,
            } => {
                let within_seconds = match within {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--within: {e}")))?,
                    ),
                    None => None,
                };
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_propose_interface(
                    &writer,
                    &herdr,
                    &InterfaceProposalInput {
                        to_task_id: to,
                        from_task_id: resolve_optional_from_task(from_task.as_deref()),
                        from_actor: resolve_actor(actor.as_deref()),
                        proposal: proposal.join(" "),
                        location: at,
                        default_action: default,
                        within_seconds,
                        urgent,
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Answer {
                id,
                answer,
                actor,
                urgent,
                no_doorbell,
            } => {
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_answer_message(
                    &writer,
                    &herdr,
                    &AnswerMessageInput {
                        message_id: id,
                        actor: resolve_actor(actor.as_deref()),
                        answer: answer.join(" "),
                        urgent,
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Ack { id, actor } => {
                let writer = connect_writer_for_cli().await?;
                let msg = writer
                    .ack_message(&id, &resolve_actor(actor.as_deref()), None)
                    .await?;
                if as_json {
                    print_json(&msg)?;
                } else {
                    print!("{}", render_message_detail(&msg));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Broadcast {
                plan,
                text,
                ttl,
                from_task,
                actor,
                urgent,
                doorbell,
            } => {
                let ttl_seconds = match ttl {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_broadcast(
                    &writer,
                    &herdr,
                    &BroadcastInput {
                        plan_task_id: plan,
                        from_task_id: resolve_optional_from_task(from_task.as_deref()),
                        from_actor: resolve_actor(actor.as_deref()),
                        body: text.join(" "),
                        ttl_seconds,
                        urgent,
                        now: None,
                    },
                    doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Withdraw { id, actor } => {
                let writer = connect_writer_for_cli().await?;
                let msg = writer
                    .withdraw_message(&id, &resolve_actor(actor.as_deref()), None)
                    .await?;
                if as_json {
                    print_json(&msg)?;
                } else {
                    print!("{}", render_message_detail(&msg));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Claim {
                path,
                why,
                task,
                ttl,
                actor,
            } => {
                let holder_task = resolve_lease_task(task.as_deref())?;
                let ttl_seconds = match ttl {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let writer = connect_writer_for_cli().await?;
                let res = execute_claim_file(
                    &writer,
                    &FileClaimInput {
                        task_id: holder_task,
                        path,
                        why,
                        ttl_seconds,
                        actor: resolve_actor(actor.as_deref()),
                        now: None,
                    },
                )
                .await?;
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_file_claim_result(&res, false));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::ReleaseClaim {
                target,
                task,
                actor,
            } => {
                let holder_task = resolve_lease_task(task.as_deref())?;
                let writer = connect_writer_for_cli().await?;
                let res = execute_release_file_claim(
                    &writer,
                    &ReleaseFileClaimInput {
                        target,
                        task_id: holder_task,
                        actor: resolve_actor(actor.as_deref()),
                        now: None,
                    },
                )
                .await?;
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_file_claim_result(&res, true));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Handoff {
                to,
                summary,
                proven,
                unproven,
                stopped,
                branch,
                head,
                worktree,
                capture,
                failing_tests,
                receipts,
                within,
                from_task,
                actor,
                urgent,
                no_doorbell,
            } => {
                let within_seconds = match within {
                    Some(raw) => Some(
                        parse_duration_seconds(&raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--within: {e}")))?,
                    ),
                    None => None,
                };
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let resolved_from_task = resolve_optional_from_task(from_task.as_deref());

                let mut checkpoint: Option<HandoffCheckpoint> = if capture {
                    let probe_dir = worktree
                        .as_deref()
                        .map(PathBuf::from)
                        .filter(|p| p.is_dir())
                        .or_else(|| std::env::current_dir().ok());
                    if let Some(dir) = probe_dir {
                        Some(capture_handoff_git_snapshot_async(dir).await?)
                    } else {
                        Some(HandoffCheckpoint::default())
                    }
                } else {
                    None
                };

                if !failing_tests.is_empty() || !receipts.is_empty() {
                    let cp = checkpoint.get_or_insert_with(HandoffCheckpoint::default);
                    cp.failing_tests = failing_tests
                        .into_iter()
                        .map(|s| s.trim().to_string())
                        .filter(|s| !s.is_empty())
                        .collect();
                    cp.receipt_ids = receipts
                        .into_iter()
                        .map(|s| s.trim().to_string())
                        .filter(|s| !s.is_empty())
                        .collect();
                }

                let out = execute_handoff(
                    &writer,
                    &herdr,
                    &HandoffInput {
                        to_task_id: to,
                        from_task_id: resolved_from_task,
                        from_actor: resolve_actor(actor.as_deref()),
                        summary: summary.join(" "),
                        proven,
                        unproven,
                        stopped_at: stopped,
                        branch,
                        head_sha: head,
                        worktree_path: worktree,
                        checkpoint,
                        within_seconds,
                        urgent,
                        now: None,
                    },
                    !no_doorbell,
                )
                .await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_message_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Pickup { id, task, actor } => {
                let claiming_task = resolve_lease_task(task.as_deref())?;
                let writer = connect_writer_for_cli().await?;
                let msg = execute_pickup_handoff(
                    &writer,
                    &PickupHandoffInput {
                        message_id: id,
                        task_id: claiming_task,
                        actor: resolve_actor(actor.as_deref()),
                        now: None,
                    },
                )
                .await?;
                if as_json {
                    print_json(&msg)?;
                } else {
                    print!("{}", render_message_detail(&msg));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Show { id } => {
                let store = Store::connect_env().await?;
                let msg = store.get_message(&id).await?;
                if as_json {
                    print_json(&msg)?;
                } else {
                    print!("{}", render_message_detail(&msg));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::List {
                task,
                kind,
                all,
                limit,
            } => {
                let store = Store::connect_env().await?;
                let msgs = store
                    .list_messages(task.as_deref(), kind.as_deref(), all, limit)
                    .await?;
                if as_json {
                    print_json(&msgs)?;
                } else {
                    print!("{}", render_messages_list(&msgs));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Settle { task } => {
                let writer = connect_writer_for_cli().await?;
                let report = writer.settle_messages(task.as_deref(), None).await?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_settle_report(&report));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Drain {
                task,
                urgent_only,
                actor,
            } => {
                let task_id = resolve_lease_task(task.as_deref())?;
                let caller_actor = actor
                    .or_else(|| std::env::var("QUARTERMASTER_ACTOR").ok())
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty());
                let state_dir = default_state_dir().ok();
                let before = state_dir
                    .as_deref()
                    .and_then(|d| read_inbox_dirty_snapshot(d, &task_id));
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .drain_hook_messages(
                        &task_id,
                        caller_actor.as_deref(),
                        urgent_only,
                        "cli",
                        "drain",
                        None,
                    )
                    .await?;
                if let Some(ref dir) = state_dir {
                    sync_inbox_dirty_after_drain(dir, &task_id, before.as_ref(), &res);
                }
                if as_json {
                    print_json(&res)?;
                } else {
                    print!("{}", render_steer_drain_result(&res));
                }
                Ok(ExitCode::SUCCESS)
            }
            MsgCommand::Hook {
                client,
                event,
                task,
                actor,
            } => {
                let mut stdin_raw = String::new();
                if !io::stdin().is_terminal() {
                    let mut buf = Vec::new();
                    let _ = io::stdin().take(65_536).read_to_end(&mut buf);
                    stdin_raw = String::from_utf8_lossy(&buf).into_owned();
                }
                let client = HookClient::parse(&client)?;
                let event = HookEvent::parse(&event)?;
                let resolved_task = task
                    .or_else(|| std::env::var(QM_WORKER_TASK_ENV).ok())
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty());
                let resolved_actor = actor
                    .or_else(|| std::env::var("QUARTERMASTER_ACTOR").ok())
                    .map(|s| s.trim().to_string())
                    .filter(|s| !s.is_empty());
                let state_dir = match default_state_dir() {
                    Ok(dir) => dir,
                    Err(_) => {
                        let out = qm_store::render_hook_noop(client, event);
                        if let Some(stdout) = out.stdout {
                            println!("{stdout}");
                        }
                        return Ok(ExitCode::SUCCESS);
                    }
                };
                let loop_guard_cfg = load_optional_config()
                    .ok()
                    .and_then(|c| c.loop_guard)
                    .map(|s| s.to_config())
                    .unwrap_or_default();
                let out = execute_msg_hook_with_options(
                    client,
                    event,
                    resolved_task.as_deref(),
                    resolved_actor.as_deref(),
                    &state_dir,
                    &stdin_raw,
                    &loop_guard_cfg,
                    None,
                )
                .await;
                if let Some(stdout) = out.stdout {
                    println!("{stdout}");
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Herdr { action } => match action {
            HerdrCommand::Sync { dry_run } => {
                let cfg = load_optional_config()?;
                let store = Store::connect_env().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let report = execute_herdr_sync(&store, &herdr, dry_run).await?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_herdr_sync_report(&report));
                }
                if report.failed > 0 {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            }
            HerdrCommand::Sort { mode } => {
                let parsed = HerdrSortMode::parse(&mode)?;
                let cfg = load_optional_config()?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let out = execute_herdr_sort(&herdr, parsed).await?;
                if as_json {
                    print_json(&out)?;
                } else {
                    print!("{}", render_herdr_sort_output(&out));
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Reconcile {
            once: _,
            watch,
            dry_run,
            concurrency,
            action_timeout,
            poll_interval,
            debounce_ms,
            max_passes,
            idle_grace,
            reviewer_role,
            agent,
            model,
            notes_limit,
            actor,
        } => {
            if notes_limit < 0 {
                return Err(DomainError::InvalidInput(
                    "--notes-limit must be non-negative".to_string(),
                )
                .into());
            }
            let cfg = load_optional_config()?;
            let state_dir = default_state_dir()?;
            let resolved_idle_grace = match idle_grace.as_deref() {
                Some(raw) => parse_cleanup_idle_grace(raw)
                    .map_err(|e| DomainError::InvalidInput(format!("--idle-grace: {e}")))?,
                None => cfg.cleanup_idle_grace()?,
            };
            let resolved_action_timeout = match action_timeout.as_deref() {
                Some(raw) => Duration::from_secs(
                    parse_duration_seconds(raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--action-timeout: {e}")))?
                        .max(1) as u64,
                ),
                None => DEFAULT_RECONCILE_ACTION_TIMEOUT,
            };
            let resolved_poll_interval = match poll_interval.as_deref() {
                Some(raw) => Duration::from_secs(
                    parse_duration_seconds(raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--poll-interval: {e}")))?
                        .max(1) as u64,
                ),
                None => DEFAULT_WATCH_POLL_INTERVAL,
            };
            let resolved_actor = actor
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .unwrap_or_else(|| "reconcile".to_string());

            let reconcile_cfg = ReconcileConfig {
                dry_run,
                actor: resolved_actor,
                concurrency,
                action_timeout: resolved_action_timeout,
                idle_grace: resolved_idle_grace,
                reviewer_role: reviewer_role.unwrap_or_else(|| DEFAULT_REVIEWER_ROLE.to_string()),
                agent_kind: agent,
                model,
                notes_limit,
            };

            let writer = connect_writer_for_cli().await?;
            let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());

            if watch {
                let watch_cfg = WatchConfig {
                    poll_interval: resolved_poll_interval,
                    debounce: Duration::from_millis(debounce_ms),
                    max_passes,
                };
                let reports = execute_reconcile_watch(
                    &writer,
                    &cfg,
                    state_dir,
                    &herdr,
                    &reconcile_cfg,
                    &watch_cfg,
                    |pass| {
                        if as_json {
                            if let Ok(line) = serde_json::to_string(pass) {
                                println!("{line}");
                            }
                        } else {
                            print!("{}", render_reconcile_pass_report(pass));
                        }
                    },
                )
                .await?;
                let any_failed = reports.iter().any(|r| r.failed > 0 || r.timed_out > 0);
                if any_failed {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            } else {
                let report =
                    execute_reconcile_once(&writer, &cfg, state_dir, &herdr, &reconcile_cfg)
                        .await?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_reconcile_pass_report(&report));
                }
                if report.failed > 0 || report.timed_out > 0 {
                    Ok(ExitCode::FAILURE)
                } else {
                    Ok(ExitCode::SUCCESS)
                }
            }
        }

        Command::Decision { action } => match action {
            DecisionCommand::Answer {
                id,
                answer,
                actor,
                via,
            } => {
                let writer = connect_writer_for_cli().await?;
                let updated = writer
                    .answer_decision(&AnswerDecisionInput {
                        decision_id: id,
                        answer: answer.join(" "),
                        actor: resolve_actor(actor.as_deref()),
                        via,
                        now: None,
                    })
                    .await?;
                if as_json {
                    print_json(&updated)?;
                } else {
                    print!("{}", render_decision(&updated));
                }
                Ok(ExitCode::SUCCESS)
            }
            DecisionCommand::Withdraw {
                id,
                reason,
                actor,
                via,
            } => {
                let writer = connect_writer_for_cli().await?;
                let updated = writer
                    .withdraw_decision(&WithdrawDecisionInput {
                        decision_id: id,
                        reason,
                        actor: resolve_actor(actor.as_deref()),
                        via,
                        now: None,
                    })
                    .await?;
                if as_json {
                    print_json(&updated)?;
                } else {
                    print!("{}", render_decision(&updated));
                }
                Ok(ExitCode::SUCCESS)
            }
            DecisionCommand::Show { id } => {
                let store = Store::connect_env().await?;
                let dec = store.get_decision(&id).await?;
                if as_json {
                    print_json(&dec)?;
                } else {
                    print!("{}", render_decision(&dec));
                }
                Ok(ExitCode::SUCCESS)
            }
            DecisionCommand::List { task, all, limit } => {
                let store = Store::connect_env().await?;
                let list = store.list_decisions(all, task.as_deref(), limit).await?;
                if as_json {
                    print_json(&list)?;
                } else {
                    print!("{}", render_decisions_list(&list));
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Exec {
            task,
            receipt,
            head,
            gate_name,
            cwd,
            timeout,
            actor,
            argv,
        } => {
            let task_id = task
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .or_else(|| {
                    std::env::var(QM_WORKER_TASK_ENV)
                        .ok()
                        .map(|s| s.trim().to_string())
                        .filter(|s| !s.is_empty())
                });
            let resolved_cwd = match cwd {
                Some(p) => p,
                None => std::env::current_dir().map_err(|source| StoreError::Io {
                    path: PathBuf::from("."),
                    source,
                })?,
            };
            let resolved_timeout = match timeout.as_deref() {
                Some(raw) => Duration::from_secs(
                    parse_duration_seconds(raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--timeout: {e}")))?
                        .max(1) as u64,
                ),
                None => DEFAULT_EXEC_TIMEOUT,
            };
            let writer = if receipt {
                Some(connect_writer_for_cli().await?)
            } else {
                None
            };
            let out = execute_command_with_receipt(
                writer.as_ref(),
                &ExecReceiptRequest {
                    task_id,
                    argv,
                    cwd: resolved_cwd,
                    head_sha: head,
                    gate_name,
                    actor: resolve_actor(actor.as_deref()),
                    timeout: resolved_timeout,
                    record_receipt: receipt,
                },
            )
            .await
            .map_err(CliError::from)?;

            if as_json {
                print_json(&out)?;
            } else {
                if !out.stdout.is_empty() {
                    let _ = io::stdout().write_all(&out.stdout);
                }
                if !out.stderr.is_empty() {
                    let _ = io::stderr().write_all(&out.stderr);
                }
                eprint!("{}", render_exec_receipt_output(&out));
            }
            if out.passed {
                Ok(ExitCode::SUCCESS)
            } else {
                let code = u8::try_from(out.exit_code).unwrap_or(1);
                Ok(ExitCode::from(if code == 0 { 1 } else { code }))
            }
        }

        Command::Receipts {
            target,
            head,
            limit,
        } => {
            let store = Store::connect_env().await?;
            if is_valid_artifact_id(target.trim()) {
                let art = store.get_evidence_artifact(target.trim()).await?;
                if as_json {
                    print_json(&art)?;
                } else {
                    print!("{}", render_evidence_artifact_detail(&art));
                }
            } else {
                let list = store
                    .list_evidence_artifacts(&target, head.as_deref(), limit)
                    .await?;
                if as_json {
                    print_json(&list)?;
                } else {
                    print!("{}", render_evidence_artifacts_list(&target, &list));
                }
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Candidates { action } => match action {
            CandidatesCommand::Evaluate {
                id,
                reviewer_role,
                agent,
                model,
                no_dispatch,
                skip_gates,
                focus,
                notes_limit,
                actor,
            } => {
                let cfg = load_optional_config()?;
                let worktree_root = resolve_worktree_root(&cfg)?;
                let state_dir = default_state_dir()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let gate_runner = CommandGateRunner;
                let report = execute_candidate_evaluate_and_review(
                    &writer,
                    &cfg,
                    &worktree_root,
                    &herdr,
                    &gate_runner,
                    &CandidateEvaluateRequest {
                        task_id: id,
                        reviewer_role,
                        reviewer_agent: agent,
                        reviewer_model: model,
                        actor: resolve_actor(actor.as_deref()),
                        focus,
                        no_dispatch,
                        skip_gates,
                        notes_limit,
                        readiness: ReadinessPolicy::from_env(),
                        state_dir,
                    },
                    render_comparative_review_brief,
                )
                .await
                .map_err(CliError::from)?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_candidate_evaluate_report(&report));
                }
                Ok(if report.passing_count > 0 {
                    ExitCode::SUCCESS
                } else {
                    ExitCode::FAILURE
                })
            }
            CandidatesCommand::Select {
                id,
                candidate_id,
                reason,
                force,
                no_cleanup,
                actor,
            } => {
                let cfg = load_optional_config()?;
                let writer = connect_writer_for_cli().await?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let worktrees = GitCandidateWorktreePreparer;
                let report = execute_candidate_select_and_cleanup(
                    &writer,
                    &cfg,
                    &herdr,
                    &worktrees,
                    &SelectCandidateWinnerInput {
                        task_id: id,
                        candidate_id,
                        actor: resolve_actor(actor.as_deref()),
                        reason,
                        allow_unvalidated: force,
                        now: None,
                    },
                    !no_cleanup,
                )
                .await
                .map_err(CliError::from)?;
                if as_json {
                    print_json(&report)?;
                } else {
                    print!("{}", render_candidate_select_report(&report));
                }
                Ok(ExitCode::SUCCESS)
            }
            CandidatesCommand::Status { id, all, limit } => {
                let store = Store::connect_env().await?;
                if let Some(tid) = id {
                    let run = store.latest_candidate_run(&tid).await?;
                    match run {
                        Some(r) => {
                            if as_json {
                                print_json(&r)?;
                            } else {
                                print!("{}", render_candidate_run_detail(&r));
                            }
                        }
                        None => {
                            if as_json {
                                print_json(&serde_json::Value::Null)?;
                            } else {
                                println!("No candidate run found for {tid}.");
                            }
                        }
                    }
                } else {
                    let runs = store.list_candidate_runs(None, !all, limit).await?;
                    if as_json {
                        print_json(&runs)?;
                    } else {
                        print!("{}", render_candidate_runs_list(&runs));
                    }
                }
                Ok(ExitCode::SUCCESS)
            }
        },

        Command::Trace { id, format, output } => {
            let store = Store::connect_env().await?;
            let state_dir = default_state_dir()?;
            let trace = load_enriched_task_trace(&store, &state_dir, &id).await?;
            let fmt_lower = format.trim().to_ascii_lowercase();
            let rendered = match fmt_lower.as_str() {
                "jsonl" => render_trace_jsonl(&trace),
                "otel" | "otlp" => {
                    let v = render_trace_otel_json(&trace);
                    format!(
                        "{}\n",
                        serde_json::to_string_pretty(&v).unwrap_or_else(|_| "{}".to_string())
                    )
                }
                "json" => format!(
                    "{}\n",
                    serde_json::to_string_pretty(&trace).unwrap_or_else(|_| "{}".to_string())
                ),
                "text" if as_json => {
                    let v = render_trace_otel_json(&trace);
                    format!(
                        "{}\n",
                        serde_json::to_string_pretty(&v).unwrap_or_else(|_| "{}".to_string())
                    )
                }
                "text" => render_task_trace_text(&trace),
                other => {
                    return Err(DomainError::InvalidInput(format!(
                        "unsupported --format {other:?} (expected text, jsonl, otel, or json)"
                    ))
                    .into());
                }
            };
            if let Some(path) = output {
                fs::write(&path, rendered.as_bytes())
                    .map_err(|source| StoreError::Io { path, source })?;
            } else {
                print!("{rendered}");
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Eval {
            repo,
            since,
            limit,
            format,
        } => {
            let now = SystemTime::now();
            let since_ts = match since.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                Some(raw) => {
                    if let Ok(ts) = parse_rfc3339_utc(raw) {
                        Some(ts)
                    } else {
                        let secs = parse_duration_seconds(raw)
                            .map_err(|e| DomainError::InvalidInput(format!("--since: {e}")))?;
                        Some(
                            now.checked_sub(Duration::from_secs(secs.max(0) as u64))
                                .unwrap_or(SystemTime::UNIX_EPOCH),
                        )
                    }
                }
                None => None,
            };
            let store = Store::connect_env().await?;
            let state_dir = default_state_dir()?;
            let report =
                run_offline_replay_eval(&store, &state_dir, repo.as_deref(), since_ts, limit, now)
                    .await?;
            let fmt_lower = format.trim().to_ascii_lowercase();
            match fmt_lower.as_str() {
                "json" => print_json(&report)?,
                "jsonl" => {
                    for row in &report.tasks {
                        if let Ok(line) = serde_json::to_string(row) {
                            println!("{line}");
                        }
                    }
                }
                "text" if as_json => print_json(&report)?,
                "text" => print!("{}", render_replay_eval_report_text(&report)),
                other => {
                    return Err(DomainError::InvalidInput(format!(
                        "unsupported --format {other:?} (expected text, json, or jsonl)"
                    ))
                    .into());
                }
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Desk { action } => {
            desk::execute_desk_command(action, as_json)
                .await
                .map_err(|e| DomainError::InvalidInput(e.to_string()))?;
            Ok(ExitCode::SUCCESS)
        }

        Command::Draft { action } => {
            draft::execute_draft_command(action, as_json)
                .await
                .map_err(|e| DomainError::InvalidInput(e.to_string()))?;
            Ok(ExitCode::SUCCESS)
        }

        Command::Watch { action } => {
            watch::execute_watch_command(action, as_json)
                .await
                .map_err(|e| DomainError::InvalidInput(e.to_string()))?;
            Ok(ExitCode::SUCCESS)
        }

        Command::Memory { action } => {
            memory::execute_memory_command(action, as_json)
                .await
                .map_err(|e| DomainError::InvalidInput(e.to_string()))?;
            Ok(ExitCode::SUCCESS)
        }
    }
}

fn read_close_input(path: &str) -> Result<String, StoreError> {
    let limit = (MAX_CLOSE_INPUT_BYTES + 1) as u64;
    if path == "-" {
        let mut buf = Vec::new();
        io::stdin()
            .take(limit)
            .read_to_end(&mut buf)
            .map_err(|source| StoreError::Io {
                path: PathBuf::from("-"),
                source,
            })?;
        String::from_utf8(buf).map_err(|err| {
            DomainError::InvalidInput(format!("stdin is not valid UTF-8: {err}")).into()
        })
    } else {
        let path_buf = PathBuf::from(path);
        let file = fs::File::open(&path_buf).map_err(|source| StoreError::Io {
            path: path_buf.clone(),
            source,
        })?;
        let mut buf = Vec::new();
        file.take(limit)
            .read_to_end(&mut buf)
            .map_err(|source| StoreError::Io {
                path: path_buf.clone(),
                source,
            })?;
        String::from_utf8(buf).map_err(|err| {
            DomainError::InvalidInput(format!("{} is not valid UTF-8: {err}", path_buf.display()))
                .into()
        })
    }
}

async fn connect_writer_for_cli() -> Result<WriteStore, StoreError> {
    let cfg = ConnectConfig::from_env();
    if cfg.dbname != DEFAULT_PG_DB {
        eprintln!("target: socket={} db={}", cfg.host, cfg.dbname);
    }
    Store::connect_writer(cfg).await
}

async fn connect_writer_unchecked_for_cli() -> Result<WriteStore, StoreError> {
    let cfg = ConnectConfig::from_env();
    if cfg.dbname != DEFAULT_PG_DB {
        eprintln!("target: socket={} db={}", cfg.host, cfg.dbname);
    }
    WriteStore::connect_unchecked(cfg).await
}

fn load_optional_config() -> Result<QmConfig, StoreError> {
    let explicit_env = std::env::var(QM_CONFIG_ENV)
        .ok()
        .is_some_and(|v| !v.trim().is_empty());
    let path = match default_config_path() {
        Ok(p) => p,
        Err(_) if !explicit_env => return Ok(QmConfig::default()),
        Err(err) => return Err(err.into()),
    };
    if !path.exists() && !explicit_env {
        return Ok(QmConfig::default());
    }
    Ok(load_config_from_path(&path)?)
}

fn resolve_actor(explicit: Option<&str>) -> String {
    if let Some(a) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return a.to_string();
    }
    for key in ["QUARTERMASTER_ACTOR", "USER", "LOGNAME"] {
        if let Ok(val) = std::env::var(key) {
            let trimmed = val.trim();
            if !trimmed.is_empty() {
                return trimmed.to_string();
            }
        }
    }
    "unknown".to_string()
}

fn resolve_optional_from_task(explicit: Option<&str>) -> Option<String> {
    if let Some(t) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Some(t.to_string());
    }
    std::env::var(QM_WORKER_TASK_ENV)
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty())
}

fn resolve_lease_task(explicit: Option<&str>) -> Result<String, StoreError> {
    if let Some(t) = explicit.map(str::trim).filter(|s| !s.is_empty()) {
        return Ok(t.to_string());
    }
    if let Ok(val) = std::env::var("QUARTERMASTER_TASK") {
        let trimmed = val.trim();
        if !trimmed.is_empty() {
            return Ok(trimmed.to_string());
        }
    }
    Err(
        DomainError::InvalidInput("lease requires --task <id> (or QUARTERMASTER_TASK)".to_string())
            .into(),
    )
}

fn split_csv_args(raw: &[String]) -> Vec<String> {
    let mut out = Vec::new();
    for item in raw {
        for part in item.split(',') {
            let trimmed = part.trim();
            if !trimmed.is_empty() {
                out.push(trimmed.to_string());
            }
        }
    }
    out
}

fn parse_priority(raw: &str) -> Result<i32, StoreError> {
    let trimmed = raw.trim();
    let digits = trimmed
        .strip_prefix('P')
        .or_else(|| trimmed.strip_prefix('p'))
        .unwrap_or(trimmed);
    let p: i32 = digits
        .parse()
        .map_err(|_| DomainError::InvalidInput(format!("priority {raw:?} (want 0-4 or P0-P4)")))?;
    if !(0..=4).contains(&p) {
        return Err(
            DomainError::InvalidInput(format!("priority {raw:?} (want 0-4 or P0-P4)")).into(),
        );
    }
    Ok(p)
}

fn build_task_filter(
    status: Option<String>,
    repo: Option<String>,
    limit: Option<i64>,
) -> Result<TaskListFilter, StoreError> {
    if let Some(lim) = limit {
        if lim < 0 {
            return Err(
                DomainError::InvalidInput("--limit must be non-negative".to_string()).into(),
            );
        }
    }
    let repo = repo
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);

    match status.as_deref().map(str::trim) {
        None | Some("") => Ok(TaskListFilter {
            status: None,
            repo,
            include_closed: false,
            limit,
        }),
        Some("all") => Ok(TaskListFilter {
            status: None,
            repo,
            include_closed: true,
            limit,
        }),
        Some("paused") => Err(DomainError::PausedRemoved.into()),
        Some(other) => {
            if !is_valid_task_status(other) {
                return Err(DomainError::InvalidStatus(other.to_string()).into());
            }
            Ok(TaskListFilter {
                status: Some(other.to_string()),
                repo,
                include_closed: other == "closed",
                limit,
            })
        }
    }
}

fn read_session_token_env() -> Option<String> {
    std::env::var(QM_SESSION_TOKEN_ENV)
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty())
}

async fn resolve_git_head_for_submit(
    writer: &WriteStore,
    task_id: &str,
) -> Result<String, CliError> {
    let mut candidates: Vec<PathBuf> = Vec::new();
    if let Ok(Some(disp)) = writer
        .latest_dispatch_by_mode(task_id, DispatchMode::Work)
        .await
    {
        let p = PathBuf::from(&disp.worktree_path);
        if p.is_dir() {
            candidates.push(p);
        }
    }
    if let Ok(cwd) = std::env::current_dir() {
        candidates.push(cwd);
    }
    for dir in candidates {
        if let Ok(out) = std::process::Command::new("git")
            .arg("-C")
            .arg(&dir)
            .args(["rev-parse", "HEAD"])
            .output()
        {
            if out.status.success() {
                let sha = String::from_utf8_lossy(&out.stdout)
                    .trim()
                    .to_ascii_lowercase();
                if is_valid_head_sha(&sha) {
                    return Ok(sha);
                }
            }
        }
    }
    Err(DomainError::InvalidInput(
        "submit requires --head <40-char git SHA> (could not auto-resolve HEAD from task worktree or current directory)".to_string(),
    )
    .into())
}

fn print_json<T: Serialize>(value: &T) -> Result<(), StoreError> {
    let serialized = serde_json::to_string_pretty(value)
        .map_err(|err| DomainError::InvalidInput(format!("failed to serialize json: {err}")))?;
    println!("{serialized}");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn build_task_filter_handles_default_all_repo_and_invalid() {
        let default_f = build_task_filter(None, Some("backend".to_string()), Some(10)).unwrap();
        assert_eq!(default_f.status, None);
        assert_eq!(default_f.repo.as_deref(), Some("backend"));
        assert!(!default_f.include_closed);
        assert_eq!(default_f.limit, Some(10));

        let all_f = build_task_filter(Some("all".to_string()), None, None).unwrap();
        assert_eq!(all_f.status, None);
        assert!(all_f.include_closed);

        let closed_f = build_task_filter(Some("closed".to_string()), None, Some(5)).unwrap();
        assert_eq!(closed_f.status.as_deref(), Some("closed"));
        assert!(closed_f.include_closed);

        assert!(build_task_filter(Some("paused".to_string()), None, None).is_err());
        assert!(build_task_filter(Some("bogus".to_string()), None, None).is_err());
        assert!(build_task_filter(None, None, Some(-1)).is_err());
    }

    #[test]
    fn parse_priority_accepts_digits_and_p_prefix() {
        assert_eq!(parse_priority("0").unwrap(), 0);
        assert_eq!(parse_priority("P1").unwrap(), 1);
        assert_eq!(parse_priority("p4").unwrap(), 4);
        assert!(parse_priority("5").is_err());
        assert!(parse_priority("-1").is_err());
        assert!(parse_priority("high").is_err());
    }
}
