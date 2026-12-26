//! Postgres persistence for Sprint 1 assistant threads, transactional
//! idempotent input admission, turn lifecycle, carry/foldback state, and
//! render-only UI stream events (`0007_assistant_core.sql`).

use std::time::SystemTime;

use qm_core::{
    admit_input, format_system_time_rfc3339, is_valid_input_id, is_valid_stream_id,
    is_valid_thread_id, is_valid_turn_id, AdmitInputCommand, CarryExchange, CarryRing, DeskInput,
    DeskStreamEvent, DeskThread, DeskTurn, DomainError, InputMode, InputSource, InputState,
    ParallelFoldback, ReconcileAction, ReplyToRef, RunnerKind, StreamEventKind, TurnState,
    ENVELOPE_VERSION,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio_postgres::{Client, Config as PgConfig, IsolationLevel, NoTls, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::WriteStore;

const DESK_INPUT_IDEM_FAMILY: &str = "desk_input_admit";

/// Namespace for the single-supervisor PostgreSQL session advisory lock held
/// for the lifetime of a `qm-desk` process.
pub const DESK_SUPERVISOR_LOCK_NAMESPACE: &str = "qm_desk_supervisor";

/// Dedicated session-level PostgreSQL advisory lock ensuring only one `qm-desk`
/// supervisor runs against a given database at a time.
///
/// The session lock is held on a dedicated Postgres connection outside the
/// shared pool; dropping the guard closes the connection and releases the lock
/// automatically, or callers can call [`Self::release`] on clean shutdown.
pub struct DeskSupervisorLock {
    client: Option<Client>,
    lock_id: i64,
    conn_handle: Option<tokio::task::JoinHandle<()>>,
}

impl DeskSupervisorLock {
    /// Returns the PostgreSQL advisory lock key held by this guard.
    pub fn lock_id(&self) -> i64 {
        self.lock_id
    }

    /// Explicitly unlocks the advisory lock and closes the dedicated session.
    pub async fn release(mut self) {
        if let Some(client) = self.client.take() {
            let _ = client
                .execute("SELECT pg_advisory_unlock($1)", &[&self.lock_id])
                .await;
            drop(client);
        }
        if let Some(handle) = self.conn_handle.take() {
            let _ = handle.await;
        }
    }
}

impl Drop for DeskSupervisorLock {
    fn drop(&mut self) {
        drop(self.client.take());
        if let Some(handle) = self.conn_handle.take() {
            handle.abort();
        }
    }
}

/// Input request for transactional admission into `qm.desk_inputs`.
#[derive(Debug, Clone)]
pub struct AdmitDeskInputRequest {
    pub input_id: String,
    pub thread_id: String,
    pub client_id: String,
    pub source: InputSource,
    pub mode: InputMode,
    pub text_body: String,
    pub reply_to: Option<ReplyToRef>,
    pub attachment_ids: Vec<String>,
    pub causation_event_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: i32,
}

/// Result of [`WriteStore::admit_desk_input`].
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AdmitDeskInputResult {
    pub input: DeskInput,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stream_event: Option<DeskStreamEvent>,
    pub deduped: bool,
}

/// Request to start a desk turn atomically BEFORE dispatching to a runner.
#[derive(Debug, Clone)]
pub struct StartDeskTurnRequest {
    pub thread_id: String,
    pub input_id: String,
    pub lane: String,
    pub runner_kind: RunnerKind,
    pub model: String,
    pub runner_session_id: String,
    pub causation_event_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: i32,
}

/// Result of [`WriteStore::start_desk_turn`].
#[derive(Debug, Clone)]
pub struct StartDeskTurnResult {
    pub turn: DeskTurn,
    pub input: DeskInput,
    pub stream_events: Vec<DeskStreamEvent>,
}

/// Request to settle/complete a desk turn and update carry/foldbacks atomically.
#[derive(Debug, Clone)]
pub struct CompleteDeskTurnRequest {
    pub turn_id: String,
    pub input_id: String,
    pub assistant_text: String,
    pub tool_summary: Value,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub runner_session_id: Option<String>,
    pub is_parallel: bool,
}

/// Result of [`WriteStore::complete_desk_turn`].
#[derive(Debug, Clone)]
pub struct CompleteDeskTurnResult {
    pub turn: DeskTurn,
    pub input: DeskInput,
    pub carry: CarryRing,
    pub stream_events: Vec<DeskStreamEvent>,
}

/// Result of [`WriteStore::reconcile_uncertain_input`].
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ReconcileDeskInputResult {
    pub reconciled: DeskInput,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub retry_input: Option<DeskInput>,
    pub stream_events: Vec<DeskStreamEvent>,
}

/// Point-in-time stream snapshot returned for `/desk/snapshot`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StreamSnapshotData {
    pub thread: DeskThread,
    pub stream_id: String,
    pub base_seq: i64,
    pub last_seq: i64,
    pub cursor: String,
    pub events: Vec<DeskStreamEvent>,
    pub uncertain_inputs: Vec<DeskInput>,
    pub carry: CarryRing,
}

const SELECT_THREAD_COLS: &str = "\
    thread_id, title, stream_id, runner_kind, model, lane_epoch, created_at, updated_at";

pub(crate) const SELECT_INPUT_COLS: &str = "\
    input_id, thread_id, client_id, source, mode, lane, state, text_body, payload_sha256, \
    reply_to_json::text, attachment_ids::text, turn_id, causation_event_id, root_correlation_id, \
    causal_depth, reconcile_note, admitted_at, started_at, ended_at, updated_at";

pub(crate) const SELECT_TURN_COLS: &str = "\
    turn_id, thread_id, lane, lane_epoch, runner_kind, model, runner_session_id, state, \
    assistant_text, tool_summary_json::text, causation_event_id, root_correlation_id, causal_depth, \
    input_tokens, output_tokens, started_at, ended_at";

const SELECT_STREAM_COLS: &str = "\
    seq, stream_id, thread_id, kind, lane, turn_id, input_id, payload_json::text, created_at";

fn scan_thread(row: &Row) -> Result<DeskThread, StoreError> {
    let runner_raw: String = row.get(3);
    let created_at: SystemTime = row.get(6);
    let updated_at: SystemTime = row.get(7);
    Ok(DeskThread {
        thread_id: row.get(0),
        title: row.get(1),
        stream_id: row.get(2),
        runner_kind: RunnerKind::parse(&runner_raw)?,
        model: row.get(4),
        lane_epoch: row.get(5),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

pub(crate) fn scan_input(row: &Row) -> Result<DeskInput, StoreError> {
    let source_raw: String = row.get(3);
    let mode_raw: String = row.get(4);
    let state_raw: String = row.get(6);
    let reply_json: Option<String> = row.get(9);
    let reply_to: Option<ReplyToRef> = match reply_json {
        Some(raw) if raw != "null" => Some(
            serde_json::from_str(&raw)
                .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?,
        ),
        _ => None,
    };
    let attach_json: String = row.get(10);
    let attachment_ids: Vec<String> = serde_json::from_str(&attach_json)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let admitted_at: SystemTime = row.get(16);
    let started_at: Option<SystemTime> = row.get(17);
    let ended_at: Option<SystemTime> = row.get(18);
    let updated_at: SystemTime = row.get(19);
    Ok(DeskInput {
        input_id: row.get(0),
        thread_id: row.get(1),
        client_id: row.get(2),
        source: InputSource::parse(&source_raw)?,
        mode: InputMode::parse(&mode_raw)?,
        lane: row.get(5),
        state: InputState::parse(&state_raw)?,
        text_body: row.get(7),
        payload_sha256: row.get(8),
        reply_to,
        attachment_ids,
        turn_id: row.get(11),
        causation_event_id: row.get(12),
        root_correlation_id: row.get(13),
        causal_depth: row.get(14),
        reconcile_note: row.get(15),
        admitted_at: format_system_time_rfc3339(admitted_at),
        started_at: started_at.map(format_system_time_rfc3339),
        ended_at: ended_at.map(format_system_time_rfc3339),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

pub(crate) fn scan_turn(row: &Row) -> Result<DeskTurn, StoreError> {
    let runner_raw: String = row.get(4);
    let state_raw: String = row.get(7);
    let started_at: SystemTime = row.get(15);
    let ended_at: Option<SystemTime> = row.get(16);
    let tool_summary_raw: String = row.get(9);
    let tool_summary: Value = serde_json::from_str(&tool_summary_raw)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    Ok(DeskTurn {
        turn_id: row.get(0),
        thread_id: row.get(1),
        lane: row.get(2),
        lane_epoch: row.get(3),
        runner_kind: RunnerKind::parse(&runner_raw)?,
        model: row.get(5),
        runner_session_id: row.get(6),
        state: TurnState::parse(&state_raw)?,
        assistant_text: row.get(8),
        tool_summary,
        causation_event_id: row.get(10),
        root_correlation_id: row.get(11),
        causal_depth: row.get(12),
        input_tokens: row.get(13),
        output_tokens: row.get(14),
        started_at: format_system_time_rfc3339(started_at),
        ended_at: ended_at.map(format_system_time_rfc3339),
    })
}

fn scan_stream_event(row: &Row) -> Result<DeskStreamEvent, StoreError> {
    let kind_raw: String = row.get(3);
    let payload_raw: String = row.get(7);
    let payload: Value = serde_json::from_str(&payload_raw)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let created_at: SystemTime = row.get(8);
    Ok(DeskStreamEvent {
        seq: row.get(0),
        stream_id: row.get(1),
        thread_id: row.get(2),
        kind: StreamEventKind::parse(&kind_raw)?,
        lane: row.get(4),
        turn_id: row.get(5),
        input_id: row.get(6),
        payload,
        created_at: format_system_time_rfc3339(created_at),
    })
}

fn scan_carry(row: &Row) -> Result<CarryRing, StoreError> {
    let op_json: String = row.get(0);
    let auto_json: Option<String> = row.get(1);
    let fold_json: String = row.get(2);
    let operator_exchanges: Vec<CarryExchange> = serde_json::from_str(&op_json)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let latest_automated: Option<CarryExchange> = match auto_json {
        Some(raw) if raw != "null" => Some(
            serde_json::from_str(&raw)
                .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?,
        ),
        _ => None,
    };
    let pending_foldbacks: Vec<ParallelFoldback> = serde_json::from_str(&fold_json)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    Ok(CarryRing {
        operator_exchanges,
        latest_automated,
        pending_foldbacks,
    })
}

struct NewStreamEvent<'a> {
    stream_id: &'a str,
    thread_id: &'a str,
    kind: StreamEventKind,
    lane: &'a str,
    turn_id: Option<&'a str>,
    input_id: Option<&'a str>,
    payload: &'a Value,
    now: SystemTime,
}

async fn insert_stream_event_tx(
    tx: &Transaction<'_>,
    ev: NewStreamEvent<'_>,
) -> Result<DeskStreamEvent, StoreError> {
    let payload_str = serde_json::to_string(ev.payload)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let row = tx
        .query_one(
            &format!(
                "INSERT INTO qm.desk_stream_events \
                 (stream_id, thread_id, kind, lane, turn_id, input_id, payload_json, created_at) \
                 VALUES ($1, $2, $3, $4, $5, $6, $7::text::jsonb, $8) \
                 RETURNING {SELECT_STREAM_COLS}"
            ),
            &[
                &ev.stream_id,
                &ev.thread_id,
                &ev.kind.as_str(),
                &ev.lane,
                &ev.turn_id,
                &ev.input_id,
                &payload_str,
                &ev.now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert desk_stream_events",
            source,
        })?;
    scan_stream_event(&row)
}

async fn load_carry_tx(tx: &Transaction<'_>, thread_id: &str) -> Result<CarryRing, StoreError> {
    let row = tx
        .query_opt(
            "SELECT operator_exchanges::text, latest_automated::text, pending_foldbacks::text \
             FROM qm.desk_carry WHERE thread_id = $1",
            &[&thread_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load desk_carry",
            source,
        })?;
    match row {
        Some(r) => scan_carry(&r),
        None => Ok(CarryRing::default()),
    }
}

async fn save_carry_tx(
    tx: &Transaction<'_>,
    thread_id: &str,
    carry: &CarryRing,
    now: SystemTime,
) -> Result<(), StoreError> {
    let op_val = serde_json::to_string(&carry.operator_exchanges)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let auto_val: Option<String> = match &carry.latest_automated {
        Some(a) => Some(
            serde_json::to_string(a)
                .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?,
        ),
        None => None,
    };
    let fold_val = serde_json::to_string(&carry.pending_foldbacks)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;

    tx.execute(
        "INSERT INTO qm.desk_carry \
         (thread_id, operator_exchanges, latest_automated, pending_foldbacks, updated_at) \
         VALUES ($1, $2::text::jsonb, $3::text::jsonb, $4::text::jsonb, $5) \
         ON CONFLICT (thread_id) DO UPDATE \
         SET operator_exchanges = EXCLUDED.operator_exchanges, \
             latest_automated = EXCLUDED.latest_automated, \
             pending_foldbacks = EXCLUDED.pending_foldbacks, \
             updated_at = EXCLUDED.updated_at",
        &[&thread_id, &op_val, &auto_val, &fold_val, &now],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "upsert desk_carry",
        source,
    })?;
    Ok(())
}

// ---------------------------------------------------------------------------
// Read-only helpers shared by Store and WriteStore
// ---------------------------------------------------------------------------

async fn fetch_thread(
    client: &mut tokio_postgres::Client,
    thread_id: &str,
) -> Result<DeskThread, StoreError> {
    if !is_valid_thread_id(thread_id) {
        return Err(StoreError::Domain(DomainError::InvalidInput(format!(
            "invalid thread_id {thread_id:?}"
        ))));
    }
    let row = client
        .query_opt(
            &format!("SELECT {SELECT_THREAD_COLS} FROM qm.desk_threads WHERE thread_id = $1"),
            &[&thread_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "fetch desk_thread",
            source,
        })?;
    let Some(row) = row else {
        return Err(StoreError::NotFound(format!("desk thread {thread_id}")));
    };
    scan_thread(&row)
}

async fn fetch_threads(client: &mut tokio_postgres::Client) -> Result<Vec<DeskThread>, StoreError> {
    let rows = client
        .query(
            &format!("SELECT {SELECT_THREAD_COLS} FROM qm.desk_threads ORDER BY created_at ASC"),
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list desk_threads",
            source,
        })?;
    rows.iter().map(scan_thread).collect()
}

async fn fetch_stream_tail(
    client: &mut tokio_postgres::Client,
    stream_id: &str,
    after_seq: i64,
    limit: i64,
) -> Result<Vec<DeskStreamEvent>, StoreError> {
    if !is_valid_stream_id(stream_id) {
        return Err(StoreError::Domain(DomainError::InvalidInput(format!(
            "invalid stream_id {stream_id:?}"
        ))));
    }
    let clamped = limit.clamp(1, 2000);
    let rows = client
        .query(
            &format!(
                "SELECT {SELECT_STREAM_COLS} \
                 FROM qm.desk_stream_events \
                 WHERE stream_id = $1 AND seq > $2 \
                 ORDER BY seq ASC \
                 LIMIT $3"
            ),
            &[&stream_id, &after_seq, &clamped],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "tail desk_stream_events",
            source,
        })?;
    rows.iter().map(scan_stream_event).collect()
}

async fn fetch_snapshot(
    client: &mut tokio_postgres::Client,
    thread_id: &str,
    limit: i64,
) -> Result<StreamSnapshotData, StoreError> {
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin snapshot read tx",
            source,
        })?;
    let thread_row = tx
        .query_opt(
            &format!("SELECT {SELECT_THREAD_COLS} FROM qm.desk_threads WHERE thread_id = $1"),
            &[&thread_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "snapshot load thread",
            source,
        })?;
    let Some(thread_row) = thread_row else {
        tx.rollback().await.ok();
        return Err(StoreError::NotFound(format!("desk thread {thread_id}")));
    };
    let thread = scan_thread(&thread_row)?;
    let stream_id = thread.stream_id.clone();

    let bounds = tx
        .query_one(
            "SELECT COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0) \
             FROM qm.desk_stream_events WHERE stream_id = $1",
            &[&stream_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "snapshot stream bounds",
            source,
        })?;
    let base_seq: i64 = bounds.get(0);
    let last_seq: i64 = bounds.get(1);

    let clamped = limit.clamp(1, 1000);
    let event_rows = tx
        .query(
            &format!(
                "SELECT {SELECT_STREAM_COLS} FROM ( \
                     SELECT {SELECT_STREAM_COLS} \
                     FROM qm.desk_stream_events \
                     WHERE stream_id = $1 \
                     ORDER BY seq DESC \
                     LIMIT $2 \
                 ) sub ORDER BY seq ASC"
            ),
            &[&stream_id, &clamped],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "snapshot recent events",
            source,
        })?;
    let mut events = Vec::with_capacity(event_rows.len());
    for r in &event_rows {
        events.push(scan_stream_event(r)?);
    }

    let unc_rows = tx
        .query(
            &format!(
                "SELECT {SELECT_INPUT_COLS} \
                 FROM qm.desk_inputs \
                 WHERE thread_id = $1 AND state = 'uncertain' \
                 ORDER BY admitted_at ASC"
            ),
            &[&thread_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "snapshot uncertain inputs",
            source,
        })?;
    let mut uncertain_inputs = Vec::with_capacity(unc_rows.len());
    for r in &unc_rows {
        uncertain_inputs.push(scan_input(r)?);
    }

    let carry = load_carry_tx(&tx, thread_id).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit snapshot read tx",
        source,
    })?;

    Ok(StreamSnapshotData {
        cursor: format!("{stream_id}:{last_seq}"),
        thread,
        stream_id,
        base_seq,
        last_seq,
        events,
        uncertain_inputs,
        carry,
    })
}

async fn fetch_uncertain_inputs(
    client: &mut tokio_postgres::Client,
    thread_id: Option<&str>,
) -> Result<Vec<DeskInput>, StoreError> {
    let rows = match thread_id {
        Some(tid) => client
            .query(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
                     WHERE thread_id = $1 AND state = 'uncertain' \
                     ORDER BY admitted_at ASC"
                ),
                &[&tid],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list uncertain inputs by thread",
                source,
            })?,
        None => client
            .query(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
                     WHERE state = 'uncertain' \
                     ORDER BY admitted_at ASC"
                ),
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list all uncertain inputs",
                source,
            })?,
    };
    rows.iter().map(scan_input).collect()
}

// ---------------------------------------------------------------------------
// Store (read-only) methods
// ---------------------------------------------------------------------------

impl Store {
    pub async fn get_desk_thread(&self, thread_id: &str) -> Result<DeskThread, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_thread(&mut client, thread_id).await
    }

    pub async fn list_desk_threads(&self) -> Result<Vec<DeskThread>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_threads(&mut client).await
    }

    pub async fn tail_desk_stream_events(
        &self,
        stream_id: &str,
        after_seq: i64,
        limit: i64,
    ) -> Result<Vec<DeskStreamEvent>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_stream_tail(&mut client, stream_id, after_seq, limit).await
    }

    pub async fn desk_stream_snapshot(
        &self,
        thread_id: &str,
        limit: i64,
    ) -> Result<StreamSnapshotData, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_snapshot(&mut client, thread_id, limit).await
    }

    pub async fn list_uncertain_desk_inputs(
        &self,
        thread_id: Option<&str>,
    ) -> Result<Vec<DeskInput>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_uncertain_inputs(&mut client, thread_id).await
    }
}

// ---------------------------------------------------------------------------
// WriteStore methods
// ---------------------------------------------------------------------------

impl WriteStore {
    pub async fn get_desk_thread(&self, thread_id: &str) -> Result<DeskThread, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_thread(&mut client, thread_id).await
    }

    pub async fn list_desk_threads(&self) -> Result<Vec<DeskThread>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_threads(&mut client).await
    }

    pub async fn tail_desk_stream_events(
        &self,
        stream_id: &str,
        after_seq: i64,
        limit: i64,
    ) -> Result<Vec<DeskStreamEvent>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_stream_tail(&mut client, stream_id, after_seq, limit).await
    }

    pub async fn desk_stream_snapshot(
        &self,
        thread_id: &str,
        limit: i64,
    ) -> Result<StreamSnapshotData, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_snapshot(&mut client, thread_id, limit).await
    }

    pub async fn list_uncertain_desk_inputs(
        &self,
        thread_id: Option<&str>,
    ) -> Result<Vec<DeskInput>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_uncertain_inputs(&mut client, thread_id).await
    }

    /// Creates a new conversation thread and initializes its `qm.desk_carry` row.
    pub async fn create_desk_thread(
        &self,
        title: &str,
        runner_kind: RunnerKind,
        model: &str,
    ) -> Result<DeskThread, StoreError> {
        if !runner_kind.is_model_runner() {
            return Err(StoreError::Domain(DomainError::InvalidInput(format!(
                "thread runner_kind must be agy or pi, got {runner_kind}"
            ))));
        }
        let thread_id = self.next_protocol_id("thr")?;
        let stream_id = self.next_protocol_id("str")?;
        let now = self.now();
        let clean_title = if title.trim().is_empty() {
            "Main"
        } else {
            title.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_desk_thread tx",
                source,
            })?;
        let row = tx
            .query_one(
                &format!(
                    "INSERT INTO qm.desk_threads \
                     (thread_id, title, stream_id, runner_kind, model, lane_epoch, created_at, updated_at) \
                     VALUES ($1, $2, $3, $4, $5, 0, $6, $6) \
                     RETURNING {SELECT_THREAD_COLS}"
                ),
                &[
                    &thread_id,
                    &clean_title,
                    &stream_id,
                    &runner_kind.as_str(),
                    &model.trim(),
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert desk_thread",
                source,
            })?;
        tx.execute(
            "INSERT INTO qm.desk_carry (thread_id, updated_at) VALUES ($1, $2)",
            &[&thread_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert desk_carry",
            source,
        })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_desk_thread tx",
            source,
        })?;
        scan_thread(&row)
    }

    /// Returns the first existing thread or creates the default `'Main'` thread.
    pub async fn ensure_default_desk_thread(
        &self,
        runner_kind: RunnerKind,
        model: &str,
    ) -> Result<DeskThread, StoreError> {
        let existing = self.list_desk_threads().await?;
        if let Some(first) = existing.into_iter().next() {
            return Ok(first);
        }
        self.create_desk_thread("Main", runner_kind, model).await
    }

    /// Transactionally admits a desk input:
    /// - Validates via pure `qm_core::admit_input`
    /// - Enforces idempotency via `qm.idempotency_keys` (`desk_input_admit`, `input_id`)
    ///   - Identical `(input_id, payload_sha256)` => returns `deduped: true`
    ///   - Same `input_id`, different digest => returns `StoreError::KeyConflict`
    /// - Atomically writes `qm.desk_inputs` + `qm.desk_stream_events(input_admitted)`
    pub async fn admit_desk_input(
        &self,
        req: &AdmitDeskInputRequest,
    ) -> Result<AdmitDeskInputResult, StoreError> {
        let now = self.now();
        let transition = admit_input(
            AdmitInputCommand {
                input_id: req.input_id.clone(),
                thread_id: req.thread_id.clone(),
                client_id: req.client_id.clone(),
                source: req.source,
                mode: req.mode,
                text_body: req.text_body.clone(),
                reply_to: req.reply_to.clone(),
                attachment_ids: req.attachment_ids.clone(),
                causation_event_id: req.causation_event_id.clone(),
                root_correlation_id: req.root_correlation_id.clone(),
                causal_depth: req.causal_depth,
            },
            now,
        )?;
        let agg = transition.input;

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin admit_desk_input tx",
                source,
            })?;

        // Lock per-input advisory key to avoid concurrent insert races.
        let lock_key = qm_core::advisory_lock_id(DESK_INPUT_IDEM_FAMILY, &agg.input_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_key])
            .await
            .map_err(|source| StoreError::Query {
                context: "advisory lock desk_input_admit",
                source,
            })?;

        // Check existing idempotency key.
        if let Some(idem_row) = tx
            .query_opt(
                "SELECT request_digest, object_id \
                 FROM qm.idempotency_keys \
                 WHERE family = $1 AND client_key = $2",
                &[&DESK_INPUT_IDEM_FAMILY, &agg.input_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check desk_input idempotency key",
                source,
            })?
        {
            let existing_digest: String = idem_row.get(0);
            if existing_digest != agg.payload_sha256 {
                tx.rollback().await.ok();
                return Err(StoreError::KeyConflict {
                    family: DESK_INPUT_IDEM_FAMILY.to_string(),
                    key: agg.input_id,
                });
            }
            let existing_row = tx
                .query_one(
                    &format!("SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs WHERE input_id = $1"),
                    &[&agg.input_id],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "reload deduped desk_input",
                    source,
                })?;
            let existing_input = scan_input(&existing_row)?;
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit deduped admit_desk_input tx",
                source,
            })?;
            return Ok(AdmitDeskInputResult {
                input: existing_input,
                stream_event: None,
                deduped: true,
            });
        }

        // Verify target thread exists and fetch its stream_id.
        let thread_row = tx
            .query_opt(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&agg.thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup thread for admit_desk_input",
                source,
            })?;
        let Some(thread_row) = thread_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!(
                "desk thread {}",
                agg.thread_id
            )));
        };
        let stream_id: String = thread_row.get(0);

        let reply_json: Option<String> = match &agg.reply_to {
            Some(r) => Some(
                serde_json::to_string(r)
                    .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?,
            ),
            None => None,
        };
        let attach_json = serde_json::to_string(&agg.attachment_ids)
            .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;

        let input_row = tx
            .query_one(
                &format!(
                    "INSERT INTO qm.desk_inputs \
                     (input_id, thread_id, client_id, source, mode, lane, state, text_body, \
                      payload_sha256, reply_to_json, attachment_ids, causation_event_id, \
                      root_correlation_id, causal_depth, admitted_at, updated_at) \
                     VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text::jsonb, $11::text::jsonb, $12, $13, $14, $15, $15) \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[
                    &agg.input_id,
                    &agg.thread_id,
                    &agg.client_id,
                    &agg.source.as_str(),
                    &agg.mode.as_str(),
                    &agg.lane,
                    &agg.state.as_str(),
                    &agg.text_body,
                    &agg.payload_sha256,
                    &reply_json,
                    &attach_json,
                    &agg.causation_event_id,
                    &agg.root_correlation_id,
                    &agg.causal_depth,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert desk_inputs",
                source,
            })?;
        let admitted = scan_input(&input_row)?;

        let stream_event = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &agg.thread_id,
                kind: StreamEventKind::InputAdmitted,
                lane: &agg.lane,
                turn_id: None,
                input_id: Some(&agg.input_id),
                payload: &json!({
                    "input_id": admitted.input_id,
                    "client_id": admitted.client_id,
                    "source": admitted.source.as_str(),
                    "mode": admitted.mode.as_str(),
                    "state": admitted.state.as_str(),
                    "text_body": admitted.text_body,
                    "reply_to": admitted.reply_to,
                }),
                now,
            },
        )
        .await?;

        let result_json = json!({
            "input_id": admitted.input_id,
            "thread_id": admitted.thread_id,
            "stream_seq": stream_event.seq,
        })
        .to_string();
        tx.execute(
            "INSERT INTO qm.idempotency_keys \
             (family, client_key, schema_v, request_digest, object_id, result_json, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7)",
            &[
                &DESK_INPUT_IDEM_FAMILY,
                &agg.input_id,
                &ENVELOPE_VERSION,
                &agg.payload_sha256,
                &agg.input_id,
                &result_json,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert desk_input idempotency key",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit admit_desk_input tx",
            source,
        })?;

        Ok(AdmitDeskInputResult {
            input: admitted,
            stream_event: Some(stream_event),
            deduped: false,
        })
    }

    pub async fn get_desk_input(&self, input_id: &str) -> Result<DeskInput, StoreError> {
        let client = self.get_conn().await?;
        let row = client
            .query_opt(
                &format!("SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs WHERE input_id = $1"),
                &[&input_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "get desk_input",
                source,
            })?;
        let Some(row) = row else {
            return Err(StoreError::NotFound(format!("desk input {input_id}")));
        };
        scan_input(&row)
    }

    pub async fn list_desk_inputs_in_states(
        &self,
        thread_id: &str,
        states: &[InputState],
    ) -> Result<Vec<DeskInput>, StoreError> {
        let state_strs: Vec<String> = states.iter().map(|s| s.as_str().to_string()).collect();
        let client = self.get_conn().await?;
        let rows = client
            .query(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs \
                     WHERE thread_id = $1 AND state = ANY($2) \
                     ORDER BY admitted_at ASC, input_id ASC"
                ),
                &[&thread_id, &state_strs],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list desk_inputs by state",
                source,
            })?;
        rows.iter().map(scan_input).collect()
    }

    /// Updates an input's state with hard FSM guards: an `Uncertain` input
    /// can NEVER transition to anything other than `Reconciled`.
    pub async fn set_desk_input_state(
        &self,
        input_id: &str,
        new_state: InputState,
        lane: Option<&str>,
        turn_id: Option<&str>,
        reconcile_note: Option<&str>,
    ) -> Result<(DeskInput, DeskStreamEvent), StoreError> {
        let now = self.now();
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin set_desk_input_state tx",
                source,
            })?;

        let row = tx
            .query_opt(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs WHERE input_id = $1 FOR UPDATE"
                ),
                &[&input_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock desk_input",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk input {input_id}")));
        };
        let current = scan_input(&row)?;

        if current.state == InputState::Uncertain && new_state != InputState::Reconciled {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "input {input_id} is uncertain and cannot transition to {new_state}"
            )));
        }
        if current.state.is_terminal() {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "input {input_id} is already terminal ({})",
                current.state
            )));
        }

        let stream_row = tx
            .query_one(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&current.thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "fetch stream_id for input state update",
                source,
            })?;
        let stream_id: String = stream_row.get(0);

        let effective_lane = lane.unwrap_or(&current.lane);
        let effective_turn = turn_id.or(current.turn_id.as_deref());
        let effective_note = reconcile_note.unwrap_or(&current.reconcile_note);
        let ended_at = if matches!(
            new_state,
            InputState::Completed
                | InputState::Canceled
                | InputState::Uncertain
                | InputState::Reconciled
        ) {
            Some(now)
        } else {
            None
        };

        let updated_row = tx
            .query_one(
                &format!(
                    "UPDATE qm.desk_inputs \
                     SET state = $2, lane = $3, turn_id = $4, reconcile_note = $5, \
                         ended_at = COALESCE($6, ended_at), updated_at = $7 \
                     WHERE input_id = $1 \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[
                    &input_id,
                    &new_state.as_str(),
                    &effective_lane,
                    &effective_turn,
                    &effective_note,
                    &ended_at,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update desk_input state",
                source,
            })?;
        let updated = scan_input(&updated_row)?;

        let event = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &updated.thread_id,
                kind: StreamEventKind::InputState,
                lane: &updated.lane,
                turn_id: updated.turn_id.as_deref(),
                input_id: Some(&updated.input_id),
                payload: &json!({
                    "input_id": updated.input_id,
                    "state": updated.state.as_str(),
                    "turn_id": updated.turn_id,
                    "reconcile_note": updated.reconcile_note,
                }),
                now,
            },
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit set_desk_input_state tx",
            source,
        })?;
        Ok((updated, event))
    }

    /// Persists turn binding and `started_at` atomically BEFORE dispatching to a runner.
    pub async fn start_desk_turn(
        &self,
        req: &StartDeskTurnRequest,
    ) -> Result<StartDeskTurnResult, StoreError> {
        let now = self.now();
        let prefix = if req.runner_kind == RunnerKind::FastPath {
            "code"
        } else {
            "trn"
        };
        let turn_id = self.next_protocol_id(prefix)?;

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin start_desk_turn tx",
                source,
            })?;

        // Lock thread and advance lane_epoch monotonically.
        let thread_row = tx
            .query_opt(
                "UPDATE qm.desk_threads \
                 SET lane_epoch = lane_epoch + 1, updated_at = $2 \
                 WHERE thread_id = $1 \
                 RETURNING stream_id, lane_epoch",
                &[&req.thread_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "advance desk_thread lane_epoch",
                source,
            })?;
        let Some(thread_row) = thread_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!(
                "desk thread {}",
                req.thread_id
            )));
        };
        let stream_id: String = thread_row.get(0);
        let lane_epoch: i64 = thread_row.get(1);

        // Lock input and refuse if Uncertain or terminal!
        let input_row = tx
            .query_opt(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs WHERE input_id = $1 FOR UPDATE"
                ),
                &[&req.input_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock desk_input for turn start",
                source,
            })?;
        let Some(input_row) = input_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk input {}", req.input_id)));
        };
        let existing_input = scan_input(&input_row)?;
        if !matches!(
            existing_input.state,
            InputState::Admitted | InputState::Queued
        ) {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot start turn for input {} in state {}",
                req.input_id, existing_input.state
            )));
        }

        let turn_row = tx
            .query_one(
                &format!(
                    "INSERT INTO qm.desk_turns \
                     (turn_id, thread_id, lane, lane_epoch, runner_kind, model, runner_session_id, \
                      state, causation_event_id, root_correlation_id, causal_depth, started_at) \
                     VALUES ($1, $2, $3, $4, $5, $6, $7, 'assembling', $8, $9, $10, $11) \
                     RETURNING {SELECT_TURN_COLS}"
                ),
                &[
                    &turn_id,
                    &req.thread_id,
                    &req.lane,
                    &lane_epoch,
                    &req.runner_kind.as_str(),
                    &req.model,
                    &req.runner_session_id,
                    &req.causation_event_id,
                    &req.root_correlation_id,
                    &req.causal_depth,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert desk_turns",
                source,
            })?;
        let turn = scan_turn(&turn_row)?;

        let updated_input_row = tx
            .query_one(
                &format!(
                    "UPDATE qm.desk_inputs \
                     SET state = 'running', lane = $2, turn_id = $3, started_at = $4, updated_at = $4 \
                     WHERE input_id = $1 \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[&req.input_id, &req.lane, &turn.turn_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "bind desk_input to desk_turn",
                source,
            })?;
        let input = scan_input(&updated_input_row)?;

        let ev_input = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &req.thread_id,
                kind: StreamEventKind::InputState,
                lane: &req.lane,
                turn_id: Some(&turn.turn_id),
                input_id: Some(&input.input_id),
                payload: &json!({
                    "input_id": input.input_id,
                    "state": "running",
                    "turn_id": turn.turn_id,
                    "lane_epoch": lane_epoch,
                }),
                now,
            },
        )
        .await?;

        let ev_turn = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &req.thread_id,
                kind: StreamEventKind::TurnStart,
                lane: &req.lane,
                turn_id: Some(&turn.turn_id),
                input_id: Some(&input.input_id),
                payload: &json!({
                    "turn_id": turn.turn_id,
                    "input_id": input.input_id,
                    "lane": req.lane,
                    "lane_epoch": lane_epoch,
                    "runner_kind": turn.runner_kind.as_str(),
                    "model": turn.model,
                }),
                now,
            },
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit start_desk_turn tx",
            source,
        })?;

        Ok(StartDeskTurnResult {
            turn,
            input,
            stream_events: vec![ev_input, ev_turn],
        })
    }

    pub async fn update_desk_turn_state(
        &self,
        turn_id: &str,
        state: TurnState,
        runner_session_id: Option<&str>,
    ) -> Result<DeskTurn, StoreError> {
        if !is_valid_turn_id(turn_id) {
            return Err(StoreError::Domain(DomainError::InvalidInput(format!(
                "invalid turn_id {turn_id:?}"
            ))));
        }
        let now = self.now();
        let ended_at = if state.is_terminal() { Some(now) } else { None };
        let client = self.get_conn().await?;
        let row = client
            .query_opt(
                &format!(
                    "UPDATE qm.desk_turns \
                     SET state = $2, \
                         runner_session_id = COALESCE($3, runner_session_id), \
                         ended_at = COALESCE($4, ended_at) \
                     WHERE turn_id = $1 \
                     RETURNING {SELECT_TURN_COLS}"
                ),
                &[&turn_id, &state.as_str(), &runner_session_id, &ended_at],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update desk_turn state",
                source,
            })?;
        let Some(row) = row else {
            return Err(StoreError::NotFound(format!("desk turn {turn_id}")));
        };
        scan_turn(&row)
    }

    /// Atomically completes a turn, marks the input completed, updates `qm.desk_carry`
    /// (operator/automated carry slot OR `pending_foldbacks` for parallel lanes), and
    /// appends stream events.
    pub async fn complete_desk_turn(
        &self,
        req: &CompleteDeskTurnRequest,
    ) -> Result<CompleteDeskTurnResult, StoreError> {
        let now = self.now();
        let completed_at_str = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin complete_desk_turn tx",
                source,
            })?;

        let tool_summary_str = serde_json::to_string(&req.tool_summary)
            .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
        let turn_row = tx
            .query_opt(
                &format!(
                    "UPDATE qm.desk_turns \
                     SET state = 'completed', \
                         assistant_text = $2, \
                         tool_summary_json = $3::text::jsonb, \
                         input_tokens = $4, \
                         output_tokens = $5, \
                         runner_session_id = COALESCE($6, runner_session_id), \
                         ended_at = $7 \
                     WHERE turn_id = $1 \
                     RETURNING {SELECT_TURN_COLS}"
                ),
                &[
                    &req.turn_id,
                    &req.assistant_text,
                    &tool_summary_str,
                    &req.input_tokens,
                    &req.output_tokens,
                    &req.runner_session_id,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "complete desk_turn",
                source,
            })?;
        let Some(turn_row) = turn_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk turn {}", req.turn_id)));
        };
        let turn = scan_turn(&turn_row)?;

        let input_row = tx
            .query_one(
                &format!(
                    "UPDATE qm.desk_inputs \
                     SET state = 'completed', ended_at = $2, updated_at = $2 \
                     WHERE input_id = $1 \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[&req.input_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "complete desk_input",
                source,
            })?;
        let input = scan_input(&input_row)?;

        let stream_row = tx
            .query_one(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&turn.thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup stream_id for complete_desk_turn",
                source,
            })?;
        let stream_id: String = stream_row.get(0);

        let mut carry = load_carry_tx(&tx, &turn.thread_id).await?;
        if req.is_parallel {
            carry.push_foldback(ParallelFoldback {
                input_id: input.input_id.clone(),
                turn_id: turn.turn_id.clone(),
                lane: turn.lane.clone(),
                prompt_summary: input.text_body.clone(),
                assistant_summary: req.assistant_text.clone(),
                completed_at: completed_at_str,
            });
        } else {
            let ex = CarryExchange {
                input_id: input.input_id.clone(),
                turn_id: turn.turn_id.clone(),
                user_text: input.text_body.clone(),
                assistant_text: req.assistant_text.clone(),
                completed_at: completed_at_str,
            };
            match input.source {
                InputSource::Operator => carry.push_operator(ex),
                InputSource::Automated => carry.set_automated(ex),
            }
        }
        save_carry_tx(&tx, &turn.thread_id, &carry, now).await?;

        let ev_msg = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &turn.thread_id,
                kind: StreamEventKind::AssistantMessage,
                lane: &turn.lane,
                turn_id: Some(&turn.turn_id),
                input_id: Some(&input.input_id),
                payload: &json!({
                    "turn_id": turn.turn_id,
                    "input_id": input.input_id,
                    "text": req.assistant_text,
                    "tool_summary": req.tool_summary,
                    "input_tokens": req.input_tokens,
                    "output_tokens": req.output_tokens,
                }),
                now,
            },
        )
        .await?;

        let ev_end = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &turn.thread_id,
                kind: StreamEventKind::TurnEnd,
                lane: &turn.lane,
                turn_id: Some(&turn.turn_id),
                input_id: Some(&input.input_id),
                payload: &json!({
                    "turn_id": turn.turn_id,
                    "input_id": input.input_id,
                    "state": "completed",
                    "input_tokens": req.input_tokens,
                    "output_tokens": req.output_tokens,
                }),
                now,
            },
        )
        .await?;

        let ev_state = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &turn.thread_id,
                kind: StreamEventKind::InputState,
                lane: &turn.lane,
                turn_id: Some(&turn.turn_id),
                input_id: Some(&input.input_id),
                payload: &json!({
                    "input_id": input.input_id,
                    "state": "completed",
                    "turn_id": turn.turn_id,
                }),
                now,
            },
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit complete_desk_turn tx",
            source,
        })?;

        Ok(CompleteDeskTurnResult {
            turn,
            input,
            carry,
            stream_events: vec![ev_msg, ev_end, ev_state],
        })
    }

    /// Crash/restart recovery: atomically transitions every `running`/`steering`
    /// input and non-terminal turn on `thread_id` to `uncertain` WITHOUT ever
    /// re-queuing or resending them.
    pub async fn mark_in_flight_inputs_uncertain(
        &self,
        thread_id: &str,
        reason: &str,
    ) -> Result<(Vec<DeskInput>, Vec<DeskStreamEvent>), StoreError> {
        let now = self.now();
        let note = if reason.trim().is_empty() {
            "runner interrupted; fate unknown"
        } else {
            reason.trim()
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_in_flight_inputs_uncertain tx",
                source,
            })?;

        let stream_row = tx
            .query_opt(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup thread for uncertain recovery",
                source,
            })?;
        let Some(stream_row) = stream_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk thread {thread_id}")));
        };
        let stream_id: String = stream_row.get(0);

        tx.execute(
            "UPDATE qm.desk_turns \
             SET state = 'uncertain', ended_at = COALESCE(ended_at, $2) \
             WHERE thread_id = $1 AND state IN ('assembling', 'streaming', 'tool_wait', 'settling')",
            &[&thread_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark in-flight desk_turns uncertain",
            source,
        })?;

        let input_rows = tx
            .query(
                &format!(
                    "UPDATE qm.desk_inputs \
                     SET state = 'uncertain', reconcile_note = $2, \
                         ended_at = COALESCE(ended_at, $3), updated_at = $3 \
                     WHERE thread_id = $1 AND state IN ('running', 'steering') \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[&thread_id, &note, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "mark in-flight desk_inputs uncertain",
                source,
            })?;

        let mut inputs = Vec::with_capacity(input_rows.len());
        let mut events = Vec::with_capacity(input_rows.len());
        for r in &input_rows {
            let inp = scan_input(r)?;
            let ev = insert_stream_event_tx(
                &tx,
                NewStreamEvent {
                    stream_id: &stream_id,
                    thread_id,
                    kind: StreamEventKind::InputState,
                    lane: &inp.lane,
                    turn_id: inp.turn_id.as_deref(),
                    input_id: Some(&inp.input_id),
                    payload: &json!({
                        "input_id": inp.input_id,
                        "state": "uncertain",
                        "turn_id": inp.turn_id,
                        "reconcile_note": inp.reconcile_note,
                    }),
                    now,
                },
            )
            .await?;
            inputs.push(inp);
            events.push(ev);
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_in_flight_inputs_uncertain tx",
            source,
        })?;

        Ok((inputs, events))
    }

    /// Explicitly reconciles an `uncertain` input (`ack` or `retry_new_id`).
    /// For `retry_new_id`, creates a brand-new `desk_inputs` row with a distinct
    /// `new_input_id` atomically in the same transaction.
    pub async fn reconcile_uncertain_input(
        &self,
        input_id: &str,
        action: ReconcileAction,
        note: &str,
        new_input_id: Option<&str>,
    ) -> Result<ReconcileDeskInputResult, StoreError> {
        let now = self.now();
        let retry_id = match action {
            ReconcileAction::Ack => {
                if new_input_id.is_some() {
                    return Err(StoreError::Domain(DomainError::InvalidInput(
                        "ack reconcile must not specify new_input_id".to_string(),
                    )));
                }
                None
            }
            ReconcileAction::RetryNewId => {
                let id = match new_input_id {
                    Some(id) => id.to_string(),
                    None => self.next_protocol_id("inp")?,
                };
                if !is_valid_input_id(&id) {
                    return Err(StoreError::Domain(DomainError::InvalidInput(format!(
                        "invalid new_input_id {id:?}"
                    ))));
                }
                if id == input_id {
                    return Err(StoreError::InvalidTransition(
                        "retry_new_id must use a brand-new input_id distinct from the uncertain input"
                            .to_string(),
                    ));
                }
                Some(id)
            }
        };

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin reconcile_uncertain_input tx",
                source,
            })?;

        let row = tx
            .query_opt(
                &format!(
                    "SELECT {SELECT_INPUT_COLS} FROM qm.desk_inputs WHERE input_id = $1 FOR UPDATE"
                ),
                &[&input_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock uncertain desk_input",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk input {input_id}")));
        };
        let current = scan_input(&row)?;
        if current.state != InputState::Uncertain {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "input {input_id} is in state {}, not uncertain",
                current.state
            )));
        }

        let stream_row = tx
            .query_one(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&current.thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup stream_id for reconcile",
                source,
            })?;
        let stream_id: String = stream_row.get(0);

        let effective_note = if note.trim().is_empty() {
            format!("reconciled:{}", action.as_str())
        } else {
            note.trim().to_string()
        };

        let updated_row = tx
            .query_one(
                &format!(
                    "UPDATE qm.desk_inputs \
                     SET state = 'reconciled', reconcile_note = $2, ended_at = $3, updated_at = $3 \
                     WHERE input_id = $1 \
                     RETURNING {SELECT_INPUT_COLS}"
                ),
                &[&input_id, &effective_note, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update desk_input to reconciled",
                source,
            })?;
        let reconciled = scan_input(&updated_row)?;

        let mut stream_events = Vec::new();
        let ev_rec = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id: &reconciled.thread_id,
                kind: StreamEventKind::InputState,
                lane: &reconciled.lane,
                turn_id: reconciled.turn_id.as_deref(),
                input_id: Some(&reconciled.input_id),
                payload: &json!({
                    "input_id": reconciled.input_id,
                    "state": "reconciled",
                    "action": action.as_str(),
                    "reconcile_note": reconciled.reconcile_note,
                    "retry_input_id": retry_id,
                }),
                now,
            },
        )
        .await?;
        stream_events.push(ev_rec);

        let retry_input = if let Some(new_id) = retry_id {
            let reply_json: Option<String> =
                match &current.reply_to {
                    Some(r) => Some(serde_json::to_string(r).map_err(|e| {
                        StoreError::Domain(DomainError::InvalidInput(e.to_string()))
                    })?),
                    None => None,
                };
            let attach_json = serde_json::to_string(&current.attachment_ids)
                .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;

            let new_row = tx
                .query_one(
                    &format!(
                        "INSERT INTO qm.desk_inputs \
                         (input_id, thread_id, client_id, source, mode, lane, state, text_body, \
                          payload_sha256, reply_to_json, attachment_ids, causation_event_id, \
                          root_correlation_id, causal_depth, reconcile_note, admitted_at, updated_at) \
                         VALUES ($1, $2, $3, $4, $5, $6, 'admitted', $7, $8, $9::text::jsonb, $10::text::jsonb, $11, $12, $13, $14, $15, $15) \
                         RETURNING {SELECT_INPUT_COLS}"
                    ),
                    &[
                        &new_id,
                        &current.thread_id,
                        &current.client_id,
                        &current.source.as_str(),
                        &current.mode.as_str(),
                        &current.lane,
                        &current.text_body,
                        &current.payload_sha256,
                        &reply_json,
                        &attach_json,
                        &current.causation_event_id,
                        &current.root_correlation_id,
                        &current.causal_depth,
                        &format!("retry_of:{input_id}"),
                        &now,
                    ],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "insert retry desk_input",
                    source,
                })?;
            let admitted_retry = scan_input(&new_row)?;

            let ev_new = insert_stream_event_tx(
                &tx,
                NewStreamEvent {
                    stream_id: &stream_id,
                    thread_id: &admitted_retry.thread_id,
                    kind: StreamEventKind::InputAdmitted,
                    lane: &admitted_retry.lane,
                    turn_id: None,
                    input_id: Some(&admitted_retry.input_id),
                    payload: &json!({
                        "input_id": admitted_retry.input_id,
                        "retry_of": input_id,
                        "source": admitted_retry.source.as_str(),
                        "mode": admitted_retry.mode.as_str(),
                        "state": "admitted",
                        "text_body": admitted_retry.text_body,
                    }),
                    now,
                },
            )
            .await?;
            stream_events.push(ev_new);

            let retry_idem_json = json!({
                "input_id": admitted_retry.input_id,
                "retry_of": input_id,
            })
            .to_string();
            tx.execute(
                "INSERT INTO qm.idempotency_keys \
                 (family, client_key, schema_v, request_digest, object_id, result_json, created_at) \
                 VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7)",
                &[
                    &DESK_INPUT_IDEM_FAMILY,
                    &admitted_retry.input_id,
                    &ENVELOPE_VERSION,
                    &admitted_retry.payload_sha256,
                    &admitted_retry.input_id,
                    &retry_idem_json,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert idempotency key for retry desk_input",
                source,
            })?;

            Some(admitted_retry)
        } else {
            None
        };

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit reconcile_uncertain_input tx",
            source,
        })?;

        Ok(ReconcileDeskInputResult {
            reconciled,
            retry_input,
            stream_events,
        })
    }

    pub async fn append_desk_stream_event(
        &self,
        thread_id: &str,
        kind: StreamEventKind,
        lane: &str,
        turn_id: Option<&str>,
        input_id: Option<&str>,
        payload: &Value,
    ) -> Result<DeskStreamEvent, StoreError> {
        let now = self.now();
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin append_desk_stream_event tx",
                source,
            })?;
        let stream_row = tx
            .query_opt(
                "SELECT stream_id FROM qm.desk_threads WHERE thread_id = $1",
                &[&thread_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lookup stream_id for stream event",
                source,
            })?;
        let Some(stream_row) = stream_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("desk thread {thread_id}")));
        };
        let stream_id: String = stream_row.get(0);
        let ev = insert_stream_event_tx(
            &tx,
            NewStreamEvent {
                stream_id: &stream_id,
                thread_id,
                kind,
                lane,
                turn_id,
                input_id,
                payload,
                now,
            },
        )
        .await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit append_desk_stream_event tx",
            source,
        })?;
        Ok(ev)
    }

    pub async fn get_desk_carry(&self, thread_id: &str) -> Result<CarryRing, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_desk_carry tx",
                source,
            })?;
        let carry = load_carry_tx(&tx, thread_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_desk_carry tx",
            source,
        })?;
        Ok(carry)
    }

    /// Atomically drains pending parallel fold-backs from `qm.desk_carry.pending_foldbacks`.
    pub async fn drain_desk_foldbacks(
        &self,
        thread_id: &str,
    ) -> Result<Vec<ParallelFoldback>, StoreError> {
        let now = self.now();
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin drain_desk_foldbacks tx",
                source,
            })?;
        let mut carry = load_carry_tx(&tx, thread_id).await?;
        let drained = carry.drain_foldbacks();
        if !drained.is_empty() {
            save_carry_tx(&tx, thread_id, &carry, now).await?;
        }
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit drain_desk_foldbacks tx",
            source,
        })?;
        Ok(drained)
    }

    pub async fn get_desk_turn(&self, turn_id: &str) -> Result<DeskTurn, StoreError> {
        let client = self.get_conn().await?;
        let row = client
            .query_opt(
                &format!("SELECT {SELECT_TURN_COLS} FROM qm.desk_turns WHERE turn_id = $1"),
                &[&turn_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "get desk_turn",
                source,
            })?;
        let Some(row) = row else {
            return Err(StoreError::NotFound(format!("desk turn {turn_id}")));
        };
        scan_turn(&row)
    }

    pub async fn list_recent_desk_turns(
        &self,
        thread_id: &str,
        limit: i64,
    ) -> Result<Vec<DeskTurn>, StoreError> {
        let clamped = limit.clamp(1, 200);
        let client = self.get_conn().await?;
        let rows = client
            .query(
                &format!(
                    "SELECT {SELECT_TURN_COLS} FROM qm.desk_turns \
                     WHERE thread_id = $1 \
                     ORDER BY started_at DESC \
                     LIMIT $2"
                ),
                &[&thread_id, &clamped],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list recent desk_turns",
                source,
            })?;
        rows.iter().map(scan_turn).collect()
    }

    /// Tries to acquire the single-supervisor PostgreSQL session advisory lock
    /// for `qm-desk` on a dedicated connection outside the shared pool.
    ///
    /// Returns `Ok(None)` immediately when another `qm-desk` supervisor already
    /// holds the lock on this database.
    pub async fn try_acquire_desk_supervisor_lock(
        &self,
    ) -> Result<Option<DeskSupervisorLock>, StoreError> {
        let cfg = self.config();
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&cfg.host);
        pg_cfg.dbname(&cfg.dbname);
        pg_cfg.user(&cfg.user);

        let (client, connection) =
            pg_cfg
                .connect(NoTls)
                .await
                .map_err(|err| StoreError::CannotConnect {
                    host: cfg.host.clone(),
                    dbname: cfg.dbname.clone(),
                    user: cfg.user.clone(),
                    detail: err.to_string(),
                })?;

        let conn_handle = tokio::spawn(async move {
            let _ = connection.await;
        });

        let lock_id = qm_core::advisory_lock_id(DESK_SUPERVISOR_LOCK_NAMESPACE, "global");
        let acquired: bool = client
            .query_one("SELECT pg_try_advisory_lock($1)", &[&lock_id])
            .await
            .map_err(|source| {
                conn_handle.abort();
                StoreError::Query {
                    context: "acquire qm_desk_supervisor advisory lock",
                    source,
                }
            })?
            .get(0);

        if !acquired {
            drop(client);
            let _ = conn_handle.await;
            return Ok(None);
        }

        Ok(Some(DeskSupervisorLock {
            client: Some(client),
            lock_id,
            conn_handle: Some(conn_handle),
        }))
    }
}
