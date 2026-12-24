//! CLI entry point for `qm-schedule-runner` (oneshot systemd timer target).
//!
//! Never runs as a daemon or polling loop: each timer firing invokes
//! `qm-schedule-runner run <name>`, executes one schedule evaluation once,
//! records the run in `qm.schedule_runs`, and exits.

use std::process::ExitCode;

use clap::{Parser, Subcommand};
use qm_herdr::SocketHerdrBackend;
use qm_schedule_runner::{
    execute_schedule_dry_run, execute_schedule_run, CliReviewStarter, GitScheduleWorktrees,
    RunnerError, ScheduleRunOutput, ScheduleRunRequest,
};
use qm_store::{
    default_config_path, default_schedules_dir, default_state_dir, load_config_from_path,
    parse_duration_seconds, resolve_worktree_root, ConnectConfig, DomainError, QmConfig,
    ScheduleEntry, Store, StoreError, WriteStore, DEFAULT_PG_DB, DEFAULT_PRIME_NOTES_LIMIT,
    QM_CONFIG_ENV,
};
use serde::Serialize;

#[derive(Debug, Parser)]
#[command(
    name = "qm-schedule-runner",
    about = "Oneshot systemd timer runner for Quartermaster schedules (v1 qm store)",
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
    /// Evaluate and run one named schedule once, then exit
    Run {
        /// Schedule name (e.g. daily-distill, daily-infra-report, infra-pr-review, infra-team-update, resolve-linear)
        name: String,
        /// Read-only preview: check definition and active-task dedup without mutating DB, git, or Herdr
        #[arg(long)]
        dry_run: bool,
        /// Run even when `enabled = false` in config (active-task dedup still applies)
        #[arg(long)]
        force: bool,
        /// Override agent kind (claude, codex, muse, pi, agy, ...)
        #[arg(long = "agent", visible_alias = "kind")]
        agent: Option<String>,
        /// Optional model override
        #[arg(long)]
        model: Option<String>,
        /// Create the task and record the run without dispatching a Herdr pane
        #[arg(long)]
        no_dispatch: bool,
        /// Focus the dispatched workspace/pane in Herdr
        #[arg(long)]
        focus: bool,
        /// Actor recorded on the schedule run and created task
        #[arg(long)]
        actor: Option<String>,
        /// Optional claim TTL for the dispatched task (1m to 7d)
        #[arg(long)]
        ttl: Option<String>,
        /// Maximum number of recent notes included in the dispatched brief
        #[arg(long, default_value_t = DEFAULT_PRIME_NOTES_LIMIT)]
        notes_limit: i64,
    },
    /// List configured schedules alongside watermark rows from `qm.schedule_runs` (read-only)
    List,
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

async fn run(cli: Cli) -> Result<ExitCode, RunnerError> {
    let as_json = cli.json;
    match cli.command {
        Command::List => {
            let store = Store::connect_env().await?;
            let schedules_dir = default_schedules_dir()?;
            let entries = store.list_schedules(&schedules_dir).await?;
            if as_json {
                print_json(&entries)?;
            } else {
                print!("{}", render_schedule_entries(&entries));
            }
            Ok(ExitCode::SUCCESS)
        }
        Command::Run {
            name,
            dry_run,
            force,
            agent,
            model,
            no_dispatch,
            focus,
            actor,
            ttl,
            notes_limit,
        } => {
            let ttl_seconds = match ttl {
                Some(raw) => Some(
                    parse_duration_seconds(&raw)
                        .map_err(|e| DomainError::InvalidInput(format!("--ttl: {e}")))?,
                ),
                None => None,
            };
            let req = ScheduleRunRequest {
                name,
                dry_run,
                force,
                agent,
                model,
                no_dispatch,
                focus,
                actor,
                ttl_seconds,
                notes_limit,
                stuck_worker_grace_secs: None,
            };

            let cfg = load_optional_config()?;
            let schedules_dir = default_schedules_dir()?;

            let out = if dry_run {
                let store = Store::connect_env().await?;
                execute_schedule_dry_run(&store, &cfg, &schedules_dir, &req).await?
            } else {
                let pg_cfg = ConnectConfig::from_env();
                if pg_cfg.dbname != DEFAULT_PG_DB {
                    eprintln!("target: socket={} db={}", pg_cfg.host, pg_cfg.dbname);
                }
                let writer = WriteStore::connect(pg_cfg).await?;
                let state_dir = default_state_dir()?;
                let worktree_root = resolve_worktree_root(&cfg)?;
                let herdr = SocketHerdrBackend::from_env(cfg.herdr_socket.as_deref());
                let worktrees = GitScheduleWorktrees;
                let reviews = CliReviewStarter;
                execute_schedule_run(
                    &writer,
                    &cfg,
                    &schedules_dir,
                    &state_dir,
                    &worktree_root,
                    &herdr,
                    &worktrees,
                    &reviews,
                    &req,
                )
                .await?
            };

            if as_json {
                print_json(&out)?;
            } else {
                print!("{}", render_run_output(&out));
            }
            Ok(ExitCode::SUCCESS)
        }
    }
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

fn print_json<T: Serialize>(value: &T) -> Result<(), StoreError> {
    let serialized = serde_json::to_string_pretty(value)
        .map_err(|err| DomainError::InvalidInput(format!("failed to serialize json: {err}")))?;
    println!("{serialized}");
    Ok(())
}

fn render_run_output(out: &ScheduleRunOutput) -> String {
    use std::fmt::Write as _;

    let prefix = if out.dry_run { "[dry-run] " } else { "" };
    let mut s = format!("{prefix}Schedule {}: {}", out.name, out.outcome);
    if let Some(ref tid) = out.task_id {
        let _ = write!(s, " (task {tid})");
    }
    s.push('\n');
    if let Some(ref reason) = out.reason {
        let _ = writeln!(s, "  reason:    {reason}");
    }
    if let Some(ref handoff) = out.handoff {
        let _ = writeln!(s, "  handoff:   {handoff}");
    }
    if out.stuck_alert {
        let _ = writeln!(s, "  alert:     stuck_active");
    }
    if let Some(ref rev_agent) = out.review_agent_name {
        let _ = writeln!(s, "  reviewer:  {rev_agent}");
    }
    if let Some(ref ws) = out.workspace_id {
        let _ = writeln!(s, "  workspace: {ws}");
    }
    if let Some(ref pane) = out.pane_id {
        let _ = writeln!(s, "  pane:      {pane}");
    }
    if let Some(ref wd) = out.workdir {
        let _ = writeln!(s, "  workdir:   {wd}");
    }
    if let Some(ref br) = out.branch {
        let _ = writeln!(s, "  branch:    {br}");
    }
    if !out.retries.is_empty() {
        let _ = writeln!(
            s,
            "  retries:   {} ({})",
            out.retries.count,
            out.retries.format_breakdown()
        );
    }
    s
}

fn render_schedule_entries(entries: &[ScheduleEntry]) -> String {
    use std::fmt::Write as _;

    if entries.is_empty() {
        return "No schedules found.\n".to_string();
    }
    let name_w = entries
        .iter()
        .map(|e| e.name.len())
        .max()
        .unwrap_or(4)
        .max("NAME".len());
    let mut out = format!(
        "{:<name_w$}  CONFIG  {:<14}  {:<27}  LAST TASK\n",
        "NAME", "LAST OUTCOME", "LAST EVAL"
    );
    for e in entries {
        let cfg = if e.configured { "yes" } else { "no" };
        let _ = writeln!(
            out,
            "{:<name_w$}  {:<6}  {:<14}  {:<27}  {}",
            e.name,
            cfg,
            e.last_outcome.as_deref().unwrap_or("-"),
            e.last_eval_at.as_deref().unwrap_or("-"),
            e.last_task_id.as_deref().unwrap_or("-")
        );
    }
    out
}
