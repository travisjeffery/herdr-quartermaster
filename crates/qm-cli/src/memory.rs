//! Thin `quartermaster-rs memory` client talking to `qm-desk` over its local
//! Unix control socket (`$XDG_RUNTIME_DIR/quartermaster/desk.sock`).
//!
//! Subcommands:
//! - `quartermaster-rs memory search <query> [--seed-entities ...] [--limit N]`
//! - `quartermaster-rs memory add --kind <kind> --summary <text> [--body ...] [--key ...] [--tag ...] [--pin] [--propose]`
//! - `quartermaster-rs memory pin <node_id> [--unpin]`
//! - `quartermaster-rs memory supersede <node_id> --summary <text> [--body ...] [--kind ...] [--key ...]`
//! - `quartermaster-rs memory proposals [--all] [--limit N]`
//! - `quartermaster-rs memory approve <proposal_id> [--pin]`
//! - `quartermaster-rs memory dismiss <proposal_id> [--reason ...]`

use std::path::PathBuf;

use clap::Subcommand;
use serde_json::json;

use crate::desk::{ensure_ok, resolve_desk_socket, unix_http_json};

#[derive(Debug, Subcommand)]
pub enum MemoryCommand {
    /// Hybrid FTS + trigram + 2-hop graph search over active bi-temporal memories
    Search {
        /// Search query text (omit to list top pinned/recent memories)
        #[arg(default_value = "")]
        query: String,
        /// Optional comma-separated seed entities (e.g. repo:herdr-quartermaster,person:alice)
        #[arg(long = "seed-entities", default_value = "")]
        seed_entities: String,
        /// Include superseded/archived nodes in search results
        #[arg(long)]
        include_superseded: bool,
        /// Maximum number of hits to return
        #[arg(long, default_value_t = 12)]
        limit: usize,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Add a new active memory node (or --propose to submit a pending proposal)
    Add {
        /// Node kind: preference, fact, person, project, repo, service, workstream, decision_precedent, playbook_note
        #[arg(long, default_value = "fact")]
        kind: String,
        /// Short summary (<= 280 bytes)
        #[arg(long)]
        summary: String,
        /// Optional detailed body (<= 4000 bytes)
        #[arg(long, default_value = "")]
        body: String,
        /// Optional unique active canonical key (e.g. pref:pr_review_style)
        #[arg(long)]
        key: Option<String>,
        /// Optional tags (repeatable)
        #[arg(long = "tag")]
        tags: Vec<String>,
        /// Pin this memory node to Tier 0 cache-stable preferences
        #[arg(long)]
        pin: bool,
        /// Create a pending proposal instead of an active node
        #[arg(long)]
        propose: bool,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Pin or unpin an active memory node in Tier 0 context
    Pin {
        /// Memory node ID (`mem-<12 hex>`)
        id: String,
        /// Unpin instead of pinning
        #[arg(long)]
        unpin: bool,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Atomically supersede an active memory node with a replacement node and `supersedes` edge
    Supersede {
        /// Prior active memory node ID (`mem-<12 hex>`)
        id: String,
        /// Replacement summary (<= 280 bytes)
        #[arg(long)]
        summary: String,
        /// Replacement detailed body
        #[arg(long, default_value = "")]
        body: String,
        /// Optional kind override (inherits prior node kind when omitted)
        #[arg(long)]
        kind: Option<String>,
        /// Optional canonical_key override (inherits prior key when omitted)
        #[arg(long)]
        key: Option<String>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// List pending (or all) memory proposals awaiting operator approval
    Proposals {
        /// Include already approved and dismissed proposals
        #[arg(long)]
        all: bool,
        /// Maximum proposals to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Approve a pending memory proposal as operator (atomically superseding prior node if linked)
    Approve {
        /// Memory proposal ID (`mpr-<12 hex>`)
        id: String,
        /// Optionally pin the newly approved node to Tier 0
        #[arg(long)]
        pin: bool,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Dismiss a pending memory proposal as operator
    Dismiss {
        /// Memory proposal ID (`mpr-<12 hex>`)
        id: String,
        /// Optional dismissal reason
        #[arg(long, default_value = "")]
        reason: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
}

fn url_encode_query_value(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for b in raw.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(b as char);
            }
            b' ' => out.push_str("%20"),
            other => out.push_str(&format!("%{other:02X}")),
        }
    }
    out
}

pub async fn execute_memory_command(
    action: MemoryCommand,
    as_json: bool,
) -> Result<(), Box<dyn std::error::Error>> {
    match action {
        MemoryCommand::Search {
            query,
            seed_entities,
            include_superseded,
            limit,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let mut params = vec![
                format!("q={}", url_encode_query_value(&query)),
                format!("limit={}", limit.clamp(1, 100)),
            ];
            if !seed_entities.trim().is_empty() {
                params.push(format!(
                    "seed_entities={}",
                    url_encode_query_value(seed_entities.trim())
                ));
            }
            if include_superseded {
                params.push("include_superseded=true".to_string());
            }
            let path = format!("/v1/memory/search?{}", params.join("&"));
            let (status, val) = unix_http_json(&sock, "GET", &path, None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let hits = val["hits"].as_array().cloned().unwrap_or_default();
                let ms = val["elapsed_ms"].as_f64().unwrap_or(0.0);
                let trgm = val["pg_trgm_enabled"].as_bool().unwrap_or(false);
                println!(
                    "Memory search ({} hits, {:.2}ms, pg_trgm={}):",
                    hits.len(),
                    ms,
                    trgm
                );
                for h in hits {
                    let n = &h["node"];
                    let pin = if n["pinned"].as_bool().unwrap_or(false) {
                        " [pinned]"
                    } else {
                        ""
                    };
                    let key = n["canonical_key"]
                        .as_str()
                        .map(|k| format!(" ({k})"))
                        .unwrap_or_default();
                    let hop = h["hop_distance"].as_u64().unwrap_or(0);
                    let hop_str = if hop > 0 {
                        format!(" hop={hop}")
                    } else {
                        String::new()
                    };
                    println!(
                        "  {}  [{}{}]  score={:.3}{}{}  {}",
                        n["node_id"].as_str().unwrap_or(""),
                        n["kind"].as_str().unwrap_or(""),
                        pin,
                        h["score"].as_f64().unwrap_or(0.0),
                        hop_str,
                        key,
                        n["summary"].as_str().unwrap_or("")
                    );
                }
            }
            Ok(())
        }
        MemoryCommand::Add {
            kind,
            summary,
            body,
            key,
            tags,
            pin,
            propose,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let req = json!({
                "kind": kind,
                "canonical_key": key,
                "summary": summary,
                "body": body,
                "tags": tags,
                "pinned": pin,
                "propose": propose,
            });
            let (status, val) =
                unix_http_json(&sock, "POST", "/v1/memory/nodes", Some(&req)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else if propose {
                println!(
                    "Proposed memory {} [{}]: {}",
                    val["proposal_id"].as_str().unwrap_or(""),
                    val["kind"].as_str().unwrap_or(""),
                    val["summary"].as_str().unwrap_or("")
                );
            } else {
                println!(
                    "Added memory {} [{}]: {}",
                    val["node_id"].as_str().unwrap_or(""),
                    val["kind"].as_str().unwrap_or(""),
                    val["summary"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
        MemoryCommand::Pin { id, unpin, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/memory/nodes/{}/pin", id.trim());
            let body = json!({ "pinned": !unpin });
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Memory {} pinned={}",
                    val["node_id"].as_str().unwrap_or(id.trim()),
                    val["pinned"].as_bool().unwrap_or(!unpin)
                );
            }
            Ok(())
        }
        MemoryCommand::Supersede {
            id,
            summary,
            body,
            kind,
            key,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/memory/nodes/{}/supersede", id.trim());
            let req = json!({
                "kind": kind,
                "canonical_key": key,
                "summary": summary,
                "body": body,
            });
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&req)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Superseded {} -> {} ({})",
                    val["superseded_node"]["node_id"]
                        .as_str()
                        .unwrap_or(id.trim()),
                    val["new_node"]["node_id"].as_str().unwrap_or(""),
                    val["new_node"]["summary"].as_str().unwrap_or(""),
                );
            }
            Ok(())
        }
        MemoryCommand::Proposals { all, limit, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let mut params = vec![format!("limit={}", limit.clamp(1, 200))];
            if !all {
                params.push("state=pending".to_string());
            }
            let path = format!("/v1/memory/proposals?{}", params.join("&"));
            let (status, val) = unix_http_json(&sock, "GET", &path, None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else if let Some(arr) = val.as_array() {
                if arr.is_empty() {
                    println!("No memory proposals.");
                } else {
                    for p in arr {
                        let sup = p["supersedes_id"]
                            .as_str()
                            .map(|s| format!(" supersedes={s}"))
                            .unwrap_or_default();
                        println!(
                            "{}  {:9}  {:18}{}  {}",
                            p["proposal_id"].as_str().unwrap_or(""),
                            p["state"].as_str().unwrap_or(""),
                            p["kind"].as_str().unwrap_or(""),
                            sup,
                            p["summary"].as_str().unwrap_or("")
                        );
                    }
                }
            }
            Ok(())
        }
        MemoryCommand::Approve { id, pin, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/memory/proposals/{}/approve", id.trim());
            let body = if pin {
                json!({ "pin": true })
            } else {
                json!({})
            };
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let sup = val["superseded_node"]["node_id"]
                    .as_str()
                    .map(|s| format!(" (superseded {s})"))
                    .unwrap_or_default();
                println!(
                    "Approved {} -> active node {}{}",
                    val["proposal"]["proposal_id"].as_str().unwrap_or(id.trim()),
                    val["node"]["node_id"].as_str().unwrap_or(""),
                    sup
                );
            }
            Ok(())
        }
        MemoryCommand::Dismiss { id, reason, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/memory/proposals/{}/dismiss", id.trim());
            let body = json!({ "reason": reason });
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Dismissed proposal {} (state={})",
                    val["proposal_id"].as_str().unwrap_or(id.trim()),
                    val["state"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
    }
}
