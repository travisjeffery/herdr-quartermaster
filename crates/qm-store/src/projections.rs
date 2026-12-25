//! Transactional materialized projection maintenance and replay verification
//! (migration 0003).
//!
//! All five projection tables (`qm.task_dispatches`, `qm.task_cleanup_state`,
//! `qm.task_verification_state`, `qm.task_schedule_alerts`,
//! `qm.message_deliveries`) are updated inside the same Postgres transactions
//! that append canonical `qm.events` rows. [`Store::verify_projections`] replays
//! `qm.events` and `qm.messages` inside a consistent `READ ONLY REPEATABLE READ`
//! snapshot and asserts field-level parity against every projection table.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::time::SystemTime;

use qm_core::{
    clean_posix_path, format_system_time_rfc3339, CleanupOutcomeFingerprint, CleanupOverallOutcome,
    DispatchMode, DispatchRecord, DispatchRetrySummary, ProjectionMismatch, ProjectionTableCheck,
    ProjectionVerificationReport, SessionRole, EVENT_MESSAGE_HOOK_DELIVERED, EVENT_SCHEDULE_STUCK,
    EVENT_SCHEDULE_STUCK_CLEARED, EVENT_TASK_CLEANUP, EVENT_TASK_CLOSED, EVENT_TASK_DISPATCHED,
    EVENT_TASK_DISPATCH_FAILED, EVENT_TASK_SUBMITTED, EVENT_VERIFY_FAILED,
    EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK, MSG_META_ANSWER_HOOK_DELIVERED_BY_TASK,
    MSG_META_HOOK_DELIVERED_BY_TASK,
};
use serde_json::Value;
use tokio_postgres::error::SqlState;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::WriteStore;

pub const DISPATCH_STATE_LAUNCHING: &str = "launching";
pub const DISPATCH_STATE_ACTIVE: &str = "active";
pub const DISPATCH_STATE_FAILED: &str = "failed";
pub const DISPATCH_STATE_DETACHED: &str = "detached";
pub const DISPATCH_STATE_CLEANED: &str = "cleaned";

pub const DELIVERY_CHANNEL_HOOK_INBOUND: &str = "hook_inbound";
pub const DELIVERY_CHANNEL_HOOK_ANSWER: &str = "hook_answer";

/// Normalizes a worktree path consistently for unique live-binding checks.
pub(crate) fn normalize_worktree_path(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    clean_posix_path(trimmed)
}

pub(crate) struct UpsertDispatchProjection<'a> {
    pub event_id: &'a str,
    pub event_seq: i64,
    pub task_id: &'a str,
    pub mode: DispatchMode,
    pub actor: &'a str,
    pub agent_name: &'a str,
    pub agent_kind: &'a str,
    pub model: Option<&'a str>,
    pub workspace_id: &'a str,
    pub pane_id: &'a str,
    pub tab_id: Option<&'a str>,
    pub worktree_path: &'a str,
    pub branch: &'a str,
    pub claim_fencing: i64,
    pub retries: &'a DispatchRetrySummary,
    pub session_token_hash: Option<&'a str>,
    pub session_role: Option<SessionRole>,
    pub session_review_round: Option<i32>,
    pub dispatched_at: SystemTime,
}

/// Detaches any superseded live dispatch rows belonging to the SAME `task_id`
/// (same `mode` or same `pane_id`) and inserts the new `active` dispatch row.
///
/// Maps unique partial index violations on `idx_qm_dispatches_live_pane` or
/// `idx_qm_dispatches_live_worktree` to [`StoreError::Conflict`], guaranteeing
/// concurrent `dispatch` / `dispatch --attach` calls can never double-bind a
/// live pane or worktree across two active tasks.
pub(crate) async fn upsert_active_dispatch_tx(
    tx: &Transaction<'_>,
    p: UpsertDispatchProjection<'_>,
) -> Result<(), StoreError> {
    let mode_str = p.mode.as_str();
    let wt_norm = normalize_worktree_path(p.worktree_path);
    let retries_text = if p.retries.is_empty() {
        "{}".to_string()
    } else {
        serde_json::to_string(p.retries).unwrap_or_else(|_| "{}".to_string())
    };

    tx.execute(
        "UPDATE qm.task_dispatches \
         SET state = 'detached', ended_at = COALESCE(ended_at, $4) \
         WHERE task_id = $1 \
           AND state IN ('launching', 'active') \
           AND (mode = $2 OR ($3 <> '' AND pane_id = $3))",
        &[&p.task_id, &mode_str, &p.pane_id, &p.dispatched_at],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "detach superseded task dispatch projection",
        source,
    })?;

    let token_hash = p.session_token_hash.unwrap_or("");
    let session_role_str = p.session_role.map(SessionRole::as_str).unwrap_or("");

    let res = tx
        .execute(
            "INSERT INTO qm.task_dispatches ( \
                 event_id, event_seq, task_id, mode, state, actor, agent_name, agent_kind, \
                 model, workspace_id, pane_id, tab_id, worktree_path, worktree_path_norm, \
                 branch, claim_fencing, retries_json, dispatched_at, ended_at, \
                 session_token_hash, session_role, session_review_round \
             ) VALUES ( \
                 $1, $2, $3, $4, 'active', $5, $6, $7, \
                 $8, $9, $10, $11, $12, $13, \
                 $14, $15, $16::text::jsonb, $17, NULL, \
                 $18, $19, $20 \
             )",
            &[
                &p.event_id,
                &p.event_seq,
                &p.task_id,
                &mode_str,
                &p.actor,
                &p.agent_name,
                &p.agent_kind,
                &p.model,
                &p.workspace_id,
                &p.pane_id,
                &p.tab_id,
                &p.worktree_path,
                &wt_norm,
                &p.branch,
                &p.claim_fencing,
                &retries_text,
                &p.dispatched_at,
                &token_hash,
                &session_role_str,
                &p.session_review_round,
            ],
        )
        .await;

    match res {
        Ok(_) => Ok(()),
        Err(err) if err.code() == Some(&SqlState::UNIQUE_VIOLATION) => {
            let constraint = err
                .as_db_error()
                .and_then(|db| db.constraint())
                .unwrap_or("");
            if constraint == "idx_qm_dispatches_live_pane" {
                Err(StoreError::Conflict(format!(
                    "cannot bind task {} to pane {}: pane {} is already bound to another active task",
                    p.task_id, p.pane_id, p.pane_id
                )))
            } else if constraint == "idx_qm_dispatches_live_worktree" {
                Err(StoreError::Conflict(format!(
                    "cannot bind task {} to worktree {}: worktree {} is already bound to another active task",
                    p.task_id, p.worktree_path, p.worktree_path
                )))
            } else {
                Err(StoreError::Conflict(format!(
                    "live dispatch binding conflict for task {}: {err}",
                    p.task_id
                )))
            }
        }
        Err(source) => Err(StoreError::Query {
            context: "insert active task dispatch projection",
            source,
        }),
    }
}

/// Inserts a terminal `failed` dispatch record into `qm.task_dispatches`.
pub(crate) async fn insert_failed_dispatch_tx(
    tx: &Transaction<'_>,
    p: UpsertDispatchProjection<'_>,
) -> Result<(), StoreError> {
    let mode_str = p.mode.as_str();
    let wt_norm = normalize_worktree_path(p.worktree_path);
    let retries_text = if p.retries.is_empty() {
        "{}".to_string()
    } else {
        serde_json::to_string(p.retries).unwrap_or_else(|_| "{}".to_string())
    };

    tx.execute(
        "INSERT INTO qm.task_dispatches ( \
             event_id, event_seq, task_id, mode, state, actor, agent_name, agent_kind, \
             model, workspace_id, pane_id, tab_id, worktree_path, worktree_path_norm, \
             branch, claim_fencing, retries_json, dispatched_at, ended_at \
         ) VALUES ( \
             $1, $2, $3, $4, 'failed', $5, $6, $7, \
             $8, $9, $10, $11, $12, $13, \
             $14, $15, $16::text::jsonb, $17, $17 \
         )",
        &[
            &p.event_id,
            &p.event_seq,
            &p.task_id,
            &mode_str,
            &p.actor,
            &p.agent_name,
            &p.agent_kind,
            &p.model,
            &p.workspace_id,
            &p.pane_id,
            &p.tab_id,
            &p.worktree_path,
            &wt_norm,
            &p.branch,
            &p.claim_fencing,
            &retries_text,
            &p.dispatched_at,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert failed task dispatch projection",
        source,
    })?;
    Ok(())
}

/// Releases live pane/worktree exclusivity on `qm.task_dispatches` when a task
/// closes (`launching`/`active` -> `detached`).
pub(crate) async fn mark_task_dispatches_closed_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    closed_at: SystemTime,
) -> Result<(), StoreError> {
    tx.execute(
        "UPDATE qm.task_dispatches \
         SET state = 'detached', ended_at = COALESCE(ended_at, $2) \
         WHERE task_id = $1 AND state IN ('launching', 'active')",
        &[&task_id, &closed_at],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "mark task dispatches detached on close",
        source,
    })?;
    Ok(())
}

/// Marks non-failed dispatches for `task_id` as `cleaned` once cleanup reaches
/// a clean terminal outcome (`cleaned` or `already_clean`).
pub(crate) async fn mark_task_dispatches_cleaned_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    cleaned_at: SystemTime,
) -> Result<(), StoreError> {
    tx.execute(
        "UPDATE qm.task_dispatches \
         SET state = 'cleaned', ended_at = COALESCE(ended_at, $2) \
         WHERE task_id = $1 AND state IN ('launching', 'active', 'detached')",
        &[&task_id, &cleaned_at],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "mark task dispatches cleaned",
        source,
    })?;
    Ok(())
}

/// Scans a [`DispatchRecord`] from standard `qm.task_dispatches` projection columns:
/// `(task_id, event_id, dispatched_at, actor, agent_name, agent_kind, model, mode,
///   workspace_id, pane_id, tab_id, worktree_path, branch, claim_fencing, retries_json::text)`.
pub(crate) fn scan_dispatch_projection_row(row: &Row, offset: usize) -> DispatchRecord {
    let task_id: String = row.get(offset);
    let event_id: String = row.get(offset + 1);
    let dispatched_at: SystemTime = row.get(offset + 2);
    let actor: String = row.get(offset + 3);
    let agent_name: String = row.get(offset + 4);
    let agent_kind: String = row.get(offset + 5);
    let model: Option<String> = row.get(offset + 6);
    let mode_raw: String = row.get(offset + 7);
    let workspace_id: String = row.get(offset + 8);
    let pane_id: String = row.get(offset + 9);
    let tab_id: Option<String> = row.get(offset + 10);
    let worktree_path: String = row.get(offset + 11);
    let branch: String = row.get(offset + 12);
    let claim_fencing: i64 = row.get(offset + 13);
    let retries_raw: String = row.get(offset + 14);

    let mode = if mode_raw == "verify" {
        DispatchMode::Verify
    } else {
        DispatchMode::Work
    };
    let retries = serde_json::from_str::<DispatchRetrySummary>(&retries_raw).unwrap_or_default();

    DispatchRecord {
        task_id,
        event_id,
        dispatched_at: format_system_time_rfc3339(dispatched_at),
        actor,
        agent_name,
        agent_kind,
        model: model.filter(|s| !s.is_empty()),
        mode,
        workspace_id,
        pane_id,
        tab_id: tab_id.filter(|s| !s.is_empty()),
        worktree_path,
        branch,
        claim_fencing,
        retries,
    }
}

pub(crate) struct UpsertCleanupProjection<'a> {
    pub task_id: &'a str,
    pub event_id: &'a str,
    pub event_seq: i64,
    pub actor: &'a str,
    pub latest_dispatch_event_id: Option<&'a str>,
    pub outcome: CleanupOverallOutcome,
    pub fingerprint: Option<&'a CleanupOutcomeFingerprint>,
    pub pending_reason: Option<&'a str>,
    pub payload: &'a Value,
    pub cleaned_at: SystemTime,
}

pub(crate) async fn upsert_cleanup_state_tx(
    tx: &Transaction<'_>,
    p: UpsertCleanupProjection<'_>,
) -> Result<(), StoreError> {
    let outcome_str = p.outcome.as_str();
    let fp_text: Option<String> = p.fingerprint.and_then(|fp| serde_json::to_string(fp).ok());
    let payload_text = serde_json::to_string(p.payload).unwrap_or_else(|_| "{}".to_string());

    tx.execute(
        "INSERT INTO qm.task_cleanup_state ( \
             task_id, event_id, event_seq, actor, latest_dispatch_event_id, \
             outcome, fingerprint_json, pending_reason, payload_json, \
             cleaned_at, updated_at \
         ) VALUES ( \
             $1, $2, $3, $4, $5, \
             $6, $7::text::jsonb, $8, $9::text::jsonb, \
             $10, $10 \
         ) \
         ON CONFLICT (task_id) DO UPDATE SET \
             event_id = EXCLUDED.event_id, \
             event_seq = EXCLUDED.event_seq, \
             actor = EXCLUDED.actor, \
             latest_dispatch_event_id = EXCLUDED.latest_dispatch_event_id, \
             outcome = EXCLUDED.outcome, \
             fingerprint_json = EXCLUDED.fingerprint_json, \
             pending_reason = EXCLUDED.pending_reason, \
             payload_json = EXCLUDED.payload_json, \
             cleaned_at = EXCLUDED.cleaned_at, \
             updated_at = EXCLUDED.updated_at",
        &[
            &p.task_id,
            &p.event_id,
            &p.event_seq,
            &p.actor,
            &p.latest_dispatch_event_id,
            &outcome_str,
            &fp_text,
            &p.pending_reason,
            &payload_text,
            &p.cleaned_at,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "upsert qm.task_cleanup_state projection",
        source,
    })?;

    if p.outcome.is_clean_terminal() {
        mark_task_dispatches_cleaned_tx(tx, p.task_id, p.cleaned_at).await?;
    }
    Ok(())
}

pub(crate) struct UpsertVerificationProjection<'a> {
    pub task_id: &'a str,
    pub event_seq: i64,
    pub event_id: &'a str,
    pub event_kind: &'a str,
    pub actor: &'a str,
    pub created_at: SystemTime,
    pub record_json: Option<&'a Value>,
    pub context_digest: Option<&'a str>,
    pub awaiting_attestation: bool,
}

pub(crate) async fn upsert_verification_state_tx(
    tx: &Transaction<'_>,
    p: UpsertVerificationProjection<'_>,
) -> Result<(), StoreError> {
    let outcome = match p.event_kind {
        EVENT_VERIFY_FAILED => "failed",
        EVENT_VERIFY_UNVERIFIABLE => "unverifiable",
        EVENT_VERIFY_WEAK => "weak",
        _ => "closed",
    };
    let record_text: Option<String> = p.record_json.and_then(|v| serde_json::to_string(v).ok());
    let ctx_clean = p.context_digest.map(str::trim).filter(|s| !s.is_empty());

    let (set_fail_event, set_fail_digest): (Option<&str>, Option<&str>) =
        if p.event_kind == EVENT_VERIFY_FAILED {
            (Some(p.event_id), ctx_clean)
        } else {
            (None, None)
        };
    let is_closed = p.event_kind == EVENT_TASK_CLOSED;
    let is_failed = p.event_kind == EVENT_VERIFY_FAILED;

    tx.execute(
        "INSERT INTO qm.task_verification_state ( \
             task_id, latest_event_seq, latest_event_id, latest_event_kind, \
             latest_outcome, latest_actor, latest_created_at, latest_record_json, \
             context_digest, awaiting_attestation, \
             standing_failure_event_id, standing_failure_digest, updated_at \
         ) VALUES ( \
             $1, $2, $3, $4, \
             $5, $6, $7, $8::text::jsonb, \
             $9, $10, \
             $11, $12, $7 \
         ) \
         ON CONFLICT (task_id) DO UPDATE SET \
             latest_event_seq = EXCLUDED.latest_event_seq, \
             latest_event_id = EXCLUDED.latest_event_id, \
             latest_event_kind = EXCLUDED.latest_event_kind, \
             latest_outcome = EXCLUDED.latest_outcome, \
             latest_actor = EXCLUDED.latest_actor, \
             latest_created_at = EXCLUDED.latest_created_at, \
             latest_record_json = EXCLUDED.latest_record_json, \
             context_digest = EXCLUDED.context_digest, \
             awaiting_attestation = EXCLUDED.awaiting_attestation, \
             standing_failure_event_id = CASE \
                 WHEN $13 THEN NULL \
                 WHEN $14 THEN EXCLUDED.standing_failure_event_id \
                 ELSE qm.task_verification_state.standing_failure_event_id \
             END, \
             standing_failure_digest = CASE \
                 WHEN $13 THEN NULL \
                 WHEN $14 THEN EXCLUDED.standing_failure_digest \
                 ELSE qm.task_verification_state.standing_failure_digest \
             END, \
             updated_at = EXCLUDED.updated_at",
        &[
            &p.task_id,
            &p.event_seq,
            &p.event_id,
            &p.event_kind,
            &outcome,
            &p.actor,
            &p.created_at,
            &record_text,
            &ctx_clean,
            &p.awaiting_attestation,
            &set_fail_event,
            &set_fail_digest,
            &is_closed,
            &is_failed,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "upsert qm.task_verification_state projection",
        source,
    })?;
    Ok(())
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn upsert_schedule_alert_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    schedule_name: &str,
    reason_code: &str,
    summary: &str,
    event_id: &str,
    event_seq: i64,
    detected_at: SystemTime,
) -> Result<(), StoreError> {
    tx.execute(
        "INSERT INTO qm.task_schedule_alerts ( \
             task_id, schedule_name, reason_code, summary, active, \
             event_id, event_seq, detected_at, updated_at \
         ) VALUES ( \
             $1, $2, $3, $4, TRUE, \
             $5, $6, $7, $7 \
         ) \
         ON CONFLICT (task_id) DO UPDATE SET \
             schedule_name = EXCLUDED.schedule_name, \
             reason_code = EXCLUDED.reason_code, \
             summary = EXCLUDED.summary, \
             active = TRUE, \
             event_id = EXCLUDED.event_id, \
             event_seq = EXCLUDED.event_seq, \
             detected_at = EXCLUDED.detected_at, \
             updated_at = EXCLUDED.updated_at",
        &[
            &task_id,
            &schedule_name,
            &reason_code,
            &summary,
            &event_id,
            &event_seq,
            &detected_at,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "upsert qm.task_schedule_alerts projection",
        source,
    })?;
    Ok(())
}

pub(crate) async fn clear_schedule_alert_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    event_id: &str,
    event_seq: i64,
    cleared_at: SystemTime,
) -> Result<(), StoreError> {
    tx.execute(
        "INSERT INTO qm.task_schedule_alerts ( \
             task_id, schedule_name, reason_code, summary, active, \
             event_id, event_seq, detected_at, updated_at \
         ) VALUES ( \
             $1, '', '', '', FALSE, \
             $2, $3, $4, $4 \
         ) \
         ON CONFLICT (task_id) DO UPDATE SET \
             active = FALSE, \
             event_id = EXCLUDED.event_id, \
             event_seq = EXCLUDED.event_seq, \
             updated_at = EXCLUDED.updated_at",
        &[&task_id, &event_id, &event_seq, &cleared_at],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "clear qm.task_schedule_alerts projection",
        source,
    })?;
    Ok(())
}

// ---------------------------------------------------------------------------
// Indexed pane-ID lookup for `herdr sync`
// ---------------------------------------------------------------------------

impl Store {
    /// Looks up the latest non-failed dispatch record for each requested Herdr
    /// `pane_id` directly from `qm.task_dispatches` (O(live panes), avoiding
    /// loading all historical closed tasks).
    pub async fn list_dispatches_by_pane_ids(
        &self,
        pane_ids: &[String],
    ) -> Result<Vec<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_dispatches_by_pane_ids(&mut client, pane_ids).await
    }

    /// Replays `qm.events` and `qm.messages` in a consistent `REPEATABLE READ`
    /// read-only snapshot and verifies parity against all 5 materialized
    /// projection tables created in migration `0003`.
    pub async fn verify_projections(&self) -> Result<ProjectionVerificationReport, StoreError> {
        let mut client = self.get_conn().await?;
        verify_projections_on_client(&mut client).await
    }
}

impl WriteStore {
    /// Looks up the latest non-failed dispatch record for each requested Herdr
    /// `pane_id` directly from `qm.task_dispatches`.
    pub async fn list_dispatches_by_pane_ids(
        &self,
        pane_ids: &[String],
    ) -> Result<Vec<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_dispatches_by_pane_ids(&mut client, pane_ids).await
    }

    /// Replays `qm.events` and `qm.messages` in a consistent `REPEATABLE READ`
    /// read-only snapshot and verifies parity against all 5 materialized
    /// projection tables.
    pub async fn verify_projections(&self) -> Result<ProjectionVerificationReport, StoreError> {
        let mut client = self.get_conn().await?;
        verify_projections_on_client(&mut client).await
    }
}

async fn fetch_dispatches_by_pane_ids(
    client: &mut deadpool_postgres::Object,
    pane_ids: &[String],
) -> Result<Vec<DispatchRecord>, StoreError> {
    let cleaned: Vec<String> = pane_ids
        .iter()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect();
    if cleaned.is_empty() {
        return Ok(Vec::new());
    }

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_dispatches_by_pane_ids transaction",
            source,
        })?;

    // Prefer active/non-closed tasks first, then newest event_seq per pane_id.
    let rows = tx
        .query(
            "SELECT DISTINCT ON (d.pane_id) \
                    d.task_id, d.event_id, d.dispatched_at, d.actor, d.agent_name, \
                    d.agent_kind, d.model, d.mode, d.workspace_id, d.pane_id, \
                    d.tab_id, d.worktree_path, d.branch, d.claim_fencing, \
                    d.retries_json::text \
             FROM qm.task_dispatches d \
             JOIN qm.tasks t ON t.id = d.task_id \
             WHERE d.pane_id = ANY($1) \
               AND d.state <> 'failed' \
             ORDER BY d.pane_id, (t.status <> 'closed') DESC, d.event_seq DESC",
            &[&cleaned],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query qm.task_dispatches by pane_ids",
            source,
        })?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_dispatches_by_pane_ids transaction",
        source,
    })?;

    Ok(rows
        .iter()
        .map(|r| scan_dispatch_projection_row(r, 0))
        .collect())
}

// ---------------------------------------------------------------------------
// Projection parity verifier (replay of qm.events + qm.messages vs projections)
// ---------------------------------------------------------------------------

#[derive(Debug, Clone, PartialEq, Eq)]
struct ExpectedDispatch {
    event_id: String,
    event_seq: i64,
    task_id: String,
    mode: String,
    state: String,
    actor: String,
    agent_name: String,
    agent_kind: String,
    model: Option<String>,
    workspace_id: String,
    pane_id: String,
    tab_id: Option<String>,
    worktree_path: String,
    branch: String,
    claim_fencing: i64,
    dispatched_at: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ExpectedCleanup {
    task_id: String,
    event_id: String,
    event_seq: i64,
    actor: String,
    latest_dispatch_event_id: Option<String>,
    outcome: String,
    cleaned_at: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ExpectedVerification {
    task_id: String,
    latest_event_seq: i64,
    latest_event_id: String,
    latest_event_kind: String,
    latest_outcome: String,
    latest_actor: String,
    latest_created_at: String,
    context_digest: Option<String>,
    awaiting_attestation: bool,
    standing_failure_event_id: Option<String>,
    standing_failure_digest: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ExpectedScheduleAlert {
    task_id: String,
    schedule_name: String,
    reason_code: String,
    summary: String,
    active: bool,
    event_id: String,
    event_seq: i64,
    detected_at: String,
}

async fn verify_projections_on_client(
    client: &mut deadpool_postgres::Object,
) -> Result<ProjectionVerificationReport, StoreError> {
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin verify_projections transaction",
            source,
        })?;

    // Load live task statuses so replay matches backfill for any closed task
    // without a task.closed event (e.g., legacy-imported closed tasks).
    let task_rows = tx
        .query("SELECT id, status FROM qm.tasks", &[])
        .await
        .map_err(|source| StoreError::Query {
            context: "load tasks for projection verification",
            source,
        })?;
    let mut task_status: HashMap<String, String> = HashMap::with_capacity(task_rows.len());
    for r in task_rows {
        task_status.insert(r.get(0), r.get(1));
    }

    let projection_kinds: &[&str] = &[
        EVENT_TASK_DISPATCHED,
        EVENT_TASK_DISPATCH_FAILED,
        EVENT_TASK_CLOSED,
        EVENT_TASK_CLEANUP,
        EVENT_VERIFY_FAILED,
        EVENT_VERIFY_UNVERIFIABLE,
        EVENT_VERIFY_WEAK,
        EVENT_SCHEDULE_STUCK,
        EVENT_SCHEDULE_STUCK_CLEARED,
        EVENT_MESSAGE_HOOK_DELIVERED,
    ];

    let event_rows = tx
        .query(
            "SELECT seq, event_id, kind, entity_id, actor, payload::text, created_at \
             FROM qm.events \
             WHERE entity_type = 'task' AND kind = ANY($1) \
             ORDER BY seq ASC",
            &[&projection_kinds],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "replay qm.events for projection verification",
            source,
        })?;

    let mut exp_dispatches: BTreeMap<String, ExpectedDispatch> = BTreeMap::new();
    let mut exp_cleanup: BTreeMap<String, ExpectedCleanup> = BTreeMap::new();
    let mut exp_verify: BTreeMap<String, ExpectedVerification> = BTreeMap::new();
    let mut exp_alerts: BTreeMap<String, ExpectedScheduleAlert> = BTreeMap::new();
    // (task_id, message_id) pairs recorded in message.hook_delivered events.
    let mut hook_delivered_events: BTreeSet<(String, String)> = BTreeSet::new();

    for row in event_rows {
        let seq: i64 = row.get(0);
        let event_id: String = row.get(1);
        let kind: String = row.get(2);
        let task_id: String = row.get(3);
        let actor: String = row.get(4);
        let raw_payload: String = row.get(5);
        let created_at: SystemTime = row.get(6);
        let created_str = format_system_time_rfc3339(created_at);

        // Projections FK-reference qm.tasks; skip events for deleted tasks if any.
        if !task_status.contains_key(&task_id) {
            continue;
        }
        let payload: Value = serde_json::from_str(&raw_payload).unwrap_or(Value::Null);

        match kind.as_str() {
            EVENT_TASK_DISPATCHED => {
                let mode = if payload.get("mode").and_then(Value::as_str) == Some("verify") {
                    "verify".to_string()
                } else {
                    "work".to_string()
                };
                let pane_id = payload["pane_id"].as_str().unwrap_or("").to_string();
                let wt = payload["worktree_path"].as_str().unwrap_or("").to_string();

                for prev in exp_dispatches.values_mut() {
                    if prev.task_id == task_id
                        && (prev.state == DISPATCH_STATE_ACTIVE
                            || prev.state == DISPATCH_STATE_LAUNCHING)
                        && (prev.mode == mode || (!pane_id.is_empty() && prev.pane_id == pane_id))
                    {
                        prev.state = DISPATCH_STATE_DETACHED.to_string();
                    }
                }

                exp_dispatches.insert(
                    event_id.clone(),
                    ExpectedDispatch {
                        event_id,
                        event_seq: seq,
                        task_id,
                        mode,
                        state: DISPATCH_STATE_ACTIVE.to_string(),
                        actor,
                        agent_name: payload["agent_name"].as_str().unwrap_or("").to_string(),
                        agent_kind: payload["agent_kind"].as_str().unwrap_or("").to_string(),
                        model: payload["model"]
                            .as_str()
                            .map(str::trim)
                            .filter(|s| !s.is_empty())
                            .map(ToString::to_string),
                        workspace_id: payload["workspace_id"].as_str().unwrap_or("").to_string(),
                        pane_id,
                        tab_id: payload["tab_id"]
                            .as_str()
                            .map(str::trim)
                            .filter(|s| !s.is_empty())
                            .map(ToString::to_string),
                        worktree_path: wt,
                        branch: payload["branch"].as_str().unwrap_or("").to_string(),
                        claim_fencing: payload["claim_fencing"].as_i64().unwrap_or(0),
                        dispatched_at: created_str,
                    },
                );
            }
            EVENT_TASK_DISPATCH_FAILED => {
                let mode = if payload.get("mode").and_then(Value::as_str) == Some("verify") {
                    "verify".to_string()
                } else {
                    "work".to_string()
                };
                exp_dispatches.insert(
                    event_id.clone(),
                    ExpectedDispatch {
                        event_id,
                        event_seq: seq,
                        task_id,
                        mode,
                        state: DISPATCH_STATE_FAILED.to_string(),
                        actor,
                        agent_name: payload["agent_name"].as_str().unwrap_or("").to_string(),
                        agent_kind: payload["agent_kind"].as_str().unwrap_or("").to_string(),
                        model: payload["model"]
                            .as_str()
                            .map(str::trim)
                            .filter(|s| !s.is_empty())
                            .map(ToString::to_string),
                        workspace_id: payload["workspace_id"].as_str().unwrap_or("").to_string(),
                        pane_id: payload["pane_id"].as_str().unwrap_or("").to_string(),
                        tab_id: payload["tab_id"]
                            .as_str()
                            .map(str::trim)
                            .filter(|s| !s.is_empty())
                            .map(ToString::to_string),
                        worktree_path: payload["worktree_path"].as_str().unwrap_or("").to_string(),
                        branch: payload["branch"].as_str().unwrap_or("").to_string(),
                        claim_fencing: payload["claim_fencing"].as_i64().unwrap_or(0),
                        dispatched_at: created_str,
                    },
                );
            }
            EVENT_TASK_CLOSED => {
                for d in exp_dispatches.values_mut() {
                    if d.task_id == task_id
                        && (d.state == DISPATCH_STATE_ACTIVE || d.state == DISPATCH_STATE_LAUNCHING)
                    {
                        d.state = DISPATCH_STATE_DETACHED.to_string();
                    }
                }
                let ctx = payload
                    .get("context_digest")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string);
                exp_verify.insert(
                    task_id.clone(),
                    ExpectedVerification {
                        task_id,
                        latest_event_seq: seq,
                        latest_event_id: event_id,
                        latest_event_kind: EVENT_TASK_CLOSED.to_string(),
                        latest_outcome: "closed".to_string(),
                        latest_actor: actor,
                        latest_created_at: created_str,
                        context_digest: ctx,
                        awaiting_attestation: false,
                        standing_failure_event_id: None,
                        standing_failure_digest: None,
                    },
                );
            }
            EVENT_TASK_CLEANUP => {
                let raw_outcome = payload
                    .get("outcome")
                    .and_then(Value::as_str)
                    .unwrap_or("failed");
                let outcome = match raw_outcome {
                    "cleaned"
                    | "already_clean"
                    | "preserved"
                    | "skipped_live_worker"
                    | "partial"
                    | "failed"
                    | "no_dispatch"
                    | "dry_run" => raw_outcome.to_string(),
                    _ => "failed".to_string(),
                };
                if outcome == "cleaned" || outcome == "already_clean" {
                    for d in exp_dispatches.values_mut() {
                        if d.task_id == task_id
                            && (d.state == DISPATCH_STATE_ACTIVE
                                || d.state == DISPATCH_STATE_LAUNCHING
                                || d.state == DISPATCH_STATE_DETACHED)
                        {
                            d.state = DISPATCH_STATE_CLEANED.to_string();
                        }
                    }
                }
                let dispatch_event_id = payload
                    .get("dispatch_event_id")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string);
                exp_cleanup.insert(
                    task_id.clone(),
                    ExpectedCleanup {
                        task_id,
                        event_id,
                        event_seq: seq,
                        actor,
                        latest_dispatch_event_id: dispatch_event_id,
                        outcome,
                        cleaned_at: created_str,
                    },
                );
            }
            EVENT_VERIFY_FAILED | EVENT_VERIFY_UNVERIFIABLE | EVENT_VERIFY_WEAK => {
                let outcome = match kind.as_str() {
                    EVENT_VERIFY_FAILED => "failed",
                    EVENT_VERIFY_UNVERIFIABLE => "unverifiable",
                    _ => "weak",
                };
                let ctx = payload
                    .get("context_digest")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string);
                let awaiting = kind == EVENT_VERIFY_UNVERIFIABLE
                    && payload
                        .get("awaiting_attestation")
                        .and_then(Value::as_bool)
                        .unwrap_or(false);
                let prev = exp_verify.get(&task_id);
                let (sf_id, sf_digest) = if kind == EVENT_VERIFY_FAILED {
                    (Some(event_id.clone()), ctx.clone())
                } else {
                    (
                        prev.and_then(|p| p.standing_failure_event_id.clone()),
                        prev.and_then(|p| p.standing_failure_digest.clone()),
                    )
                };
                exp_verify.insert(
                    task_id.clone(),
                    ExpectedVerification {
                        task_id,
                        latest_event_seq: seq,
                        latest_event_id: event_id,
                        latest_event_kind: kind,
                        latest_outcome: outcome.to_string(),
                        latest_actor: actor,
                        latest_created_at: created_str,
                        context_digest: ctx,
                        awaiting_attestation: awaiting,
                        standing_failure_event_id: sf_id,
                        standing_failure_digest: sf_digest,
                    },
                );
            }
            EVENT_SCHEDULE_STUCK => {
                let schedule_name = payload["schedule_name"].as_str().unwrap_or("").to_string();
                let reason_code = payload["reason_code"].as_str().unwrap_or("").to_string();
                let summary = payload["summary"].as_str().unwrap_or("").to_string();
                exp_alerts.insert(
                    task_id.clone(),
                    ExpectedScheduleAlert {
                        task_id,
                        schedule_name,
                        reason_code,
                        summary,
                        active: true,
                        event_id,
                        event_seq: seq,
                        detected_at: created_str,
                    },
                );
            }
            EVENT_SCHEDULE_STUCK_CLEARED => {
                let prev = exp_alerts.get(&task_id).cloned();
                exp_alerts.insert(
                    task_id.clone(),
                    ExpectedScheduleAlert {
                        task_id,
                        schedule_name: prev
                            .as_ref()
                            .map(|p| p.schedule_name.clone())
                            .unwrap_or_default(),
                        reason_code: prev
                            .as_ref()
                            .map(|p| p.reason_code.clone())
                            .unwrap_or_default(),
                        summary: prev.as_ref().map(|p| p.summary.clone()).unwrap_or_default(),
                        active: false,
                        event_id,
                        event_seq: seq,
                        detected_at: prev.map(|p| p.detected_at).unwrap_or(created_str),
                    },
                );
            }
            EVENT_MESSAGE_HOOK_DELIVERED => {
                if let Some(arr) = payload.get("message_ids").and_then(Value::as_array) {
                    for mid in arr.iter().filter_map(Value::as_str) {
                        if !mid.trim().is_empty() {
                            hook_delivered_events.insert((task_id.clone(), mid.to_string()));
                        }
                    }
                }
            }
            _ => {}
        }
    }

    // Mirror backfill rule: closed tasks without a task.closed event have
    // detached dispatches, and if historical pre-0003 data had conflicting
    // live pane/worktree bindings, only the highest event_seq stays active.
    for d in exp_dispatches.values_mut() {
        if d.state == DISPATCH_STATE_ACTIVE
            && task_status.get(&d.task_id).map(String::as_str) == Some("closed")
        {
            d.state = DISPATCH_STATE_DETACHED.to_string();
        }
    }
    {
        let mut max_seq_by_pane: HashMap<String, i64> = HashMap::new();
        let mut max_seq_by_wt: HashMap<String, i64> = HashMap::new();
        for d in exp_dispatches.values() {
            if d.state != DISPATCH_STATE_ACTIVE {
                continue;
            }
            if !d.pane_id.is_empty() {
                let e = max_seq_by_pane
                    .entry(d.pane_id.clone())
                    .or_insert(d.event_seq);
                if d.event_seq > *e {
                    *e = d.event_seq;
                }
            }
            let wt_norm = normalize_worktree_path(&d.worktree_path);
            if d.mode == "work" && !wt_norm.is_empty() && wt_norm != "." {
                let e = max_seq_by_wt.entry(wt_norm).or_insert(d.event_seq);
                if d.event_seq > *e {
                    *e = d.event_seq;
                }
            }
        }
        for d in exp_dispatches.values_mut() {
            if d.state != DISPATCH_STATE_ACTIVE {
                continue;
            }
            let pane_loses = !d.pane_id.is_empty()
                && max_seq_by_pane
                    .get(&d.pane_id)
                    .is_some_and(|&max_s| d.event_seq < max_s);
            let wt_norm = normalize_worktree_path(&d.worktree_path);
            let wt_loses = d.mode == "work"
                && !wt_norm.is_empty()
                && wt_norm != "."
                && max_seq_by_wt
                    .get(&wt_norm)
                    .is_some_and(|&max_s| d.event_seq < max_s);
            if pane_loses || wt_loses {
                d.state = DISPATCH_STATE_DETACHED.to_string();
            }
        }
    }

    let mut mismatches: Vec<ProjectionMismatch> = Vec::new();
    let mut tables: Vec<ProjectionTableCheck> = Vec::new();

    // 1. Compare qm.task_dispatches
    {
        let actual_rows = tx
            .query(
                "SELECT event_id, event_seq, task_id, mode, state, actor, agent_name, agent_kind, \
                        model, workspace_id, pane_id, tab_id, worktree_path, branch, \
                        claim_fencing, dispatched_at \
                 FROM qm.task_dispatches \
                 ORDER BY event_id ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.task_dispatches for projection verification",
                source,
            })?;
        let mut actual: BTreeMap<String, ExpectedDispatch> = BTreeMap::new();
        for r in actual_rows {
            let dispatched_at: SystemTime = r.get(15);
            let eid: String = r.get(0);
            actual.insert(
                eid.clone(),
                ExpectedDispatch {
                    event_id: eid,
                    event_seq: r.get(1),
                    task_id: r.get(2),
                    mode: r.get(3),
                    state: r.get(4),
                    actor: r.get(5),
                    agent_name: r.get(6),
                    agent_kind: r.get(7),
                    model: r.get(8),
                    workspace_id: r.get(9),
                    pane_id: r.get(10),
                    tab_id: r.get(11),
                    worktree_path: r.get(12),
                    branch: r.get(13),
                    claim_fencing: r.get(14),
                    dispatched_at: format_system_time_rfc3339(dispatched_at),
                },
            );
        }
        let before = mismatches.len();
        diff_maps(
            "qm.task_dispatches",
            &exp_dispatches,
            &actual,
            &mut mismatches,
        );
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.task_dispatches".to_string(),
            ok: diff_count == 0,
            expected_rows: exp_dispatches.len(),
            actual_rows: actual.len(),
            mismatch_count: diff_count,
        });
    }

    // 2. Compare qm.task_cleanup_state
    {
        let actual_rows = tx
            .query(
                "SELECT task_id, event_id, event_seq, actor, latest_dispatch_event_id, \
                        outcome, cleaned_at \
                 FROM qm.task_cleanup_state \
                 ORDER BY task_id ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.task_cleanup_state for projection verification",
                source,
            })?;
        let mut actual: BTreeMap<String, ExpectedCleanup> = BTreeMap::new();
        for r in actual_rows {
            let cleaned_at: SystemTime = r.get(6);
            let tid: String = r.get(0);
            actual.insert(
                tid.clone(),
                ExpectedCleanup {
                    task_id: tid,
                    event_id: r.get(1),
                    event_seq: r.get(2),
                    actor: r.get(3),
                    latest_dispatch_event_id: r.get(4),
                    outcome: r.get(5),
                    cleaned_at: format_system_time_rfc3339(cleaned_at),
                },
            );
        }
        let before = mismatches.len();
        diff_maps(
            "qm.task_cleanup_state",
            &exp_cleanup,
            &actual,
            &mut mismatches,
        );
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.task_cleanup_state".to_string(),
            ok: diff_count == 0,
            expected_rows: exp_cleanup.len(),
            actual_rows: actual.len(),
            mismatch_count: diff_count,
        });
    }

    // 3. Compare qm.task_verification_state
    {
        let actual_rows = tx
            .query(
                "SELECT task_id, latest_event_seq, latest_event_id, latest_event_kind, \
                        latest_outcome, latest_actor, latest_created_at, context_digest, \
                        awaiting_attestation, standing_failure_event_id, standing_failure_digest \
                 FROM qm.task_verification_state \
                 ORDER BY task_id ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.task_verification_state for projection verification",
                source,
            })?;
        let mut actual: BTreeMap<String, ExpectedVerification> = BTreeMap::new();
        for r in actual_rows {
            let created_at: SystemTime = r.get(6);
            let tid: String = r.get(0);
            actual.insert(
                tid.clone(),
                ExpectedVerification {
                    task_id: tid,
                    latest_event_seq: r.get(1),
                    latest_event_id: r.get(2),
                    latest_event_kind: r.get(3),
                    latest_outcome: r.get(4),
                    latest_actor: r.get(5),
                    latest_created_at: format_system_time_rfc3339(created_at),
                    context_digest: r.get(7),
                    awaiting_attestation: r.get(8),
                    standing_failure_event_id: r.get(9),
                    standing_failure_digest: r.get(10),
                },
            );
        }
        let before = mismatches.len();
        diff_maps(
            "qm.task_verification_state",
            &exp_verify,
            &actual,
            &mut mismatches,
        );
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.task_verification_state".to_string(),
            ok: diff_count == 0,
            expected_rows: exp_verify.len(),
            actual_rows: actual.len(),
            mismatch_count: diff_count,
        });
    }

    // 4. Compare qm.task_schedule_alerts
    {
        let actual_rows = tx
            .query(
                "SELECT task_id, schedule_name, reason_code, summary, active, \
                        event_id, event_seq, detected_at \
                 FROM qm.task_schedule_alerts \
                 ORDER BY task_id ASC",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.task_schedule_alerts for projection verification",
                source,
            })?;
        let mut actual: BTreeMap<String, ExpectedScheduleAlert> = BTreeMap::new();
        for r in actual_rows {
            let detected_at: SystemTime = r.get(7);
            let tid: String = r.get(0);
            actual.insert(
                tid.clone(),
                ExpectedScheduleAlert {
                    task_id: tid,
                    schedule_name: r.get(1),
                    reason_code: r.get(2),
                    summary: r.get(3),
                    active: r.get(4),
                    event_id: r.get(5),
                    event_seq: r.get(6),
                    detected_at: format_system_time_rfc3339(detected_at),
                },
            );
        }
        let before = mismatches.len();
        diff_maps(
            "qm.task_schedule_alerts",
            &exp_alerts,
            &actual,
            &mut mismatches,
        );
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.task_schedule_alerts".to_string(),
            ok: diff_count == 0,
            expected_rows: exp_alerts.len(),
            actual_rows: actual.len(),
            mismatch_count: diff_count,
        });
    }

    // 5. Verify qm.message_deliveries parity against legacy metadata JSONB +
    //    `message.hook_delivered` events.
    {
        let msg_rows = tx
            .query("SELECT id, metadata::text FROM qm.messages", &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.messages for delivery projection verification",
                source,
            })?;
        let mut live_message_ids: BTreeSet<String> = BTreeSet::new();
        let mut expected_from_meta: BTreeSet<(String, String, String)> = BTreeSet::new();
        for r in msg_rows {
            let mid: String = r.get(0);
            let meta_raw: String = r.get(1);
            live_message_ids.insert(mid.clone());
            if let Ok(meta) = serde_json::from_str::<Value>(&meta_raw) {
                if let Some(obj) = meta
                    .get(MSG_META_HOOK_DELIVERED_BY_TASK)
                    .and_then(Value::as_object)
                {
                    for key in obj.keys() {
                        if !key.trim().is_empty() {
                            expected_from_meta.insert((
                                mid.clone(),
                                key.clone(),
                                DELIVERY_CHANNEL_HOOK_INBOUND.to_string(),
                            ));
                        }
                    }
                }
                if let Some(obj) = meta
                    .get(MSG_META_ANSWER_HOOK_DELIVERED_BY_TASK)
                    .and_then(Value::as_object)
                {
                    for key in obj.keys() {
                        if !key.trim().is_empty() {
                            expected_from_meta.insert((
                                mid.clone(),
                                key.clone(),
                                DELIVERY_CHANNEL_HOOK_ANSWER.to_string(),
                            ));
                        }
                    }
                }
            }
        }

        let actual_rows = tx
            .query(
                "SELECT message_id, recipient_key, channel \
                 FROM qm.message_deliveries",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.message_deliveries for projection verification",
                source,
            })?;
        let mut actual_set: BTreeSet<(String, String, String)> = BTreeSet::new();
        let mut delivered_by_msg_and_task: BTreeSet<(String, String)> = BTreeSet::new();
        for r in actual_rows {
            let mid: String = r.get(0);
            let recipient: String = r.get(1);
            let channel: String = r.get(2);
            let base_task = recipient
                .split(':')
                .next()
                .unwrap_or(&recipient)
                .to_string();
            delivered_by_msg_and_task.insert((base_task, mid.clone()));
            actual_set.insert((mid, recipient, channel));
        }

        let before = mismatches.len();
        for triple in &expected_from_meta {
            if !actual_set.contains(triple) {
                mismatches.push(ProjectionMismatch {
                    table: "qm.message_deliveries".to_string(),
                    key: format!("{}:{}:{}", triple.0, triple.1, triple.2),
                    detail: "missing delivery row backfilled from legacy message metadata"
                        .to_string(),
                });
            }
        }
        let mut expected_event_pairs = 0usize;
        for (tid, mid) in &hook_delivered_events {
            if !live_message_ids.contains(mid) {
                continue;
            }
            expected_event_pairs += 1;
            if !delivered_by_msg_and_task.contains(&(tid.clone(), mid.clone())) {
                mismatches.push(ProjectionMismatch {
                    table: "qm.message_deliveries".to_string(),
                    key: format!("{mid}:{tid}"),
                    detail:
                        "message.hook_delivered event recorded delivery without matching qm.message_deliveries row"
                            .to_string(),
                });
            }
        }
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.message_deliveries".to_string(),
            ok: diff_count == 0,
            expected_rows: expected_from_meta.len().max(expected_event_pairs),
            actual_rows: actual_set.len(),
            mismatch_count: diff_count,
        });
    }

    // 6. Verify qm.task_submissions parity against task.submitted events.
    {
        let ev_rows = tx
            .query(
                "SELECT e.event_id, e.seq, e.entity_id, e.actor, e.payload::text \
                 FROM qm.events e \
                 JOIN qm.tasks t ON t.id = e.entity_id \
                 WHERE e.entity_type = 'task' AND e.kind = $1 \
                 ORDER BY e.seq ASC",
                &[&EVENT_TASK_SUBMITTED],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read task.submitted events for projection verification",
                source,
            })?;
        let mut expected_subs: BTreeMap<String, (String, String, String, i64)> = BTreeMap::new();
        for r in ev_rows {
            let event_id: String = r.get(0);
            let event_seq: i64 = r.get(1);
            let task_id: String = r.get(2);
            let actor: String = r.get(3);
            let payload_raw: String = r.get(4);
            if let Ok(payload) = serde_json::from_str::<Value>(&payload_raw) {
                if let Some(sub_id) = payload.get("submission_id").and_then(Value::as_str) {
                    let head_sha = payload
                        .get("head_sha")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .to_string();
                    expected_subs.insert(
                        sub_id.to_string(),
                        (task_id, actor, format!("{head_sha}:{event_id}"), event_seq),
                    );
                }
            }
        }

        let actual_rows = tx
            .query(
                "SELECT submission_id, task_id, submitted_by, head_sha, event_id, event_seq \
                 FROM qm.task_submissions",
                &[],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read qm.task_submissions for projection verification",
                source,
            })?;
        let mut actual_subs: BTreeMap<String, (String, String, String, i64)> = BTreeMap::new();
        for r in actual_rows {
            let sub_id: String = r.get(0);
            let task_id: String = r.get(1);
            let submitted_by: String = r.get(2);
            let head_sha: String = r.get(3);
            let event_id: String = r.get(4);
            let event_seq: i64 = r.get(5);
            actual_subs.insert(
                sub_id,
                (
                    task_id,
                    submitted_by,
                    format!("{head_sha}:{event_id}"),
                    event_seq,
                ),
            );
        }

        let before = mismatches.len();
        diff_maps(
            "qm.task_submissions",
            &expected_subs,
            &actual_subs,
            &mut mismatches,
        );
        let diff_count = mismatches.len() - before;
        tables.push(ProjectionTableCheck {
            table: "qm.task_submissions".to_string(),
            ok: diff_count == 0,
            expected_rows: expected_subs.len(),
            actual_rows: actual_subs.len(),
            mismatch_count: diff_count,
        });
    }

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit verify_projections transaction",
        source,
    })?;

    let ok = mismatches.is_empty();
    Ok(ProjectionVerificationReport {
        ok,
        tables,
        mismatches,
    })
}

fn diff_maps<T: std::fmt::Debug + PartialEq>(
    table: &str,
    expected: &BTreeMap<String, T>,
    actual: &BTreeMap<String, T>,
    mismatches: &mut Vec<ProjectionMismatch>,
) {
    for (k, exp) in expected {
        match actual.get(k) {
            None => mismatches.push(ProjectionMismatch {
                table: table.to_string(),
                key: k.clone(),
                detail: format!("missing projection row (expected {exp:?})"),
            }),
            Some(act) if act != exp => mismatches.push(ProjectionMismatch {
                table: table.to_string(),
                key: k.clone(),
                detail: format!("row mismatch: expected {exp:?}, actual {act:?}"),
            }),
            Some(_) => {}
        }
    }
    for (k, act) in actual {
        if !expected.contains_key(k) {
            mismatches.push(ProjectionMismatch {
                table: table.to_string(),
                key: k.clone(),
                detail: format!("unexpected extra projection row ({act:?})"),
            });
        }
    }
}
