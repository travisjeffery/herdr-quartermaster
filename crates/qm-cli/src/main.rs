//! Rust Quartermaster CLI (`quartermaster-rs`).
//!
//! Designed fresh for the Herdr/harness workflow against the existing
//! Quartermaster Postgres store. Read commands stay on forced read-only
//! sessions ([`Store`]); write commands open an explicit [`WriteStore`] gated
//! by the strangler-period live-write guard.

mod render;

use std::process::ExitCode;

use clap::{Parser, Subcommand};
use qm_store::{
    check_config, check_live_write_guard, default_config_path, default_schedules_dir,
    parse_duration_seconds, repo_key_from_labels, ConnectConfig, CreateTaskInput,
    LeaseAcquireInput, LeaseActor, LeaseReleaseInput, LeaseRenewInput, QmConfig, SetTaskHoldInput,
    Store, StoreError, TaskListFilter, WriteStore, DEFAULT_PG_DB, QM_CONFIG_ENV,
};
use render::{
    render_added_note, render_catchup, render_claimed, render_created_task, render_dep_change,
    render_doctor, render_hold_clear, render_hold_set, render_hold_show, render_holds,
    render_label_change, render_lease_line, render_lease_result, render_leases, render_schedules,
    render_status_change, render_task_detail, render_tasks, render_unclaimed, DepChangeOutput,
    DoctorConnection, DoctorReport, HoldClearOutput, LabelChangeOutput, TaskStatusOutput,
};
use serde::Serialize;

const DEFAULT_NOTES_LIMIT: i64 = 20;

#[derive(Debug, Parser)]
#[command(
    name = "quartermaster-rs",
    about = "Quartermaster CLI backed by the Postgres store",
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
    /// List tasks (non-closed by default)
    Tasks {
        /// Filter by status (open, in_progress, blocked, needs_me, paused, closed, or all)
        #[arg(long)]
        status: Option<String>,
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
    /// Show operator catch-up summary: status counts, needs-you queue, recently closed
    Catchup,
    /// List configured schedules alongside run state from qm_core.schedule_runs
    Schedules,
    /// Check store connectivity, schema version, counts, config parsing, and plan digests
    Doctor,

    /// Create a new open task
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
        /// Parent task ID
        #[arg(long)]
        parent: Option<String>,
        /// Initial assignee
        #[arg(short = 'a', long)]
        assignee: Option<String>,
        /// Labels (repeatable or comma-separated)
        #[arg(short = 'l', long = "label")]
        labels: Vec<String>,
        /// Blocking dependency task IDs (repeatable or comma-separated)
        #[arg(long = "dep")]
        deps: Vec<String>,
        /// Repository key (adds repo:<key> label and drives default ID prefix)
        #[arg(long)]
        repo: Option<String>,
        /// Explicit ID prefix override
        #[arg(long)]
        prefix: Option<String>,
        /// Explicit exact task ID (top-level tasks only; fails on collision)
        #[arg(long)]
        id: Option<String>,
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
    /// Change a task's status (open, in_progress, blocked, needs_me, paused; refuses closed)
    Status {
        /// Task identifier
        id: String,
        /// New status
        status: String,
    },
    /// Atomically claim a task (assigns actor and moves to in_progress)
    Claim {
        /// Task identifier
        id: String,
        /// Actor claiming the task (default: $QUARTERMASTER_ACTOR or OS user)
        #[arg(long)]
        actor: Option<String>,
    },
    /// Release a task claim (clears assignee and returns to open)
    Unclaim {
        /// Task identifier
        id: String,
    },
    /// Manage task labels
    Label {
        #[command(subcommand)]
        action: LabelCommand,
    },
    /// Manage task dependencies
    Dep {
        #[command(subcommand)]
        action: DepCommand,
    },
    /// Manage task holds (separate from task status)
    Hold {
        #[command(subcommand)]
        action: HoldCommand,
    },
    /// Manage step-scoped resource leases with monotonic fencing tokens
    Lease {
        #[command(subcommand)]
        action: LeaseCommand,
    },
}

#[derive(Debug, Subcommand)]
enum LabelCommand {
    /// Add one or more labels to a task
    Add {
        id: String,
        #[arg(required = true, num_args = 1..)]
        labels: Vec<String>,
    },
    /// Remove one or more labels from a task
    #[command(visible_alias = "rm")]
    Remove {
        id: String,
        #[arg(required = true, num_args = 1..)]
        labels: Vec<String>,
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
        /// Dependency type: blocks (default), parent-child, related, discovered-from
        #[arg(short = 't', long = "type")]
        dep_type: Option<String>,
    },
    /// Remove a dependency edge
    #[command(visible_alias = "rm")]
    Remove {
        id: String,
        depends_on: String,
        /// Optional dependency type filter (omit to remove all matching types)
        #[arg(short = 't', long = "type")]
        dep_type: Option<String>,
    },
}

#[derive(Debug, Subcommand)]
enum HoldCommand {
    /// Place or update a hold on a task
    Set {
        id: String,
        #[arg(long, default_value = "", allow_hyphen_values = true)]
        reason: String,
        #[arg(long)]
        actor: Option<String>,
    },
    /// Clear any active hold on a task
    Clear { id: String },
    /// Show active hold for one task (read-only)
    Show { id: String },
    /// List all active task holds (read-only)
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

async fn run(cli: Cli) -> Result<ExitCode, StoreError> {
    let as_json = cli.json;
    match cli.command {
        Command::Tasks { status, limit } => {
            let filter = build_task_filter(status, limit)?;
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
        Command::Doctor => {
            let store = Store::connect_unchecked_env().await?;
            let read_only = store.is_read_only().await?;
            let schema = store.schema_status().await?;
            let counts = store.table_counts().await?;
            let config = check_config(None);
            let digest_check = store.verify_execution_plan_digests().await?;

            let ok = schema.is_supported() && config.ok && digest_check.ok();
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
                digest_check,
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
            parent,
            assignee,
            labels,
            deps,
            repo,
            prefix,
            id,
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
                    return Err(StoreError::InvalidInput(
                        "--repo needs a [repos] key".to_string(),
                    ));
                }
                if !cfg.repos.is_empty() && !cfg.repos.contains_key(repo_key) {
                    return Err(StoreError::InvalidInput(format!(
                        "--repo {repo_key:?} is not a configured [repos] key"
                    )));
                }
            }

            let effective_repo = repo
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
                .or_else(|| repo_key_from_labels(&split_labels));
            let resolved_prefix =
                cfg.resolve_task_id_prefix(prefix.as_deref(), effective_repo.as_deref());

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
                    parent,
                    assignee,
                    labels: split_labels,
                    repo,
                    blocked_by: split_deps,
                    defer_until: None,
                    id_prefix: resolved_prefix,
                    default_repo_key: cfg.default_repo_key(),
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

        Command::Status { id, status } => {
            let trimmed = status.trim();
            if trimmed == "closed" {
                return Err(StoreError::CloseNotSupported);
            }
            if !qm_store::is_valid_task_status(trimmed) {
                return Err(StoreError::InvalidStatus(trimmed.to_string()));
            }
            let writer = connect_writer_for_cli().await?;
            let updated = writer.set_status(&id, trimmed).await?;
            let out = TaskStatusOutput {
                id: updated.id,
                status: updated.status,
                assignee: updated.assignee,
                updated_at: updated.updated_at,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_status_change(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Claim { id, actor } => {
            let actor = resolve_actor(actor.as_deref());
            let writer = connect_writer_for_cli().await?;
            let updated = writer.claim_task(&id, &actor).await?;
            let out = TaskStatusOutput {
                id: updated.id,
                status: updated.status,
                assignee: updated.assignee,
                updated_at: updated.updated_at,
            };
            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_claimed(&out));
            }
            Ok(ExitCode::SUCCESS)
        }

        Command::Unclaim { id } => {
            let writer = connect_writer_for_cli().await?;
            let updated = writer.unclaim_task(&id).await?;
            let out = TaskStatusOutput {
                id: updated.id,
                status: updated.status,
                assignee: updated.assignee,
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
            LabelCommand::Add { id, labels } => {
                let labels = split_csv_args(&labels);
                let writer = connect_writer_for_cli().await?;
                let current_labels = writer.set_labels(&id, &labels, true).await?;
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
            LabelCommand::Remove { id, labels } => {
                let labels = split_csv_args(&labels);
                let writer = connect_writer_for_cli().await?;
                let current_labels = writer.set_labels(&id, &labels, false).await?;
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
            } => {
                let writer = connect_writer_for_cli().await?;
                writer
                    .add_dep(&id, &depends_on, dep_type.as_deref())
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
            } => {
                let writer = connect_writer_for_cli().await?;
                writer
                    .remove_dep(&id, &depends_on, dep_type.as_deref())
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
            HoldCommand::Set { id, reason, actor } => {
                let by_actor = resolve_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let hold = writer
                    .set_task_hold(&SetTaskHoldInput {
                        task_id: id,
                        job_id: None,
                        reason,
                        by_actor,
                        at: None,
                    })
                    .await?;
                if as_json {
                    print_json(&hold)?;
                } else {
                    print!("{}", render_hold_set(&hold));
                }
                Ok(ExitCode::SUCCESS)
            }
            HoldCommand::Clear { id } => {
                let writer = connect_writer_for_cli().await?;
                let cleared = writer.clear_task_hold(&id).await?;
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
                let hold = store.get_task_hold(&id).await?;
                if as_json {
                    print_json(&hold)?;
                } else {
                    print!("{}", render_hold_show(&id, hold.as_ref()));
                }
                Ok(ExitCode::SUCCESS)
            }
            HoldCommand::List => {
                let store = Store::connect_env().await?;
                let holds = store.list_task_holds().await?;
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
                            .map_err(|e| StoreError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let by = resolve_lease_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .acquire_lease(&LeaseAcquireInput {
                        resource,
                        task: holder_task,
                        ttl_seconds,
                        purpose,
                        key,
                        by: Some(by),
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
                            .map_err(|e| StoreError::InvalidInput(format!("--ttl: {e}")))?,
                    ),
                    None => None,
                };
                let by = resolve_lease_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .renew_lease(&LeaseRenewInput {
                        lease_id,
                        task: holder_task,
                        ttl_seconds,
                        by: Some(by),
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
                let by = resolve_lease_actor(actor.as_deref());
                let writer = connect_writer_for_cli().await?;
                let res = writer
                    .release_lease(&LeaseReleaseInput {
                        lease_id,
                        task: holder_task,
                        by: Some(by),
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
    }
}

/// Connects a write-capable store after enforcing the strangler-period live
/// database guard and printing the target `(socket, db)` to stderr whenever
/// `QM_PG_DB` is not the default database.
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
    Ok(QmConfig::load_from_path(&path)?)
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
    for key in ["QUARTERMASTER_TASK", "QUARTERMASTER_BEAD"] {
        if let Ok(val) = std::env::var(key) {
            let trimmed = val.trim();
            if !trimmed.is_empty() {
                return Ok(trimmed.to_string());
            }
        }
    }
    Err(StoreError::InvalidInput(
        "lease requires --task <id> (or QUARTERMASTER_TASK)".to_string(),
    ))
}

fn resolve_lease_actor(explicit: Option<&str>) -> LeaseActor {
    let name = resolve_actor(explicit);
    let worker_task = ["QUARTERMASTER_TASK", "QUARTERMASTER_BEAD"]
        .into_iter()
        .find_map(|k| std::env::var(k).ok().filter(|v| !v.trim().is_empty()));
    LeaseActor::cli(name, worker_task.as_deref())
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
        .map_err(|_| StoreError::InvalidInput(format!("priority {raw:?} (want 0-4 or P0-P4)")))?;
    if !(0..=4).contains(&p) {
        return Err(StoreError::InvalidInput(format!(
            "priority {raw:?} (want 0-4 or P0-P4)"
        )));
    }
    Ok(p)
}

fn build_task_filter(
    status: Option<String>,
    limit: Option<i64>,
) -> Result<TaskListFilter, StoreError> {
    if let Some(lim) = limit {
        if lim < 0 {
            return Err(StoreError::InvalidInput(
                "--limit must be non-negative".to_string(),
            ));
        }
    }

    match status.as_deref().map(str::trim) {
        None | Some("") => Ok(TaskListFilter {
            status: None,
            include_closed: false,
            limit,
        }),
        Some("all") => Ok(TaskListFilter {
            status: None,
            include_closed: true,
            limit,
        }),
        Some(other) => {
            if !qm_store::is_valid_task_status(other) {
                return Err(StoreError::InvalidStatus(other.to_string()));
            }
            Ok(TaskListFilter {
                status: Some(other.to_string()),
                include_closed: other == "closed",
                limit,
            })
        }
    }
}

fn print_json<T: Serialize>(value: &T) -> Result<(), StoreError> {
    let serialized = serde_json::to_string_pretty(value)
        .map_err(|err| StoreError::InvalidInput(format!("failed to serialize json: {err}")))?;
    println!("{serialized}");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn build_task_filter_handles_default_all_and_invalid() {
        let default_f = build_task_filter(None, Some(10)).unwrap();
        assert_eq!(default_f.status, None);
        assert!(!default_f.include_closed);
        assert_eq!(default_f.limit, Some(10));

        let all_f = build_task_filter(Some("all".to_string()), None).unwrap();
        assert_eq!(all_f.status, None);
        assert!(all_f.include_closed);

        let closed_f = build_task_filter(Some("closed".to_string()), Some(5)).unwrap();
        assert_eq!(closed_f.status.as_deref(), Some("closed"));
        assert!(closed_f.include_closed);

        assert!(build_task_filter(Some("bogus".to_string()), None).is_err());
        assert!(build_task_filter(None, Some(-1)).is_err());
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
