//! Axum HTTP/SSE/PWA routes for `qm-desk` (Sprint 1).

use std::convert::Infallible;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::{Extension, Path, Query, State};
use axum::http::{header, HeaderMap, HeaderValue, StatusCode};
use axum::middleware;
use axum::response::sse::{Event, Sse};
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use futures_util::stream::Stream;
use qm_assistant::{
    validate_public_url, AdmitMessageRequest, AssistantError, DraftExecutor, HostResolver,
    NotificationDispatcher, SystemHostResolver, TurnCoordinator, WatchControlHandle, WatchEngine,
};
use qm_core::{
    parse_timestamp_or_duration, AnswerDecisionInput, DraftConnector, DraftReconcileOutcome,
    DraftState, InputMode, InputSource, NotificationState, PushSubscriptionSummary,
    ReconcileAction, ReplyToRef, SessionRole, StreamCursor, WakeWindow, WatchOnTrigger,
    WatchProbeKind, WatchState, DEFAULT_STREAM_CATCHUP_LIMIT, DEFAULT_WATCH_INTERVAL_SECS,
};
use qm_store::{
    ApproveDraftInput, CreateWatchInput, DraftListFilter, EditDraftInput, Store, StoreError,
    UpsertPushSubscriptionInput, WatchListFilter, WriteStore,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio::sync::broadcast;
use tower_http::limit::RequestBodyLimitLayer;

use crate::assets::{
    build_csp_header, generate_csp_nonce, render_index_html, APP_CSS, APP_JS, ICON_SVG,
    MANIFEST_JSON, MODEL_JS, SW_JS,
};
use crate::auth::{tailscale_auth_middleware, AuthConfig, TailscalePeer};
use crate::webauthn::{PasskeyError, PasskeyManager};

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
    pub draft_executor: Arc<DraftExecutor>,
    pub passkeys: Arc<PasskeyManager>,
    pub watch_engine: Option<Arc<WatchEngine>>,
    pub watch_control: Option<WatchControlHandle>,
    pub notifier: Option<Arc<NotificationDispatcher>>,
    pub host_resolver: Option<Arc<dyn HostResolver>>,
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
        .route("/desk/sw.js", get(get_sw_js))
        .route("/desk/manifest.webmanifest", get(get_manifest))
        .route("/desk/icon.svg", get(get_icon_svg))
        .route("/desk/status", get(get_status))
        .route("/desk/snapshot", get(get_snapshot))
        .route("/desk/events", get(get_events))
        .route("/desk/messages", post(post_message))
        .route("/desk/rotate", post(post_rotate))
        .route("/desk/reconcile", post(post_reconcile))
        .route("/desk/auth/status", get(get_auth_status))
        .route("/desk/auth/enroll/options", post(post_enroll_options))
        .route("/desk/auth/enroll/finish", post(post_enroll_finish))
        .route("/desk/auth/login/options", post(post_login_options))
        .route("/desk/auth/login/finish", post(post_login_finish))
        .route("/desk/auth/logout", post(post_logout))
        .route("/v1/tasks/ready", get(get_tasks_ready))
        .route("/v1/tasks/{id}", get(get_task_detail))
        .route("/v1/decisions", get(get_decisions))
        .route("/v1/decisions/{id}/answer", post(post_decision_answer))
        .route("/v1/drafts", get(get_drafts))
        .route("/v1/drafts/{id}", get(get_draft).patch(patch_draft))
        .route(
            "/v1/drafts/{id}/assertion/options",
            post(post_draft_assertion_options),
        )
        .route("/v1/drafts/{id}/approve", post(post_draft_approve))
        .route("/v1/drafts/{id}/reject", post(post_draft_reject))
        .route("/v1/drafts/{id}/reconcile", post(post_draft_reconcile))
        .route("/v1/artifacts/{id}", get(get_artifact))
        .route("/v1/watches", get(get_watches).post(post_watch))
        .route("/v1/watches/{id}", get(get_watch_detail))
        .route("/v1/watches/{id}/check", post(post_watch_check))
        .route("/v1/watches/{id}/pause", post(post_watch_pause))
        .route("/v1/watches/{id}/resume", post(post_watch_resume))
        .route("/v1/watches/{id}/cancel", post(post_watch_cancel))
        .route("/v1/notifications", get(get_notifications))
        .route("/v1/notifications/test", post(post_notifications_test))
        .route("/v1/push/subscribe", post(post_push_subscribe))
        .route("/v1/push/subscribe/{id}", delete(delete_push_subscribe))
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

fn map_passkey_err(err: PasskeyError) -> Response {
    match err {
        PasskeyError::NoPasskeyEnrolled => {
            error_response(StatusCode::PRECONDITION_REQUIRED, err.to_string())
        }
        PasskeyError::PasskeyRequired(msg) | PasskeyError::VerificationFailed(msg) => {
            error_response(StatusCode::FORBIDDEN, msg)
        }
        PasskeyError::TargetBindingMismatch(msg) => error_response(StatusCode::CONFLICT, msg),
        PasskeyError::InvalidChallenge(msg) | PasskeyError::InvalidInput(msg) => {
            error_response(StatusCode::BAD_REQUEST, msg)
        }
        PasskeyError::Store(e) => map_store_err(e),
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

async fn get_sw_js() -> Response {
    (
        [
            (
                header::CONTENT_TYPE,
                "application/javascript; charset=utf-8",
            ),
            (header::CACHE_CONTROL, "no-store"),
            (header::X_CONTENT_TYPE_OPTIONS, "nosniff"),
            (
                header::HeaderName::from_static("service-worker-allowed"),
                "/desk",
            ),
        ],
        SW_JS,
    )
        .into_response()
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
    let pending_drafts = state
        .reader
        .list_drafts(&DraftListFilter {
            include_terminal: false,
            limit: 50,
            ..Default::default()
        })
        .await
        .unwrap_or_default();
    let pending_drafts_view: Vec<Value> = pending_drafts
        .iter()
        .map(|d| {
            let mut v = serde_json::to_value(d).unwrap_or(Value::Null);
            if let Some(obj) = v.as_object_mut() {
                obj.insert(
                    "requires_passkey".to_string(),
                    json!(state.passkeys.requires_passkey_for_draft(d)),
                );
            }
            v
        })
        .collect();
    let active_watches = state
        .reader
        .list_watches(&WatchListFilter {
            include_terminal: false,
            limit: 50,
            ..Default::default()
        })
        .await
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
            "pending_drafts": pending_drafts_view,
            "active_watches": active_watches,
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

// ---------------------------------------------------------------------------
// Draft-Before-Send & Approval Endpoints (/v1/drafts/*, /v1/artifacts/*)
// ---------------------------------------------------------------------------

#[derive(Debug, Deserialize)]
struct ListDraftsQuery {
    state: Option<String>,
    connector: Option<String>,
    #[serde(default)]
    include_terminal: bool,
    limit: Option<i64>,
}

async fn get_drafts(State(state): State<AppState>, Query(q): Query<ListDraftsQuery>) -> Response {
    let parsed_state = match q.state.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        Some(raw) => match DraftState::parse(raw) {
            Ok(s) => Some(s),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    let parsed_connector = match q
        .connector
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => match DraftConnector::parse(raw) {
            Ok(c) => Some(c),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };

    let filter = DraftListFilter {
        state: parsed_state,
        connector: parsed_connector,
        include_terminal: q.include_terminal,
        limit: q.limit.unwrap_or(100),
    };
    match state.reader.list_drafts(&filter).await {
        Ok(items) => {
            let enriched: Vec<Value> = items
                .iter()
                .map(|d| {
                    let mut v = serde_json::to_value(d).unwrap_or(Value::Null);
                    if let Some(obj) = v.as_object_mut() {
                        obj.insert(
                            "requires_passkey".to_string(),
                            json!(state.passkeys.requires_passkey_for_draft(d)),
                        );
                    }
                    v
                })
                .collect();
            (StatusCode::OK, Json(enriched)).into_response()
        }
        Err(e) => map_store_err(e),
    }
}

async fn get_draft(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    let draft = match state.reader.get_draft(&id).await {
        Ok(d) => d,
        Err(e) => return map_store_err(e),
    };
    let delivery_artifact = match &draft.delivery_artifact_id {
        Some(art_id) => state.reader.get_evidence_artifact(art_id).await.ok(),
        None => None,
    };
    let requires_passkey = state.passkeys.requires_passkey_for_draft(&draft);
    let enrolled_count = state.passkeys.enrolled_count().await.unwrap_or(0);
    (
        StatusCode::OK,
        Json(json!({
            "draft": draft,
            "requires_passkey": requires_passkey,
            "passkey_policy": state.passkeys.passkey_policy().policy.as_str(),
            "passkey_enrolled_count": enrolled_count,
            "delivery_artifact": delivery_artifact,
        })),
    )
        .into_response()
}

#[derive(Debug, Deserialize)]
struct PatchDraftBody {
    expected_revision: i32,
    #[serde(default)]
    target_summary: Option<String>,
    #[serde(default)]
    payload_json: Option<Value>,
    #[serde(default)]
    rationale: Option<String>,
    #[serde(default)]
    actor: String,
}

async fn patch_draft(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Path(id): Path<String>,
    Json(body): Json<PatchDraftBody>,
) -> Response {
    let actor = resolve_operator_actor(&body.actor, peer.as_ref().map(|e| &e.0));
    let updated = match state
        .writer
        .edit_draft(&EditDraftInput {
            draft_id: id.clone(),
            expected_revision: body.expected_revision,
            target_summary: body.target_summary,
            payload_json: body.payload_json,
            rationale: body.rationale,
            actor,
            now: None,
        })
        .await
    {
        Ok(d) => d,
        Err(e) => return map_store_err(e),
    };

    // Editing bumps revision & payload_sha256 -> invalidate all prior WebAuthn challenges!
    state
        .passkeys
        .invalidate_draft_challenges(&updated.draft_id)
        .await;

    let requires_passkey = state.passkeys.requires_passkey_for_draft(&updated);
    (
        StatusCode::OK,
        Json(json!({
            "draft": updated,
            "requires_passkey": requires_passkey,
        })),
    )
        .into_response()
}

async fn post_draft_assertion_options(
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let draft = match state.reader.get_draft(&id).await {
        Ok(d) => d,
        Err(e) => return map_store_err(e),
    };
    if draft.state != DraftState::PendingReview {
        return error_response(
            StatusCode::CONFLICT,
            format!(
                "draft {} is in state {}, not pending_review",
                draft.draft_id, draft.state
            ),
        );
    }
    match state.passkeys.start_draft_assertion(&draft).await {
        Ok(opts) => (StatusCode::OK, Json(opts)).into_response(),
        Err(e) => map_passkey_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct ApproveDraftBody {
    expected_revision: i32,
    expected_digest: String,
    #[serde(default)]
    challenge_id: Option<String>,
    #[serde(default)]
    credential: Option<Value>,
    #[serde(default)]
    actor: String,
    #[serde(default)]
    via: String,
}

async fn post_draft_approve(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Path(id): Path<String>,
    Json(body): Json<ApproveDraftBody>,
) -> Response {
    let draft = match state.reader.get_draft(&id).await {
        Ok(d) => d,
        Err(e) => return map_store_err(e),
    };

    // Fast 409 Conflict check on stale revision or stale payload_sha256 BEFORE passkey check.
    if draft.state != DraftState::PendingReview {
        return error_response(
            StatusCode::CONFLICT,
            format!(
                "draft {} is in state {}, not pending_review",
                draft.draft_id, draft.state
            ),
        );
    }
    if body.expected_revision != draft.revision {
        return error_response(
            StatusCode::CONFLICT,
            format!(
                "stale revision on approve: expected {}, current {}",
                body.expected_revision, draft.revision
            ),
        );
    }
    let expected_digest = body.expected_digest.trim().to_ascii_lowercase();
    if expected_digest != draft.payload_sha256 {
        return error_response(
            StatusCode::CONFLICT,
            format!(
                "stale payload_sha256 on approve: expected {}, current {}",
                expected_digest, draft.payload_sha256
            ),
        );
    }

    let requires_passkey = state.passkeys.requires_passkey_for_draft(&draft);
    let mut webauthn_verified = false;
    let mut verified_challenge_id: Option<String> = None;

    if requires_passkey {
        // Fail closed when zero passkeys are enrolled rather than silently downgrading!
        match state.passkeys.enrolled_count().await {
            Ok(0) => return map_passkey_err(PasskeyError::NoPasskeyEnrolled),
            Err(e) => return map_passkey_err(e),
            Ok(_) => {}
        }

        let Some(challenge_id) = body
            .challenge_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return map_passkey_err(PasskeyError::PasskeyRequired(format!(
                "draft {} ({} / {}, class {}) requires a WebAuthn passkey assertion under passkey_policy={}",
                draft.draft_id,
                draft.connector,
                draft.action_kind,
                draft.risk_class.as_u8(),
                state.passkeys.passkey_policy().policy
            )));
        };
        let Some(cred_json) = body.credential.as_ref() else {
            return map_passkey_err(PasskeyError::PasskeyRequired(
                "missing WebAuthn `credential` assertion payload".into(),
            ));
        };

        if let Err(e) = state
            .passkeys
            .verify_draft_assertion(
                challenge_id,
                &draft.draft_id,
                draft.revision,
                &draft.payload_sha256,
                cred_json,
            )
            .await
        {
            return map_passkey_err(e);
        }
        webauthn_verified = true;
        verified_challenge_id = Some(challenge_id.to_string());
    }

    let actor = resolve_operator_actor(&body.actor, peer.as_ref().map(|e| &e.0));
    let via = if !body.via.trim().is_empty() {
        body.via.trim().to_string()
    } else if webauthn_verified {
        "desk_webauthn".to_string()
    } else {
        "desk_session".to_string()
    };

    // 1. Transition PendingReview -> Approved (DB CHECK enforces approved_digest == payload_sha256).
    let approved = match state
        .writer
        .approve_draft(&ApproveDraftInput {
            draft_id: draft.draft_id.clone(),
            expected_revision: body.expected_revision,
            expected_digest,
            actor: actor.clone(),
            actor_role: SessionRole::Operator,
            via,
            webauthn_challenge_id: verified_challenge_id,
            webauthn_verified,
            passkey_policy: state.passkeys.passkey_policy(),
            now: None,
        })
        .await
    {
        Ok(d) => d,
        Err(e) => return map_store_err(e),
    };

    state
        .passkeys
        .invalidate_draft_challenges(&approved.draft_id)
        .await;

    // 2. Execute approved draft via DraftExecutor (exclusive lease + write-ahead idempotency + receipt).
    match state
        .draft_executor
        .execute_approved_draft(&approved.draft_id, &actor)
        .await
    {
        Ok(exec_res) => (StatusCode::OK, Json(exec_res)).into_response(),
        Err(e) => map_assistant_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct RejectDraftBody {
    #[serde(default)]
    reason: String,
    #[serde(default)]
    actor: String,
}

async fn post_draft_reject(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Path(id): Path<String>,
    Json(body): Json<RejectDraftBody>,
) -> Response {
    let actor = resolve_operator_actor(&body.actor, peer.as_ref().map(|e| &e.0));
    match state.writer.reject_draft(&id, &actor, &body.reason).await {
        Ok(d) => {
            state
                .passkeys
                .invalidate_draft_challenges(&d.draft_id)
                .await;
            (StatusCode::OK, Json(d)).into_response()
        }
        Err(e) => map_store_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct ReconcileDraftBody {
    #[serde(default)]
    outcome: Option<String>,
    #[serde(default)]
    note: String,
    #[serde(default)]
    external_id: Option<String>,
    #[serde(default)]
    external_url: Option<String>,
    #[serde(default)]
    actor: String,
}

async fn post_draft_reconcile(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Path(id): Path<String>,
    Json(body): Json<ReconcileDraftBody>,
) -> Response {
    let manual_override = match body
        .outcome
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => match DraftReconcileOutcome::parse(raw) {
            Ok(o) => Some(o),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    let actor = resolve_operator_actor(&body.actor, peer.as_ref().map(|e| &e.0));
    match state
        .draft_executor
        .reconcile_uncertain_draft(
            &id,
            &actor,
            manual_override,
            &body.note,
            body.external_id.as_deref(),
            body.external_url.as_deref(),
        )
        .await
    {
        Ok(res) => (StatusCode::OK, Json(res)).into_response(),
        Err(e) => map_assistant_err(e),
    }
}

async fn get_artifact(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    match state.reader.get_evidence_artifact(&id).await {
        Ok(art) => (StatusCode::OK, Json(art)).into_response(),
        Err(e) => map_store_err(e),
    }
}

// ---------------------------------------------------------------------------
// WebAuthn Passkey Enrollment & Login Session Endpoints (/desk/auth/*)
// ---------------------------------------------------------------------------

async fn get_auth_status(State(state): State<AppState>, headers: HeaderMap) -> Response {
    let session = match PasskeyManager::extract_session_token(&headers) {
        Some(tok) => state.passkeys.lookup_session(&tok).await.ok().flatten(),
        None => None,
    };
    match state.passkeys.status_json(session.as_ref()).await {
        Ok(val) => (StatusCode::OK, Json(val)).into_response(),
        Err(e) => map_passkey_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct EnrollOptionsBody {
    #[serde(default)]
    label: String,
    #[serde(default)]
    username: String,
}

async fn post_enroll_options(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Json(body): Json<EnrollOptionsBody>,
) -> Response {
    let label = if body.label.trim().is_empty() {
        peer.as_ref()
            .map(|p| format!("{} passkey", p.0.device_name))
            .unwrap_or_else(|| "Operator Passkey".to_string())
    } else {
        body.label
    };
    let username = if body.username.trim().is_empty() {
        peer.as_ref()
            .map(|p| p.0.login_name.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "operator".to_string())
    } else {
        body.username
    };
    match state.passkeys.start_enrollment(&label, &username).await {
        Ok(opts) => (StatusCode::OK, Json(opts)).into_response(),
        Err(e) => map_passkey_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct EnrollFinishBody {
    challenge_id: String,
    credential: Value,
}

async fn post_enroll_finish(
    State(state): State<AppState>,
    Json(body): Json<EnrollFinishBody>,
) -> Response {
    match state
        .passkeys
        .finish_enrollment(&body.challenge_id, &body.credential)
        .await
    {
        Ok(cred) => (
            StatusCode::CREATED,
            Json(json!({
                "credential_id": cred.credential_id,
                "label": cred.label,
                "created_at": cred.created_at,
            })),
        )
            .into_response(),
        Err(e) => map_passkey_err(e),
    }
}

async fn post_login_options(State(state): State<AppState>) -> Response {
    match state.passkeys.start_login().await {
        Ok(opts) => (StatusCode::OK, Json(opts)).into_response(),
        Err(e) => map_passkey_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct LoginFinishBody {
    challenge_id: String,
    credential: Value,
}

async fn post_login_finish(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Json(body): Json<LoginFinishBody>,
) -> Response {
    let device_name = peer
        .as_ref()
        .map(|p| p.0.device_name.as_str())
        .unwrap_or("local-unix");
    let login_name = peer
        .as_ref()
        .map(|p| p.0.login_name.as_str())
        .unwrap_or("operator");

    match state
        .passkeys
        .finish_login(
            &body.challenge_id,
            &body.credential,
            device_name,
            login_name,
        )
        .await
    {
        Ok((raw_token, sess)) => {
            let cookie = state.passkeys.build_session_cookie_header(&raw_token);
            let mut res = (StatusCode::OK, Json(json!({ "session": sess }))).into_response();
            if let Ok(hv) = HeaderValue::from_str(&cookie) {
                res.headers_mut().insert(header::SET_COOKIE, hv);
            }
            res
        }
        Err(e) => map_passkey_err(e),
    }
}

async fn post_logout(State(state): State<AppState>, headers: HeaderMap) -> Response {
    if let Some(tok) = PasskeyManager::extract_session_token(&headers) {
        let _ = state.passkeys.logout(&tok).await;
    }
    let clear = state.passkeys.build_clear_session_cookie_header();
    let mut res = (StatusCode::OK, Json(json!({ "logged_out": true }))).into_response();
    if let Ok(hv) = HeaderValue::from_str(&clear) {
        res.headers_mut().insert(header::SET_COOKIE, hv);
    }
    res
}

fn resolve_operator_actor(explicit: &str, peer: Option<&TailscalePeer>) -> String {
    let trimmed = explicit.trim();
    if !trimmed.is_empty() {
        return trimmed.to_string();
    }
    if let Some(p) = peer {
        if !p.login_name.trim().is_empty() {
            return p.login_name.trim().to_string();
        }
        if !p.device_name.trim().is_empty() {
            return p.device_name.trim().to_string();
        }
    }
    "operator".to_string()
}

// ---------------------------------------------------------------------------
// Sprint 3: Watches & Routines API (`/v1/watches*`)
// ---------------------------------------------------------------------------

#[derive(Debug, Deserialize)]
struct WatchesQuery {
    state: Option<String>,
    probe_kind: Option<String>,
    include_terminal: Option<bool>,
    limit: Option<i64>,
}

async fn get_watches(State(state): State<AppState>, Query(q): Query<WatchesQuery>) -> Response {
    let parsed_state = match q.state.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        Some(raw) => match WatchState::parse(raw) {
            Ok(s) => Some(s),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    let parsed_kind = match q
        .probe_kind
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => match WatchProbeKind::parse(raw) {
            Ok(k) => Some(k),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    let filter = WatchListFilter {
        state: parsed_state,
        probe_kind: parsed_kind,
        include_terminal: q.include_terminal.unwrap_or(false),
        limit: q.limit.unwrap_or(100),
    };
    match state.reader.list_watches(&filter).await {
        Ok(list) => (StatusCode::OK, Json(list)).into_response(),
        Err(e) => map_store_err(e),
    }
}

#[derive(Debug, Deserialize)]
struct CreateWatchBody {
    label: String,
    probe_kind: String,
    probe_spec_json: Value,
    #[serde(default)]
    on_trigger: Option<String>,
    #[serde(default)]
    interval_secs: Option<i32>,
    #[serde(default)]
    max_triggers: Option<i32>,
    #[serde(default)]
    wake_window: Option<WakeWindow>,
    #[serde(default)]
    initial_cursor: Option<Value>,
    #[serde(default)]
    task_id: Option<String>,
    #[serde(default)]
    source_turn_id: Option<String>,
    #[serde(default)]
    root_correlation_id: Option<String>,
    #[serde(default)]
    causal_depth: Option<i32>,
    #[serde(default)]
    expires_at: Option<String>,
}

async fn post_watch(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Json(body): Json<CreateWatchBody>,
) -> Response {
    let probe_kind = match WatchProbeKind::parse(&body.probe_kind) {
        Ok(k) => k,
        Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
    };
    let on_trigger = match body
        .on_trigger
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => match WatchOnTrigger::parse(raw) {
            Ok(o) => o,
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => WatchOnTrigger::WakeAssistant,
    };
    let now = std::time::SystemTime::now();
    let expires_at = match body
        .expires_at
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => match parse_timestamp_or_duration(raw, now) {
            Ok(ts) => Some(ts),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e),
        },
        None => None,
    };
    let actor = resolve_operator_actor("", peer.as_ref().map(|p| &p.0));

    match state
        .writer
        .arm_watch(&CreateWatchInput {
            label: body.label,
            probe_kind,
            probe_spec_json: body.probe_spec_json,
            on_trigger,
            interval_secs: body.interval_secs.unwrap_or(DEFAULT_WATCH_INTERVAL_SECS),
            max_triggers: body.max_triggers,
            wake_window: body.wake_window,
            initial_cursor: body.initial_cursor,
            task_id: body.task_id,
            source_turn_id: body.source_turn_id,
            root_correlation_id: body.root_correlation_id.unwrap_or_default(),
            causal_depth: body.causal_depth,
            next_check_at: None,
            expires_at,
            actor,
            now: Some(now),
        })
        .await
    {
        Ok(watch) => {
            if let Some(ctrl) = &state.watch_control {
                ctrl.wake_now();
            }
            (StatusCode::CREATED, Json(watch)).into_response()
        }
        Err(e) => map_store_err(e),
    }
}

async fn get_watch_detail(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    let watch = match state.reader.get_watch(&id).await {
        Ok(w) => w,
        Err(e) => return map_store_err(e),
    };
    let evaluations = state
        .reader
        .list_watch_evaluations(&watch.watch_id, 20)
        .await
        .unwrap_or_default();
    (
        StatusCode::OK,
        Json(json!({
            "watch": watch,
            "evaluations": evaluations,
        })),
    )
        .into_response()
}

async fn post_watch_check(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    if let Some(ctrl) = &state.watch_control {
        match ctrl.force_check(id.clone()).await {
            Ok(res) => {
                return (
                    StatusCode::OK,
                    Json(json!({
                        "watch": res.watch,
                        "evaluation": res.evaluation,
                        "emit_trigger": res.emit_trigger,
                        "trigger_event_id": res.trigger_event_id,
                    })),
                )
                    .into_response();
            }
            Err(e) => return error_response(StatusCode::CONFLICT, e),
        }
    }
    if let Some(engine) = &state.watch_engine {
        match engine.force_check_watch(&id).await {
            Ok(res) => {
                return (
                    StatusCode::OK,
                    Json(json!({
                        "watch": res.watch,
                        "evaluation": res.evaluation,
                        "emit_trigger": res.emit_trigger,
                        "trigger_event_id": res.trigger_event_id,
                    })),
                )
                    .into_response();
            }
            Err(e) => return error_response(StatusCode::CONFLICT, e),
        }
    }
    error_response(
        StatusCode::SERVICE_UNAVAILABLE,
        "watch engine is not configured on this server",
    )
}

async fn post_watch_pause(
    State(state): State<AppState>,
    Path(id): Path<String>,
    peer: Option<Extension<TailscalePeer>>,
) -> Response {
    let actor = resolve_operator_actor("", peer.as_ref().map(|p| &p.0));
    match state.writer.pause_watch(&id, &actor, None).await {
        Ok(w) => (StatusCode::OK, Json(w)).into_response(),
        Err(e) => map_store_err(e),
    }
}

async fn post_watch_resume(
    State(state): State<AppState>,
    Path(id): Path<String>,
    peer: Option<Extension<TailscalePeer>>,
) -> Response {
    let actor = resolve_operator_actor("", peer.as_ref().map(|p| &p.0));
    match state.writer.resume_watch(&id, None, &actor, None).await {
        Ok(w) => {
            if let Some(ctrl) = &state.watch_control {
                ctrl.wake_now();
            }
            (StatusCode::OK, Json(w)).into_response()
        }
        Err(e) => map_store_err(e),
    }
}

#[derive(Debug, Deserialize, Default)]
struct CancelWatchBody {
    #[serde(default)]
    reason: String,
}

async fn post_watch_cancel(
    State(state): State<AppState>,
    Path(id): Path<String>,
    peer: Option<Extension<TailscalePeer>>,
    body: Option<Json<CancelWatchBody>>,
) -> Response {
    let actor = resolve_operator_actor("", peer.as_ref().map(|p| &p.0));
    let reason = body.map(|b| b.0.reason).unwrap_or_default();
    match state.writer.cancel_watch(&id, &reason, &actor, None).await {
        Ok(w) => (StatusCode::OK, Json(w)).into_response(),
        Err(e) => map_store_err(e),
    }
}

// ---------------------------------------------------------------------------
// Sprint 3: Coalesced Notifications & Web Push API (`/v1/notifications`, `/v1/push/*`)
// ---------------------------------------------------------------------------

#[derive(Debug, Deserialize)]
struct NotificationsQuery {
    state: Option<String>,
    limit: Option<i64>,
}

async fn get_notifications(
    State(state): State<AppState>,
    Query(q): Query<NotificationsQuery>,
) -> Response {
    let parsed_state = match q.state.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        Some(raw) => match NotificationState::parse(raw) {
            Ok(s) => Some(s),
            Err(e) => return error_response(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    let episodes = match state
        .reader
        .list_notifications(parsed_state, q.limit.unwrap_or(50))
        .await
    {
        Ok(list) => list,
        Err(e) => return map_store_err(e),
    };
    let subs: Vec<PushSubscriptionSummary> = state
        .reader
        .list_push_subscriptions()
        .await
        .unwrap_or_default()
        .iter()
        .map(PushSubscriptionSummary::from)
        .collect();
    let vapid_public_key = state
        .notifier
        .as_ref()
        .and_then(|n| n.vapid_public_key())
        .map(ToString::to_string);
    let quiet_hours = state
        .notifier
        .as_ref()
        .and_then(|n| n.quiet_hours())
        .cloned();

    (
        StatusCode::OK,
        Json(json!({
            "episodes": episodes,
            "subscriptions": subs,
            "vapid_public_key": vapid_public_key,
            "quiet_hours": quiet_hours,
        })),
    )
        .into_response()
}

#[derive(Debug, Deserialize)]
struct PushSubscribeBody {
    #[serde(default)]
    device_name: String,
    endpoint: String,
    #[serde(default)]
    p256dh: String,
    #[serde(default)]
    auth_secret: String,
    #[serde(default)]
    keys: Option<PushSubscribeKeys>,
}

#[derive(Debug, Deserialize)]
struct PushSubscribeKeys {
    #[serde(default)]
    p256dh: String,
    #[serde(default)]
    auth: String,
}

async fn post_push_subscribe(
    State(state): State<AppState>,
    peer: Option<Extension<TailscalePeer>>,
    Json(body): Json<PushSubscribeBody>,
) -> Response {
    let device_name = if body.device_name.trim().is_empty() {
        peer.as_ref()
            .map(|p| p.0.device_name.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "desk-pwa".to_string())
    } else {
        body.device_name
    };
    let p256dh = if !body.p256dh.trim().is_empty() {
        body.p256dh
    } else {
        body.keys
            .as_ref()
            .map(|k| k.p256dh.clone())
            .unwrap_or_default()
    };
    let auth_secret = if !body.auth_secret.trim().is_empty() {
        body.auth_secret
    } else {
        body.keys
            .as_ref()
            .map(|k| k.auth.clone())
            .unwrap_or_default()
    };

    let default_resolver = SystemHostResolver;
    let resolver: &dyn HostResolver = match &state.host_resolver {
        Some(r) => r.as_ref(),
        None => &default_resolver,
    };
    let validated_endpoint = match validate_public_url(&body.endpoint, true, resolver).await {
        Ok(v) => v.url.to_string(),
        Err(e) => {
            return error_response(
                StatusCode::BAD_REQUEST,
                format!("invalid push endpoint: {e}"),
            );
        }
    };

    match state
        .writer
        .upsert_push_subscription(&UpsertPushSubscriptionInput {
            device_name,
            endpoint: validated_endpoint,
            p256dh,
            auth_secret,
            now: None,
        })
        .await
    {
        Ok(sub) => {
            // Never return p256dh/auth_secret in HTTP response!
            let summary = PushSubscriptionSummary::from(&sub);
            (StatusCode::CREATED, Json(summary)).into_response()
        }
        Err(e) => map_store_err(e),
    }
}

async fn delete_push_subscribe(State(state): State<AppState>, Path(id): Path<String>) -> Response {
    match state.writer.delete_push_subscription(&id).await {
        Ok(true) => (
            StatusCode::OK,
            Json(json!({ "deleted": true, "sub_id": id })),
        )
            .into_response(),
        Ok(false) => error_response(
            StatusCode::NOT_FOUND,
            format!("subscription {id} not found"),
        ),
        Err(e) => map_store_err(e),
    }
}

#[derive(Debug, Deserialize, Default)]
struct TestNotificationBody {
    #[serde(default)]
    title: String,
    #[serde(default)]
    body: String,
}

async fn post_notifications_test(
    State(state): State<AppState>,
    body: Option<Json<TestNotificationBody>>,
) -> Response {
    let Some(notifier) = &state.notifier else {
        return error_response(
            StatusCode::SERVICE_UNAVAILABLE,
            "notification dispatcher is not configured",
        );
    };
    let req = body.map(|b| b.0).unwrap_or_default();
    let title = if req.title.trim().is_empty() {
        "Quartermaster Desk Test"
    } else {
        req.title.trim()
    };
    let msg = if req.body.trim().is_empty() {
        "Push & desktop notifications are active."
    } else {
        req.body.trim()
    };
    match notifier.dispatch_test(title, msg).await {
        Ok(ep) => (StatusCode::OK, Json(ep)).into_response(),
        Err(e) => map_store_err(e),
    }
}
