//! Thin `quartermaster-rs watch` client talking to `qm-desk` over its local
//! Unix control socket (`$XDG_RUNTIME_DIR/quartermaster/desk.sock`).

use std::path::PathBuf;

use clap::Subcommand;
use serde_json::{json, Value};

use crate::desk::{ensure_ok, resolve_desk_socket, unix_http_json};

#[derive(Debug, Subcommand)]
pub enum WatchCommand {
    /// Arm a new read-only watch or cron routine
    Add {
        /// Human-readable watch label
        #[arg(long)]
        label: String,
        /// Probe kind: gh_pr, gh_run, gh_release, slack_thread, linear_issue, gmail_query, http, task_state, cron_routine
        #[arg(long)]
        kind: String,
        /// Probe spec JSON object (e.g. '{"repo":"o/r","pr":42}' or '{"cron":"*/5 * * * *","prompt":"check"}')
        #[arg(long)]
        spec: String,
        /// Trigger action: notify_only, wake_assistant (default), dispatch_routine (wake_worker is not yet implemented)
        #[arg(long, default_value = "wake_assistant")]
        on_trigger: String,
        /// Poll interval in seconds (>= 30, default 300)
        #[arg(long, default_value_t = 300)]
        interval: i32,
        /// Maximum trigger count (omit for unlimited, e.g. 1 for self-expiring one-shot)
        #[arg(long)]
        max_triggers: Option<i32>,
        /// Optional TTL duration or RFC 3339 timestamp (e.g. 2h, 1d, 2026-12-30T00:00:00Z)
        #[arg(long)]
        ttl: Option<String>,
        /// Optional wake window JSON (e.g. '{"tz":"America/Toronto","start":"08:00","end":"22:00"}')
        #[arg(long)]
        wake_window: Option<String>,
        /// Optional linked Quartermaster task ID
        #[arg(long)]
        task_id: Option<String>,
        /// Optional originating desk turn ID (inherits causal_depth and root_correlation_id)
        #[arg(long)]
        source_turn_id: Option<String>,
        /// Optional causal root correlation ID
        #[arg(long)]
        root_correlation_id: Option<String>,
        /// Optional explicit causal depth (>= 0)
        #[arg(long)]
        causal_depth: Option<i32>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// List active or historical watches and routines
    List {
        /// Optional state filter (armed, evaluating, snoozed, triggered, cooling_down, expired, paused, canceled, failed_backoff)
        #[arg(long)]
        state: Option<String>,
        /// Optional probe kind filter
        #[arg(long)]
        kind: Option<String>,
        /// Include terminal watches (triggered, expired, canceled)
        #[arg(long)]
        all: bool,
        /// Maximum watches to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Force an immediate read-only probe check for a watch
    Check {
        /// Watch identifier (`wtc-<12 hex>`)
        id: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Pause a watch without losing its cursor
    Pause {
        /// Watch identifier (`wtc-<12 hex>`)
        id: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Resume a paused watch
    Resume {
        /// Watch identifier (`wtc-<12 hex>`)
        id: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Cancel a watch permanently
    Cancel {
        /// Watch identifier (`wtc-<12 hex>`)
        id: String,
        /// Optional cancellation reason
        #[arg(long, default_value = "")]
        reason: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
}

pub async fn execute_watch_command(
    action: WatchCommand,
    as_json: bool,
) -> Result<(), Box<dyn std::error::Error>> {
    match action {
        WatchCommand::Add {
            label,
            kind,
            spec,
            on_trigger,
            interval,
            max_triggers,
            ttl,
            wake_window,
            task_id,
            source_turn_id,
            root_correlation_id,
            causal_depth,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let probe_spec_json: Value = serde_json::from_str(&spec)?;
            let wake_window_val: Option<Value> = match wake_window {
                Some(raw) if !raw.trim().is_empty() => Some(serde_json::from_str(&raw)?),
                _ => None,
            };
            let body = json!({
                "label": label,
                "probe_kind": kind,
                "probe_spec_json": probe_spec_json,
                "on_trigger": on_trigger,
                "interval_secs": interval,
                "max_triggers": max_triggers,
                "expires_at": ttl,
                "wake_window": wake_window_val,
                "task_id": task_id,
                "source_turn_id": source_turn_id,
                "root_correlation_id": root_correlation_id,
                "causal_depth": causal_depth,
            });
            let (status, val) = unix_http_json(&sock, "POST", "/v1/watches", Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Armed watch {} [{}] ({}) next_check={}",
                    val["watch_id"].as_str().unwrap_or(""),
                    val["probe_kind"].as_str().unwrap_or(""),
                    val["label"].as_str().unwrap_or(""),
                    val["next_check_at"].as_str().unwrap_or(""),
                );
            }
            Ok(())
        }
        WatchCommand::List {
            state,
            kind,
            all,
            limit,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let mut params = vec![format!("limit={}", limit.clamp(1, 500))];
            if all {
                params.push("include_terminal=true".to_string());
            }
            if let Some(s) = state.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                params.push(format!("state={s}"));
            }
            if let Some(k) = kind.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                params.push(format!("probe_kind={k}"));
            }
            let path = format!("/v1/watches?{}", params.join("&"));
            let (status, val) = unix_http_json(&sock, "GET", &path, None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else if let Some(arr) = val.as_array() {
                if arr.is_empty() {
                    println!("No watches.");
                } else {
                    for w in arr {
                        let exp = w["expires_at"]
                            .as_str()
                            .map(|e| format!(" ttl={e}"))
                            .unwrap_or_default();
                        println!(
                            "{}  {:14}  {:12}  triggers={}  next={}{}  {}",
                            w["watch_id"].as_str().unwrap_or(""),
                            w["state"].as_str().unwrap_or(""),
                            w["probe_kind"].as_str().unwrap_or(""),
                            w["trigger_count"].as_i64().unwrap_or(0),
                            w["next_check_at"].as_str().unwrap_or(""),
                            exp,
                            w["label"].as_str().unwrap_or(""),
                        );
                    }
                }
            }
            Ok(())
        }
        WatchCommand::Check { id, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/watches/{}/check", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&json!({}))).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let w = &val["watch"];
                let ev = &val["evaluation"];
                let art = ev["artifact_id"]
                    .as_str()
                    .map(|a| format!(" receipt={a}"))
                    .unwrap_or_default();
                println!(
                    "Checked {} -> state={} outcome={}{}",
                    w["watch_id"].as_str().unwrap_or(id.trim()),
                    w["state"].as_str().unwrap_or(""),
                    ev["outcome"].as_str().unwrap_or(""),
                    art
                );
            }
            Ok(())
        }
        WatchCommand::Pause { id, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/watches/{}/pause", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&json!({}))).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Watch {} -> {}",
                    val["watch_id"].as_str().unwrap_or(id.trim()),
                    val["state"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
        WatchCommand::Resume { id, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/watches/{}/resume", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&json!({}))).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Watch {} -> {}",
                    val["watch_id"].as_str().unwrap_or(id.trim()),
                    val["state"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
        WatchCommand::Cancel { id, reason, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/watches/{}/cancel", id.trim());
            let body = json!({ "reason": reason });
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Watch {} -> {}",
                    val["watch_id"].as_str().unwrap_or(id.trim()),
                    val["state"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
    }
}
