//! Rust Quartermaster CLI (`quartermaster-rs`).
//!
//! Backed by the clean-slate Rust-owned `qm` Postgres schema (v1). Read
//! commands stay on forced read-only sessions ([`Store`]); write commands open
//! an explicit [`WriteStore`] gated by the strangler-period live-write guard.

mod dispatch;
mod render;

use std::fs;
use std::io::{self, Read};
use std::path::PathBuf;
use std::process::ExitCode;
use std::time::SystemTime;

use clap::{Parser, Subcommand};
use dispatch::{execute_dispatch, execute_focus, CliError, DispatchRequest, GitWorktreePreparer};
use qm_herdr::SocketHerdrBackend;
use qm_store::{
    build_evaluation_skeleton, check_config, check_live_write_guard, default_config_path,
    default_schedules_dir, is_valid_task_status, load_config_from_path, parse_attestation_json,
    parse_duration_seconds, parse_evaluation_json, parse_timestamp_or_duration,
    resolve_worktree_root, validate_writable_status, AttestCloseInput, ClaimTaskInput,
    ConnectConfig, CreateTaskInput, DispatchMode, DomainError, EvaluateCloseInput,
    LeaseAcquireInput, LeaseReleaseInput, LeaseRenewInput, OperatorCloseInput, QmConfig,
    SetHoldInput, Store, StoreError, TaskListFilter, UnclaimTaskInput, WeakCriteriaCloseInput,
    WeakCriteriaInput, WorkerIdentity, WriteStore, DEFAULT_PG_DB, DEFAULT_PRIME_NOTES_LIMIT,
    MAX_CLOSE_INPUT_BYTES, QM_CONFIG_ENV, QM_WORKER_TASK_ENV,
};
use render::{
    build_workflow_prime, render_added_note, render_catchup, render_claimed, render_close_result,
    render_created_task, render_dep_change, render_dispatch_output, render_doctor, render_events,
    render_focus_output, render_hold_clear, render_hold_set, render_hold_show, render_holds,
    render_import, render_init, render_label_change, render_lease_line, render_lease_result,
    render_leases, render_prime, render_schedules, render_status_change, render_task_detail,
    render_tasks, render_unclaimed, render_verification_state, render_verify_prime,
    render_workflow_prime, DepChangeOutput, DoctorConnection, DoctorReport, HoldClearOutput,
    LabelChangeOutput, TaskClaimOutput, TaskStatusOutput,
};
use serde::Serialize;

const DEFAULT_NOTES_LIMIT: i64 = 20;
const DEFAULT_EVENTS_LIMIT: i64 = 50;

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
    /// List configured schedules alongside run state from qm.schedule_runs
    Schedules,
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
    },
    /// Resolve a task to its recorded Herdr dispatch and focus it (with --json, reports without focusing)
    Focus {
        /// Task identifier
        id: String,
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

        Command::Schedules => {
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

        Command::Status { id, status, actor } => {
            let validated = validate_writable_status(&status)?;
            let actor = resolve_actor(actor.as_deref());
            let writer = connect_writer_for_cli().await?;
            let updated = writer.set_status(&id, validated, &actor).await?;
            let out = TaskStatusOutput {
                id: updated.id,
                status: updated.status,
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
                status: updated.status,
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
                status: updated.status,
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

            // Enforce the live-write guard before reading files/stdin or connecting.
            check_live_write_guard(&ConnectConfig::from_env())?;

            let actor = resolve_actor(actor.as_deref());
            let reason = reason.unwrap_or_default();

            let res = if by_operator {
                if reason.trim().is_empty() {
                    return Err(DomainError::InvalidInput(
                        "--by-operator requires a non-empty --reason".to_string(),
                    )
                    .into());
                }
                let writer = connect_writer_for_cli().await?;
                writer
                    .close_by_operator(&OperatorCloseInput {
                        task_id: id,
                        actor,
                        reason,
                        now: None,
                    })
                    .await?
            } else if let Some(attest_path) = attest {
                let caller_worker_task = std::env::var(QM_WORKER_TASK_ENV)
                    .ok()
                    .map(|v| v.trim().to_string())
                    .filter(|v| !v.is_empty());
                let raw = read_close_input(&attest_path)?;
                let attestation = parse_attestation_json(&raw)?;
                let writer = connect_writer_for_cli().await?;
                writer
                    .attest_close(&AttestCloseInput {
                        task_id: id,
                        actor,
                        reason,
                        attestation,
                        caller_worker_task,
                        now: None,
                    })
                    .await?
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
                writer
                    .evaluate_close(&EvaluateCloseInput {
                        task_id: id,
                        actor,
                        reason,
                        evaluation,
                        now: None,
                    })
                    .await?
            } else {
                let why = weak.expect("checked above");
                let writer = connect_writer_for_cli().await?;
                writer
                    .record_weak_criteria(&WeakCriteriaCloseInput {
                        task_id: id,
                        actor,
                        reason,
                        weak: WeakCriteriaInput { why, suggest },
                        now: None,
                    })
                    .await?
            };

            if as_json {
                print_json(&res)?;
            } else {
                print!("{}", render_close_result(&res));
            }
            if res.closed {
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
            let data = store
                .task_prime_data(&task_id, notes_limit, worker_task_env.as_deref())
                .await?;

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
                print!("{}", render_prime(&data));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Dispatch {
            id,
            agent,
            model,
            verify,
            focus,
            actor,
            ttl,
            notes_limit,
        } => {
            // Enforce the live-write guard before reading config, git, or Herdr.
            check_live_write_guard(&ConnectConfig::from_env())?;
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
            let worktrees = GitWorktreePreparer;
            let out = execute_dispatch(
                &writer,
                &cfg,
                &worktree_root,
                &herdr,
                &worktrees,
                &DispatchRequest {
                    task_id: id,
                    agent_kind: agent,
                    model,
                    mode: if verify {
                        DispatchMode::Verify
                    } else {
                        DispatchMode::Work
                    },
                    focus,
                    actor,
                    ttl_seconds,
                    notes_limit,
                },
            )
            .await?;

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
    // Strangler-period guard: refuses QM_PG_DB=quartermaster unless
    // QM_ALLOW_LIVE_WRITES=1 is set. Comes out at cutover (phase 6).
    check_live_write_guard(&cfg)?;
    if cfg.dbname != DEFAULT_PG_DB {
        eprintln!("target: socket={} db={}", cfg.host, cfg.dbname);
    }
    Store::connect_writer(cfg).await
}

async fn connect_writer_unchecked_for_cli() -> Result<WriteStore, StoreError> {
    let cfg = ConnectConfig::from_env();
    // Strangler-period guard: refuses QM_PG_DB=quartermaster unless
    // QM_ALLOW_LIVE_WRITES=1 is set. Comes out at cutover (phase 6).
    check_live_write_guard(&cfg)?;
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
