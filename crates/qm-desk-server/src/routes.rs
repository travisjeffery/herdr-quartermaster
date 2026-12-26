//! Axum HTTP/SSE/PWA routes for `qm-desk` (Sprint 1).

use std::convert::Infallible;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::{Path, Query, State};
use axum::http::{header, HeaderMap, HeaderValue, StatusCode};
use axum::middleware;
use axum::response::sse::{Event, Sse};
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use futures_util::stream::Stream;
use qm_assistant::{AdmitMessageRequest, AssistantError, TurnCoordinator};
use qm_core::{
    AnswerDecisionInput, InputMode, InputSource, ReconcileAction, ReplyToRef, StreamCursor,
    DEFAULT_STREAM_CATCHUP_LIMIT,
};
use qm_store::{Store, StoreError, WriteStore};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio::sync::broadcast;
use tower_http::limit::RequestBodyLimitLayer;

use crate::assets::{
    build_csp_header, generate_csp_nonce, render_index_html, APP_CSS, APP_JS, ICON_SVG,
    MANIFEST_JSON, MODEL_JS,
};
use crate::auth::{tailscale_auth_middleware, AuthConfig};

const SSE_PING_INTERVAL: Duration = Duration::from_secs(25);
const SSE_MAX_LIFETIME: Duration = Duration::from_secs(10 * 60);
const MAX_REQUEST_BODY_BYTES: usize = 256 * 1024;

/// Default local Unix control socket path: `$XDG_RUNTIME_DIR/quartermaster/desk.sock`.
pub fn default_desk_socket_path() -> PathBuf {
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

/// Shared application state injected into all Axum handlers.
#[derive(Clone)]
pub struct AppState {
    pub coordinator: Arc<TurnCoordinator>,
    pub reader: Store,
    pub writer: WriteStore,
    pub auth: Arc<AuthConfig>,
    pub herdr_socket_path: Option<PathBuf>,
}

/// Builds the complete Axum router with Tailscale/CSRF auth middleware and body size limit.
pub fn build_router(state: AppState) -> Router {
    let auth_cfg = Arc::clone(&state.auth);
    Router::new()
        .route("/desk", get(get_desk_index))
        .route("/desk/app.css", get(get_app_css))
        .route("/desk/model.js", get(get_model_js))
        .route("/desk/app.js", get(get_app_js))
        .route("/desk/manifest.webmanifest", get(get_manifest))
        .route("/desk/icon.svg", get(get_icon_svg))
        .route("/desk/status", get(get_status))
        .route("/desk/snapshot", get(get_snapshot))
        .route("/desk/events", get(get_events))
        .route("/desk/messages", post(post_message))
        .route("/desk/rotate", post(post_rotate))
        .route("/desk/reconcile", post(post_reconcile))
        .route("/v1/tasks/ready", get(get_tasks_ready))
        .route("/v1/tasks/{id}", get(get_task_detail))
        .route("/v1/decisions", get(get_decisions))
        .route("/v1/decisions/{id}/answer", post(post_decision_answer))
        .layer(RequestBodyLimitLayer::new(MAX_REQUEST_BODY_BYTES))
        .layer(middleware::from_fn_with_state(
            auth_cfg,
            tailscale_auth_middleware,
        ))
        .with_state(state)
}

fn error_response(status: StatusCode, msg: impl Into<String>) -> Response {
    (status, Json(json!({ "error": msg.into() }))).into_response()
}

fn map_assistant_err(err: AssistantError) -> Response {
    match err {
        AssistantError::Conflict(msg) => error_response(StatusCode::CONFLICT, msg),
        AssistantError::InvalidInput(msg) => error_response(StatusCode::BAD_REQUEST, msg),
        AssistantError::NotFound(msg) => error_response(StatusCode::NOT_FOUND, msg),
        other => error_response(StatusCode::INTERNAL_SERVER_ERROR, other.to_string()),
    }
}

fn map_store_err(err: StoreError) -> Response {
    match err {
        StoreError::NotFound(msg) | StoreError::TaskNotFound(msg) => {
            error_response(StatusCode::NOT_FOUND, msg)
        }
        StoreError::Conflict(msg) | StoreError::InvalidTransition(msg) => {
            error_response(StatusCode::CONFLICT, msg)
        }
        StoreError::KeyConflict { family, key } => error_response(
            StatusCode::CONFLICT,
            format!("idempotency key conflict on {family}:{key}"),
        ),
        StoreError::Domain(d) => error_response(StatusCode::BAD_REQUEST, d.to_string()),
        other => error_response(StatusCode::INTERNAL_SERVER_ERROR, other.to_string()),
    }
}

// ---------------------------------------------------------------------------
// Embedded Zero-CDN PWA Assets
// ---------------------------------------------------------------------------

async fn get_desk_index() -> Response {
    let nonce = generate_csp_nonce();
    let html = render_index_html(&nonce);
    let csp = build_csp_header(&nonce);
    let mut res = Html(html).into_response();
    let h = res.headers_mut();
    h.insert(
        header::CONTENT_SECURITY_POLICY,
        HeaderValue::from_str(&csp).unwrap(),
    );
    h.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    h.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    res
}

fn static_asset(content_type: &'static str, body: &'static str) -> Response {
    (
        [
            (header::CONTENT_TYPE, content_type),
            (header::CACHE_CONTROL, "no-store"),
            (header::X_CONTENT_TYPE_OPTIONS, "nosniff"),
        ],
        body,
    )
        .into_response()
}

async fn get_app_css() -> Response {
    static_asset("text/css; charset=utf-8", APP_CSS)
}

async fn get_model_js() -> Response {
    static_asset("application/javascript; charset=utf-8", MODEL_JS)
}

async fn get_app_js() -> Response {
    static_asset("application/javascript; charset=utf-8", APP_JS)
}

async fn get_manifest() -> Response {
    static_asset("application/manifest+json; charset=utf-8", MANIFEST_JSON)
}

async fn get_icon_svg() -> Response {
    static_asset("image/svg+xml", ICON_SVG)
}

// ---------------------------------------------------------------------------
// Desk Status, Snapshot, and Resumable SSE Stream
// ---------------------------------------------------------------------------

async fn get_status(State(state): State<AppState>) -> Response {
    let herdr_connected = match &state.herdr_socket_path {
        Some(p) => p.exists(),
        None => false,
    };
    match state.coordinator.status(herdr_connected).await {
        Ok(st) => (StatusCode::OK, Json(st)).into_response(),
        Err(e) => map_assistant_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct SnapshotQuery {
    thread_id: Option<String>,
    limit: Option<i64>,
}

async fn get_snapshot(State(state): State<AppState>, Query(q): Query<SnapshotQuery>) -> Response {
    let thread_id = q
        .thread_id
        .as_deref()
        .filter(|s| !s.trim().is_empty())
        .unwrap_or(&state.coordinator.thread().thread_id);
    let limit = q.limit.unwrap_or(100).clamp(1, 500);

    let snap = match state.reader.desk_stream_snapshot(thread_id, limit).await {
        Ok(s) => s,
        Err(e) => return map_store_err(e),
    };
    let ready_tasks = state.reader.list_ready_tasks(50).await.unwrap_or_default();
    let open_decisions = state
        .reader
        .list_decisions(false, None, 50)
        .await
        .unwrap_or_default();
    let active_workers = state
        .reader
        .catchup()
        .await
        .map(|c| c.active_dispatches)
        .unwrap_or_default();

    (
        StatusCode::OK,
        Json(json!({
            "thread": snap.thread,
            "stream_id": snap.stream_id,
            "base_seq": snap.base_seq,
            "last_seq": snap.last_seq,
            "cursor": snap.cursor,
            "events": snap.events,
            "uncertain_inputs": snap.uncertain_inputs,
            "ready_tasks": ready_tasks,
            "active_workers": active_workers,
            "open_decisions": open_decisions,
        })),
    )
        .into_response()
}

#[derive(Debug, Deserialize)]
struct EventsQuery {
    cursor: Option<String>,
}

async fn get_events(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<EventsQuery>,
) -> Response {
    let raw_cursor = headers
        .get("last-event-id")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
        .or_else(|| {
            q.cursor
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string)
        });

    let thread = state.coordinator.thread().clone();
    let parsed_cursor = match raw_cursor {
        Some(raw) => match StreamCursor::parse(&raw) {
            Ok(c) => Some(c),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };

    // Subscribe BEFORE querying Postgres tail so no event between replay and live is lost.
    let rx = state.coordinator.subscribe_stream();

    let snap = match state
        .reader
        .desk_stream_snapshot(&thread.thread_id, 1)
        .await
    {
        Ok(s) => s,
        Err(e) => return map_store_err(e),
    };

    let after_seq = if let Some(cur) = parsed_cursor {
        if cur.stream_id != thread.stream_id {
            return (
                StatusCode::GONE,
                Json(json!({
                    "error": "reset_required",
                    "reason": "stream_id_mismatch",
                    "cursor": snap.cursor,
                })),
            )
                .into_response();
        }
        let too_old = snap.base_seq > 0 && cur.seq < snap.base_seq.saturating_sub(1);
        let too_far_behind =
            snap.last_seq.saturating_sub(cur.seq) > DEFAULT_STREAM_CATCHUP_LIMIT as i64;
        if too_old || too_far_behind {
            return (
                StatusCode::GONE,
                Json(json!({
                    "error": "reset_required",
                    "reason": "cursor_stale",
                    "cursor": snap.cursor,
                })),
            )
                .into_response();
        }
        cur.seq
    } else {
        snap.last_seq
    };

    let backlog = if after_seq < snap.last_seq {
        match state
            .reader
            .tail_desk_stream_events(
                &thread.stream_id,
                after_seq,
                DEFAULT_STREAM_CATCHUP_LIMIT as i64,
            )
            .await
        {
            Ok(ev) => ev,
            Err(e) => return map_store_err(e),
        }
    } else {
        Vec::new()
    };

    let reader = state.reader.clone();
    let stream_id = thread.stream_id.clone();

    let stream = build_sse_stream(backlog, after_seq, rx, reader, stream_id);
    let mut res = Sse::new(stream).into_response();
    res.headers_mut()
        .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    res
}

fn build_sse_stream(
    backlog: Vec<qm_core::DeskStreamEvent>,
    initial_after_seq: i64,
    mut rx: broadcast::Receiver<qm_core::DeskStreamEvent>,
    reader: Store,
    stream_id: String,
) -> impl Stream<Item = Result<Event, Infallible>> + Send + 'static {
    let (tx, rx_out) = tokio::sync::mpsc::channel::<Result<Event, Infallible>>(128);

    tokio::spawn(async move {
        let mut last_sent_seq = initial_after_seq;

        // 1. Replay missed backlog strictly in order.
        for ev in backlog {
            if ev.seq <= last_sent_seq {
                continue;
            }
            last_sent_seq = ev.seq;
            let data = serde_json::to_string(&ev).unwrap_or_else(|_| "{}".to_string());
            let sse = Event::default()
                .id(ev.cursor())
                .retry(Duration::from_secs(3))
                .data(data);
            if tx.send(Ok(sse)).await.is_err() {
                return;
            }
        }

        // 2. Stream live broadcast events with 25s ping and 10m clean cycle.
        let mut ping = tokio::time::interval(SSE_PING_INTERVAL);
        ping.tick().await;
        let deadline = tokio::time::sleep(SSE_MAX_LIFETIME);
        tokio::pin!(deadline);

        loop {
            tokio::select! {
                _ = &mut deadline => {
                    break;
                }
                _ = ping.tick() => {
                    let ev = Event::default().event("ping").data("{}");
                    if tx.send(Ok(ev)).await.is_err() {
                        break;
                    }
                }
                recv = rx.recv() => {
                    match recv {
                        Ok(ev) => {
                            if ev.stream_id != stream_id || ev.seq <= last_sent_seq {
                                continue;
                            }
                            last_sent_seq = ev.seq;
                            let data = serde_json::to_string(&ev).unwrap_or_else(|_| "{}".to_string());
                            let sse = Event::default().id(ev.cursor()).data(data);
                            if tx.send(Ok(sse)).await.is_err() {
                                break;
                            }
                        }
                        Err(broadcast::error::RecvError::Lagged(skipped)) => {
                            if skipped as usize > DEFAULT_STREAM_CATCHUP_LIMIT {
                                let _ = tx.send(Ok(
                                    Event::default()
                                        .event("reset_required")
                                        .data(r#"{"reason":"lagged"}"#),
                                )).await;
                                break;
                            }
                            match reader
                                .tail_desk_stream_events(&stream_id, last_sent_seq, DEFAULT_STREAM_CATCHUP_LIMIT as i64)
                                .await
                            {
                                Ok(missed) => {
                                    for ev in missed {
                                        if ev.seq <= last_sent_seq {
                                            continue;
                                        }
                                        last_sent_seq = ev.seq;
                                        let data = serde_json::to_string(&ev).unwrap_or_else(|_| "{}".to_string());
                                        let sse = Event::default().id(ev.cursor()).data(data);
                                        if tx.send(Ok(sse)).await.is_err() {
                                            return;
                                        }
                                    }
                                }
                                Err(_) => {
                                    let _ = tx.send(Ok(
                                        Event::default()
                                            .event("reset_required")
                                            .data(r#"{"reason":"catchup_failed"}"#),
                                    )).await;
                                    break;
                                }
                            }
                        }
                        Err(broadcast::error::RecvError::Closed) => break,
                    }
                }
            }
        }
    });

    tokio_stream::wrappers::ReceiverStream::new(rx_out)
}

// ---------------------------------------------------------------------------
// Desk Mutations: Messages, Rotate, Reconcile
// ---------------------------------------------------------------------------

#[derive(Debug, Deserialize)]
struct PostMessageBody {
    input_id: String,
    #[serde(default)]
    client_id: String,
    text: String,
    #[serde(default)]
    mode: Option<String>,
    #[serde(default)]
    reply_to: Option<ReplyToRef>,
    #[serde(default)]
    attachment_ids: Vec<String>,
}

async fn post_message(
    State(state): State<AppState>,
    Json(body): Json<PostMessageBody>,
) -> Response {
    let mode = match body.mode.as_deref() {
        Some(raw) if !raw.trim().is_empty() => match InputMode::parse(raw) {
            Ok(m) => m,
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        _ => InputMode::Normal,
    };

    let req = AdmitMessageRequest {
        input_id: body.input_id.clone(),
        client_id: body.client_id,
        source: InputSource::Operator,
        mode,
        text: body.text,
        reply_to: body.reply_to,
        attachment_ids: body.attachment_ids,
        causation_event_id: None,
        root_correlation_id: body.input_id,
        causal_depth: 0,
    };

    match state.coordinator.admit_message(req).await {
        Ok(res) => {
            let status = if res.deduped {
                StatusCode::OK
            } else {
                StatusCode::ACCEPTED
            };
            (status, Json(res)).into_response()
        }
        Err(e) => map_assistant_err(e),
    }
}

async fn post_rotate(State(state): State<AppState>) -> Response {
    match state.coordinator.rotate_now().await {
        Ok(ev) => (StatusCode::OK, Json(ev)).into_response(),
        Err(e) => map_assistant_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct PostReconcileBody {
    input_id: String,
    action: String,
    #[serde(default)]
    note: String,
    #[serde(default)]
    new_input_id: Option<String>,
}

async fn post_reconcile(
    State(state): State<AppState>,
    Json(body): Json<PostReconcileBody>,
) -> Response {
    let action = match ReconcileAction::parse(&body.action) {
        Ok(a) => a,
        Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match state
        .coordinator
        .reconcile_input(
            &body.input_id,
            action,
            &body.note,
            body.new_input_id.as_deref(),
        )
        .await
    {
        Ok(res) => (StatusCode::OK, Json(res)).into_response(),
        Err(e) => map_assistant_err(e),
    }
}

// ---------------------------------------------------------------------------
// Tasks & Decisions Endpoints (/v1/*)
// ---------------------------------------------------------------------------

async fn get_tasks_ready(State(state): State<AppState>) -> Response {
    match state.reader.list_ready_tasks(100).await {
        Ok(tasks) => (StatusCode::OK, Json(tasks)).into_response(),
        Err(e) => map_store_err(e),
    }
}

async fn get_task_detail(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    match state.reader.task_detail(&id, 50).await {
        Ok(detail) => (StatusCode::OK, Json(detail)).into_response(),
        Err(e) => map_store_err(e),
    }
}

async fn get_decisions(State(state): State<AppState>) -> Response {
    match state.reader.list_decisions(false, None, 100).await {
        Ok(decs) => (StatusCode::OK, Json(decs)).into_response(),
        Err(e) => map_store_err(e),
    }
}

#[derive(Debug, Deserialize, Serialize)]
struct AnswerDecisionBody {
    answer: String,
    #[serde(default)]
    actor: String,
    #[serde(default)]
    via: String,
}

async fn post_decision_answer(
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(body): Json<AnswerDecisionBody>,
) -> Response {
    let actor = if body.actor.trim().is_empty() {
        "operator".to_string()
    } else {
        body.actor
    };
    let via = if body.via.trim().is_empty() {
        "desk_web".to_string()
    } else {
        body.via
    };
    let input = AnswerDecisionInput {
        decision_id: id,
        answer: body.answer,
        actor,
        via,
        now: None,
    };
    match state.writer.answer_decision(&input).await {
        Ok(dec) => (StatusCode::OK, Json(dec)).into_response(),
        Err(e) => map_store_err(e),
    }
}

// Re-export Value to keep unused warning clean if needed.
#[allow(dead_code)]
fn _keep_value(_: Value) {}
