//! Read-only Rust Quartermaster CLI (`quartermaster-rs`).
//!
//! Designed fresh for the Herdr/harness workflow, running read-only against the
//! existing Quartermaster Postgres store during Phase 1.

mod render;

use std::process::ExitCode;

use clap::{Parser, Subcommand};
use qm_store::{check_config, default_schedules_dir, Store, StoreError, TaskListFilter};
use render::{
    render_catchup, render_doctor, render_schedules, render_task_detail, render_tasks,
    DoctorConnection, DoctorReport,
};
use serde::Serialize;

const DEFAULT_NOTES_LIMIT: i64 = 20;

#[derive(Debug, Parser)]
#[command(
    name = "quartermaster-rs",
    about = "Read-only Quartermaster CLI backed by the Postgres store",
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
    match cli.command {
        Command::Tasks { status, limit } => {
            let filter = build_task_filter(status, limit)?;
            let store = Store::connect_env().await?;
            let tasks = store.list_tasks(&filter).await?;
            if cli.json {
                print_json(&tasks)?;
            } else {
                print!("{}", render_tasks(&tasks));
            }
            Ok(ExitCode::SUCCESS)
        }
        Command::Task { id, notes_limit } => {
            let store = Store::connect_env().await?;
            let detail = store.task_detail(&id, notes_limit).await?;
            if cli.json {
                print_json(&detail)?;
            } else {
                print!("{}", render_task_detail(&detail));
            }
            Ok(ExitCode::SUCCESS)
        }
        Command::Catchup => {
            let store = Store::connect_env().await?;
            let catchup = store.catchup().await?;
            if cli.json {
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
            if cli.json {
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

            if cli.json {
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
    }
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
}
