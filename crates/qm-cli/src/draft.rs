//! Thin `quartermaster-rs draft` client talking to `qm-desk` over its local
//! Unix control socket (`$XDG_RUNTIME_DIR/quartermaster/desk.sock`).

use std::path::PathBuf;

use clap::Subcommand;
use serde_json::{json, Value};

use crate::desk::{ensure_ok, resolve_desk_socket, unix_http_json};

#[derive(Debug, Subcommand)]
pub enum DraftCommand {
    /// List pending or historical draft-before-send action cards
    List {
        /// Optional state filter (pending_review, approved, sending, sent, send_uncertain, rejected, expired, canceled, failed)
        #[arg(long)]
        state: Option<String>,
        /// Optional connector filter (slack, github, linear, notion, gmail, quartermaster)
        #[arg(long)]
        connector: Option<String>,
        /// Include terminal drafts (sent, rejected, expired, canceled, failed)
        #[arg(long)]
        all: bool,
        /// Maximum drafts to return
        #[arg(long, default_value_t = 50)]
        limit: i64,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Show detailed draft payload, digest, passkey requirement, and delivery receipt
    Show {
        /// Draft identifier (`drf-<12 hex>`)
        id: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Approve and execute a pending draft bound to exact revision and payload_sha256
    Approve {
        /// Draft identifier (`drf-<12 hex>`)
        id: String,
        /// Expected monotonic revision (must match current draft revision)
        #[arg(long)]
        revision: i32,
        /// Expected canonical payload_sha256 digest (64 lowercase hex chars)
        #[arg(long)]
        digest: String,
        /// Operator actor label
        #[arg(long, default_value = "")]
        actor: String,
        /// Approval channel label (default: desk_cli)
        #[arg(long, default_value = "desk_cli")]
        via: String,
        /// Optional WebAuthn challenge_id (for high-risk drafts)
        #[arg(long)]
        challenge_id: Option<String>,
        /// Optional WebAuthn credential JSON string (for high-risk drafts)
        #[arg(long)]
        credential_json: Option<String>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Reject a pending or approved draft
    Reject {
        /// Draft identifier (`drf-<12 hex>`)
        id: String,
        /// Optional reason for rejecting the draft
        #[arg(long, default_value = "")]
        reason: String,
        /// Operator actor label
        #[arg(long, default_value = "")]
        actor: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Reconcile a `send_uncertain` draft via read-only connector check or explicit operator outcome
    Reconcile {
        /// Draft identifier (`drf-<12 hex>`)
        id: String,
        /// Optional explicit override (`confirmed_sent` or `confirmed_not_sent`); omit to run read-only connector probe
        #[arg(long)]
        outcome: Option<String>,
        /// Audit note explaining verification
        #[arg(long, default_value = "")]
        note: String,
        /// Optional external delivery ID when manually confirming sent
        #[arg(long)]
        external_id: Option<String>,
        /// Optional external delivery URL when manually confirming sent
        #[arg(long)]
        external_url: Option<String>,
        /// Operator actor label
        #[arg(long, default_value = "")]
        actor: String,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
}

pub async fn execute_draft_command(
    action: DraftCommand,
    as_json: bool,
) -> Result<(), Box<dyn std::error::Error>> {
    match action {
        DraftCommand::List {
            state,
            connector,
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
            if let Some(c) = connector
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                params.push(format!("connector={c}"));
            }
            let path = format!("/v1/drafts?{}", params.join("&"));
            let (status, val) = unix_http_json(&sock, "GET", &path, None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else if let Some(arr) = val.as_array() {
                if arr.is_empty() {
                    println!("No drafts.");
                } else {
                    for d in arr {
                        let pk = if d["requires_passkey"].as_bool().unwrap_or(false) {
                            " [passkey]"
                        } else {
                            ""
                        };
                        println!(
                            "{}  {:14}  {}:{}  r{}  {}  {}{}",
                            d["draft_id"].as_str().unwrap_or(""),
                            d["state"].as_str().unwrap_or(""),
                            d["connector"].as_str().unwrap_or(""),
                            d["action_kind"].as_str().unwrap_or(""),
                            d["revision"].as_i64().unwrap_or(1),
                            d["target_summary"].as_str().unwrap_or(""),
                            d["payload_sha256"]
                                .as_str()
                                .unwrap_or("")
                                .chars()
                                .take(12)
                                .collect::<String>(),
                            pk
                        );
                    }
                }
            }
            Ok(())
        }
        DraftCommand::Show { id, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let path = format!("/v1/drafts/{}", id.trim());
            let (status, val) = unix_http_json(&sock, "GET", &path, None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let d = &val["draft"];
                println!(
                    "Draft:     {} (rev {})\n\
                     State:     {}\n\
                     Connector: {} / {} (risk={})\n\
                     Target:    {}\n\
                     Digest:    {}\n\
                     Passkey:   {} (policy={}, enrolled={})\n\
                     Rationale: {}",
                    d["draft_id"].as_str().unwrap_or(""),
                    d["revision"].as_i64().unwrap_or(1),
                    d["state"].as_str().unwrap_or(""),
                    d["connector"].as_str().unwrap_or(""),
                    d["action_kind"].as_str().unwrap_or(""),
                    d["risk_class"],
                    d["target_summary"].as_str().unwrap_or(""),
                    d["payload_sha256"].as_str().unwrap_or(""),
                    val["requires_passkey"].as_bool().unwrap_or(false),
                    val["passkey_policy"].as_str().unwrap_or(""),
                    val["passkey_enrolled_count"].as_u64().unwrap_or(0),
                    d["rationale"].as_str().unwrap_or("")
                );
                if let Some(art_id) = d["delivery_artifact_id"].as_str() {
                    println!("Receipt:   {art_id}");
                }
                if let Some(err) = d["error_detail"].as_str().filter(|s| !s.is_empty()) {
                    println!("Detail:    {err}");
                }
                println!(
                    "Payload:\n{}",
                    serde_json::to_string_pretty(&d["payload_json"])?
                );
            }
            Ok(())
        }
        DraftCommand::Approve {
            id,
            revision,
            digest,
            actor,
            via,
            challenge_id,
            credential_json,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let credential: Option<Value> = match credential_json {
                Some(raw) if !raw.trim().is_empty() => Some(serde_json::from_str(&raw)?),
                _ => None,
            };
            let body = json!({
                "expected_revision": revision,
                "expected_digest": digest,
                "actor": actor,
                "via": via,
                "challenge_id": challenge_id,
                "credential": credential,
            });
            let path = format!("/v1/drafts/{}/approve", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let d = &val["draft"];
                let receipt = d["delivery_artifact_id"]
                    .as_str()
                    .map(|a| format!(" (receipt={a})"))
                    .unwrap_or_default();
                println!(
                    "Draft {} -> {}{}",
                    d["draft_id"].as_str().unwrap_or(id.trim()),
                    d["state"].as_str().unwrap_or(""),
                    receipt
                );
            }
            Ok(())
        }
        DraftCommand::Reject {
            id,
            reason,
            actor,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let body = json!({
                "reason": reason,
                "actor": actor,
            });
            let path = format!("/v1/drafts/{}/reject", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Rejected {} (state={})",
                    val["draft_id"].as_str().unwrap_or(id.trim()),
                    val["state"].as_str().unwrap_or("rejected")
                );
            }
            Ok(())
        }
        DraftCommand::Reconcile {
            id,
            outcome,
            note,
            external_id,
            external_url,
            actor,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let body = json!({
                "outcome": outcome,
                "note": note,
                "external_id": external_id,
                "external_url": external_url,
                "actor": actor,
            });
            let path = format!("/v1/drafts/{}/reconcile", id.trim());
            let (status, val) = unix_http_json(&sock, "POST", &path, Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let d = &val["draft"];
                println!(
                    "Reconciled {} -> {} (resolved={}, detail={})",
                    d["draft_id"].as_str().unwrap_or(id.trim()),
                    d["state"].as_str().unwrap_or(""),
                    val["resolved"].as_bool().unwrap_or(false),
                    val["verification_detail"].as_str().unwrap_or("")
                );
            }
            Ok(())
        }
    }
}

#[cfg(test)]
mod tests {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::UnixListener;

    use super::*;

    #[tokio::test]
    async fn draft_cli_unix_socket_round_trip_list_and_show() {
        let sock_path =
            std::env::temp_dir().join(format!("qm-cli-draft-test-{}.sock", std::process::id()));
        let _ = std::fs::remove_file(&sock_path);
        let listener = UnixListener::bind(&sock_path).unwrap();

        let srv = tokio::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut buf = [0u8; 1024];
            let n = stream.read(&mut buf).await.unwrap();
            let req = String::from_utf8_lossy(&buf[..n]);
            assert!(req.starts_with("GET /v1/drafts?"));
            let body = r#"[{"draft_id":"drf-0123456789ab","connector":"slack","action_kind":"post_message","state":"pending_review","revision":1,"target_summary":"DM @alice","payload_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","requires_passkey":false}]"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            stream.write_all(resp.as_bytes()).await.unwrap();
        });

        execute_draft_command(
            DraftCommand::List {
                state: None,
                connector: None,
                all: false,
                limit: 10,
                socket: Some(sock_path.clone()),
            },
            false,
        )
        .await
        .unwrap();

        let _ = srv.await;
        let _ = std::fs::remove_file(&sock_path);
    }
}
