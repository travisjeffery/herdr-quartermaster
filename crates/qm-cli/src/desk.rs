//! Thin `quartermaster-rs desk` client talking to `qm-desk` over its local
//! Unix control socket (`$XDG_RUNTIME_DIR/quartermaster/desk.sock`).

use std::io::{self, Write};
use std::path::{Path, PathBuf};

use clap::Subcommand;
use qm_core::mint_protocol_id;
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::net::UnixStream;

pub const QM_DESK_SOCKET_ENV: &str = "QM_DESK_SOCKET";

#[derive(Debug, Subcommand)]
pub enum DeskCommand {
    /// Show live qm-desk runner, lane, queue, and schema status
    Status {
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Admit a message to the assistant coordinator (idempotent)
    Send {
        /// Message text to send
        #[arg(required = true, num_args = 1..)]
        message: Vec<String>,
        /// Delivery mode: normal, queue, or parallel
        #[arg(long, default_value = "normal")]
        mode: String,
        /// Optional caller-supplied idempotency input_id
        #[arg(long)]
        input_id: Option<String>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Attach to the live desk SSE event stream (resumable via --cursor)
    Attach {
        /// Optional stream cursor (<stream_id>:<seq>) to resume from
        #[arg(long)]
        cursor: Option<String>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Rotate the main runner session when settled (returns 409 if busy)
    Rotate {
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
    /// Explicitly reconcile an uncertain input (ack | retry_new_id)
    Reconcile {
        /// Uncertain input_id to reconcile
        input_id: String,
        /// Reconciliation action: ack or retry_new_id
        #[arg(long, default_value = "ack")]
        action: String,
        /// Audit note explaining how the input was verified
        #[arg(long, default_value = "")]
        note: String,
        /// Optional brand-new input_id for retry_new_id
        #[arg(long)]
        new_input_id: Option<String>,
        /// Override local Unix control socket path
        #[arg(long)]
        socket: Option<PathBuf>,
    },
}

pub fn resolve_desk_socket(override_path: Option<&Path>) -> PathBuf {
    if let Some(p) = override_path {
        return p.to_path_buf();
    }
    if let Ok(env_val) = std::env::var(QM_DESK_SOCKET_ENV) {
        let trimmed = env_val.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed);
        }
    }
    if let Ok(xdg) = std::env::var("XDG_RUNTIME_DIR") {
        let trimmed = xdg.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed)
                .join("quartermaster")
                .join("desk.sock");
        }
    }
    std::env::temp_dir().join("quartermaster-desk.sock")
}

pub async fn execute_desk_command(
    action: DeskCommand,
    as_json: bool,
) -> Result<(), Box<dyn std::error::Error>> {
    match action {
        DeskCommand::Status { socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let (status, val) = unix_http_json(&sock, "GET", "/desk/status", None).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Thread:    {} (stream={})\n\
                     Runner:    {} (model={}, steering={})\n\
                     Main lane: {} (epoch={}, queued={})\n\
                     Parallel:  running={} queued={} max={}\n\
                     Uncertain: {}\n\
                     Schema:    v{}  Herdr: {}",
                    val["thread_id"].as_str().unwrap_or(""),
                    val["stream_id"].as_str().unwrap_or(""),
                    val["runner_kind"].as_str().unwrap_or(""),
                    val["model"].as_str().unwrap_or(""),
                    val["supports_steering"].as_bool().unwrap_or(false),
                    val["main_lane_state"].as_str().unwrap_or(""),
                    val["main_lane_epoch"].as_i64().unwrap_or(0),
                    val["main_queue_len"].as_u64().unwrap_or(0),
                    val["parallel_running"].as_u64().unwrap_or(0),
                    val["parallel_queued"].as_u64().unwrap_or(0),
                    val["parallel_max"].as_u64().unwrap_or(0),
                    val["uncertain_count"].as_u64().unwrap_or(0),
                    val["schema_version"].as_i64().unwrap_or(0),
                    if val["herdr_connected"].as_bool().unwrap_or(false) {
                        "connected"
                    } else {
                        "disconnected"
                    }
                );
            }
            Ok(())
        }
        DeskCommand::Send {
            message,
            mode,
            input_id,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let id = match input_id {
                Some(id) if !id.trim().is_empty() => id.trim().to_string(),
                _ => mint_protocol_id("inp")?,
            };
            let text = message.join(" ");
            let body = json!({
                "input_id": id,
                "client_id": "quartermaster-cli",
                "text": text,
                "mode": mode,
            });
            let (status, val) =
                unix_http_json(&sock, "POST", "/desk/messages", Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let dedup = if val["deduped"].as_bool().unwrap_or(false) {
                    " (deduped)"
                } else {
                    ""
                };
                println!(
                    "Admitted {} [state={}, mode={}]{}",
                    val["input"]["input_id"].as_str().unwrap_or(&id),
                    val["input"]["state"].as_str().unwrap_or(""),
                    val["input"]["mode"].as_str().unwrap_or(&mode),
                    dedup
                );
            }
            Ok(())
        }
        DeskCommand::Attach { cursor, socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            attach_sse(&sock, cursor.as_deref(), as_json).await
        }
        DeskCommand::Rotate { socket } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let (status, val) =
                unix_http_json(&sock, "POST", "/desk/rotate", Some(&json!({}))).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                println!(
                    "Session rotated (stream={} seq={})",
                    val["stream_id"].as_str().unwrap_or(""),
                    val["seq"].as_i64().unwrap_or(0)
                );
            }
            Ok(())
        }
        DeskCommand::Reconcile {
            input_id,
            action,
            note,
            new_input_id,
            socket,
        } => {
            let sock = resolve_desk_socket(socket.as_deref());
            let body = json!({
                "input_id": input_id,
                "action": action,
                "note": note,
                "new_input_id": new_input_id,
            });
            let (status, val) =
                unix_http_json(&sock, "POST", "/desk/reconcile", Some(&body)).await?;
            ensure_ok(status, &val)?;
            if as_json {
                println!("{}", serde_json::to_string_pretty(&val)?);
            } else {
                let rec_id = val["reconciled"]["input_id"].as_str().unwrap_or(&input_id);
                if let Some(retry_id) = val["retry_input"]["input_id"].as_str() {
                    println!("Reconciled {rec_id}; admitted retry {retry_id}");
                } else {
                    println!("Reconciled {rec_id}");
                }
            }
            Ok(())
        }
    }
}

pub(crate) fn ensure_ok(status: u16, body: &Value) -> Result<(), Box<dyn std::error::Error>> {
    if (200..300).contains(&status) {
        return Ok(());
    }
    let msg = body
        .get("error")
        .and_then(Value::as_str)
        .unwrap_or("request failed");
    Err(format!("qm-desk returned HTTP {status}: {msg}").into())
}

pub(crate) async fn unix_http_json(
    socket_path: &Path,
    method: &str,
    path: &str,
    body: Option<&Value>,
) -> Result<(u16, Value), Box<dyn std::error::Error>> {
    let mut stream = UnixStream::connect(socket_path).await.map_err(|e| {
        format!(
            "cannot connect to qm-desk unix socket {}: {e} (is qm-desk running?)",
            socket_path.display()
        )
    })?;

    let payload = match body {
        Some(v) => serde_json::to_string(v)?,
        None => String::new(),
    };
    let req = format!(
        "{method} {path} HTTP/1.1\r\n\
         Host: localhost\r\n\
         Content-Type: application/json\r\n\
         X-Desk-CSRF: 1\r\n\
         Content-Length: {}\r\n\
         Connection: close\r\n\r\n\
         {payload}",
        payload.len()
    );
    stream.write_all(req.as_bytes()).await?;
    stream.flush().await?;

    let mut raw = Vec::new();
    stream.read_to_end(&mut raw).await?;
    let text = String::from_utf8_lossy(&raw);
    let Some((header_part, body_part)) = text.split_once("\r\n\r\n") else {
        return Err("malformed HTTP response from qm-desk".into());
    };
    let status: u16 = header_part
        .lines()
        .next()
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|s| s.parse().ok())
        .unwrap_or(500);
    let is_chunked = header_part.lines().any(|l| {
        l.to_ascii_lowercase()
            .contains("transfer-encoding: chunked")
    });
    let decoded_body = if is_chunked {
        decode_chunked_body(body_part)
    } else {
        body_part.to_string()
    };
    let json_val: Value = if decoded_body.trim().is_empty() {
        json!({})
    } else {
        serde_json::from_str(decoded_body.trim())
            .unwrap_or_else(|_| json!({ "raw": decoded_body.trim() }))
    };
    Ok((status, json_val))
}

async fn attach_sse(
    socket_path: &Path,
    cursor: Option<&str>,
    as_json: bool,
) -> Result<(), Box<dyn std::error::Error>> {
    let mut stream = UnixStream::connect(socket_path).await.map_err(|e| {
        format!(
            "cannot connect to qm-desk unix socket {}: {e}",
            socket_path.display()
        )
    })?;

    let mut req = String::from(
        "GET /desk/events HTTP/1.1\r\n\
         Host: localhost\r\n\
         Accept: text/event-stream\r\n",
    );
    if let Some(cur) = cursor.filter(|s| !s.trim().is_empty()) {
        req.push_str(&format!("Last-Event-ID: {}\r\n", cur.trim()));
    }
    req.push_str("Connection: close\r\n\r\n");
    stream.write_all(req.as_bytes()).await?;
    stream.flush().await?;

    let mut reader = BufReader::new(stream);
    let mut status_line = String::new();
    reader.read_line(&mut status_line).await?;
    let status: u16 = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse().ok())
        .unwrap_or(500);

    // Drain response headers.
    let mut is_chunked = false;
    loop {
        let mut h = String::new();
        let n = reader.read_line(&mut h).await?;
        if n == 0 || h == "\r\n" || h == "\n" {
            break;
        }
        if h.to_ascii_lowercase()
            .contains("transfer-encoding: chunked")
        {
            is_chunked = true;
        }
    }
    if !(200..300).contains(&status) {
        return Err(format!("qm-desk /desk/events returned HTTP {status}").into());
    }

    let mut line = String::new();
    let mut stdout = io::stdout();
    loop {
        line.clear();
        let n = reader.read_line(&mut line).await?;
        if n == 0 {
            break;
        }
        let trimmed = line.trim();
        if is_chunked && trimmed.chars().all(|c| c.is_ascii_hexdigit()) && !trimmed.is_empty() {
            continue;
        }
        if let Some(data) = trimmed.strip_prefix("data:") {
            let payload = data.trim();
            if as_json {
                writeln!(stdout, "{payload}")?;
            } else if let Ok(v) = serde_json::from_str::<Value>(payload) {
                match v["kind"].as_str().unwrap_or("") {
                    "assistant_text_delta" => {
                        if let Some(delta) = v["payload"]["delta"].as_str() {
                            write!(stdout, "{delta}")?;
                        }
                    }
                    "turn_end" => writeln!(stdout)?,
                    "tool_start" => {
                        writeln!(
                            stdout,
                            "\n[working: {}]",
                            v["payload"]["tool_name"].as_str().unwrap_or("tool")
                        )?;
                    }
                    "input_state" if v["payload"]["state"].as_str() == Some("uncertain") => {
                        writeln!(
                            stdout,
                            "\n[UNCERTAIN {}: {}]",
                            v["input_id"].as_str().unwrap_or(""),
                            v["payload"]["reconcile_note"].as_str().unwrap_or("")
                        )?;
                    }
                    _ => {}
                }
            }
            stdout.flush()?;
        }
    }
    Ok(())
}

fn decode_chunked_body(raw: &str) -> String {
    let mut out = String::new();
    let mut rest = raw;
    while let Some((size_hex, after_size)) = rest.split_once("\r\n") {
        let Ok(len) = usize::from_str_radix(size_hex.trim(), 16) else {
            break;
        };
        if len == 0 || after_size.len() < len {
            break;
        }
        out.push_str(&after_size[..len]);
        rest = after_size[len..]
            .strip_prefix("\r\n")
            .unwrap_or(&after_size[len..]);
    }
    out
}

#[cfg(test)]
mod tests {
    use tokio::net::UnixListener;

    use super::*;

    #[test]
    fn decode_chunked_http_body() {
        let chunked = "d\r\n{\"ok\": true}\n\r\n0\r\n\r\n";
        assert_eq!(decode_chunked_body(chunked), "{\"ok\": true}\n");
    }

    #[tokio::test]
    async fn unix_socket_desk_client_round_trip() {
        let sock_path =
            std::env::temp_dir().join(format!("qm-cli-desk-test-{}.sock", std::process::id()));
        let _ = std::fs::remove_file(&sock_path);
        let listener = UnixListener::bind(&sock_path).unwrap();

        let srv = tokio::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut buf = [0u8; 1024];
            let _ = stream.read(&mut buf).await;
            let body =
                r#"{"thread_id":"thr-0123456789ab","runner_kind":"agy","main_lane_state":"idle"}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            stream.write_all(resp.as_bytes()).await.unwrap();
        });

        let (status, val) = unix_http_json(&sock_path, "GET", "/desk/status", None)
            .await
            .unwrap();
        assert_eq!(status, 200);
        assert_eq!(val["runner_kind"], json!("agy"));
        assert_eq!(val["main_lane_state"], json!("idle"));

        let _ = srv.await;
        let _ = std::fs::remove_file(&sock_path);
    }
}
