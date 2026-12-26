//! Postgres persistence for Sprint 3 watches, cron routines (`qm.watches`),
//! evaluation receipts (`qm.watch_evaluations` + `qm.evidence_artifacts` kind `watch_probe`),
//! and wake-storm counting queries.

use std::time::{Duration, SystemTime};

use qm_core::{
    arm_watch, compute_evidence_receipt_sha256, format_system_time_rfc3339, is_valid_turn_id,
    mint_protocol_id, require_task_id, require_watch_id, sha256_hex, transition_watch,
    truncate_snippet, truncate_to_micros, ArmWatchCommand, DomainError, EvidenceArtifactKind,
    WakeWindow, WatchAggregate, WatchCommand, WatchEvalOutcome, WatchEvaluationRecord,
    WatchOnTrigger, WatchProbeKind, WatchRecord, WatchState, EVENT_WATCH_PROBE,
    MAX_ARTIFACT_SNIPPET_BYTES, WAKE_STORM_WINDOW_SECS,
};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_with_id_tx, WriteStore};

async fn append_minted_event_tx(
    tx: &Transaction<'_>,
    kind: &str,
    entity_type: &str,
    entity_id: &str,
    actor: &str,
    payload: &Value,
    now: SystemTime,
) -> Result<(String, i64), StoreError> {
    let event_id = mint_protocol_id("evt")?;
    let seq = append_event_with_id_tx(
        tx,
        &event_id,
        kind,
        entity_type,
        entity_id,
        actor,
        payload,
        now,
    )
    .await?;
    Ok((event_id, seq))
}

pub(crate) const SELECT_WATCH_COLS: &str = "\
    watch_id, label, probe_kind, probe_spec_json::text, state, on_trigger, \
    interval_secs, max_triggers, trigger_count, wake_window_json::text, \
    cursor_json::text, eval_fencing, consecutive_failures, last_error, \
    task_id, source_turn_id, root_correlation_id, causal_depth, \
    next_check_at, snoozed_until, expires_at, last_checked_at, last_triggered_at, \
    created_at, updated_at";

/// Filter for listing watches.
#[derive(Debug, Clone, Default)]
pub struct WatchListFilter {
    pub state: Option<WatchState>,
    pub probe_kind: Option<WatchProbeKind>,
    pub include_terminal: bool,
    pub limit: i64,
}

/// Input for arming a new watch or cron routine.
#[derive(Debug, Clone)]
pub struct CreateWatchInput {
    pub label: String,
    pub probe_kind: WatchProbeKind,
    pub probe_spec_json: Value,
    pub on_trigger: WatchOnTrigger,
    pub interval_secs: i32,
    pub max_triggers: Option<i32>,
    pub wake_window: Option<WakeWindow>,
    pub initial_cursor: Option<Value>,
    pub task_id: Option<String>,
    pub source_turn_id: Option<String>,
    pub root_correlation_id: String,
    pub causal_depth: Option<i32>,
    pub next_check_at: Option<SystemTime>,
    pub expires_at: Option<SystemTime>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input for persisting a `watch_probe` cryptographic evidence artifact (`art-<12 hex>`).
#[derive(Debug, Clone)]
pub struct WatchProbeReceiptInput {
    pub watch_id: String,
    pub probe_kind: WatchProbeKind,
    pub target_summary: String,
    pub passed: bool,
    pub output_snippet: String,
    pub raw_evidence: Value,
    pub duration_ms: i64,
    pub actor: String,
}

/// Input for completing a fenced watch evaluation (`Evaluating -> Armed | Triggered | CoolingDown | Snoozed | FailedBackoff`).
#[derive(Debug, Clone)]
pub struct CompleteWatchEvalInput {
    pub watch_id: String,
    pub eval_fencing: i64,
    pub command: WatchCommand,
    pub evidence_json: Value,
    pub receipt: Option<WatchProbeReceiptInput>,
    pub duration_ms: i32,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Result returned when completing a watch evaluation.
#[derive(Debug, Clone)]
pub struct CompleteWatchEvalResult {
    pub watch: WatchRecord,
    pub evaluation: WatchEvaluationRecord,
    pub emit_trigger: bool,
    pub trigger_event_id: Option<String>,
    pub alert_operator_failures: bool,
}

/// Result returned when waking a snoozed watch whose wake window opened.
#[derive(Debug, Clone)]
pub struct WakeSnoozedWatchResult {
    pub watch: WatchRecord,
    pub emit_trigger: bool,
    pub trigger_event_id: Option<String>,
    pub snoozed_payload: Option<Value>,
}

pub(crate) fn scan_watch(row: &Row) -> Result<(WatchRecord, WatchAggregate), StoreError> {
    let probe_kind_str: String = row.get(2);
    let probe_kind = WatchProbeKind::parse(&probe_kind_str)?;
    let spec_text: String = row.get(3);
    let probe_spec_json: Value = serde_json::from_str(&spec_text)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let state_str: String = row.get(4);
    let state = WatchState::parse(&state_str)?;
    let on_trigger_str: String = row.get(5);
    let on_trigger = WatchOnTrigger::parse(&on_trigger_str)?;
    let wake_window_text: Option<String> = row.get(9);
    let wake_window: Option<WakeWindow> = match wake_window_text {
        Some(t) => Some(
            serde_json::from_str(&t)
                .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?,
        ),
        None => None,
    };
    let cursor_text: String = row.get(10);
    let cursor_json: Value = serde_json::from_str(&cursor_text)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;

    let next_check_at: SystemTime = row.get(18);
    let snoozed_until: Option<SystemTime> = row.get(19);
    let expires_at: Option<SystemTime> = row.get(20);
    let last_checked_at: Option<SystemTime> = row.get(21);
    let last_triggered_at: Option<SystemTime> = row.get(22);
    let created_at: SystemTime = row.get(23);
    let updated_at: SystemTime = row.get(24);

    let record = WatchRecord {
        watch_id: row.get(0),
        label: row.get(1),
        probe_kind,
        probe_spec_json: probe_spec_json.clone(),
        state,
        on_trigger,
        interval_secs: row.get(6),
        max_triggers: row.get(7),
        trigger_count: row.get(8),
        wake_window: wake_window.clone(),
        cursor_json: cursor_json.clone(),
        eval_fencing: row.get(11),
        consecutive_failures: row.get(12),
        last_error: row.get(13),
        task_id: row.get(14),
        source_turn_id: row.get(15),
        root_correlation_id: row.get(16),
        causal_depth: row.get(17),
        next_check_at: format_system_time_rfc3339(next_check_at),
        snoozed_until: snoozed_until.map(format_system_time_rfc3339),
        expires_at: expires_at.map(format_system_time_rfc3339),
        last_checked_at: last_checked_at.map(format_system_time_rfc3339),
        last_triggered_at: last_triggered_at.map(format_system_time_rfc3339),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    };

    let agg = WatchAggregate {
        watch_id: record.watch_id.clone(),
        label: record.label.clone(),
        probe_kind,
        probe_spec_json,
        state,
        on_trigger,
        interval_secs: record.interval_secs,
        max_triggers: record.max_triggers,
        trigger_count: record.trigger_count,
        wake_window,
        cursor_json,
        eval_fencing: record.eval_fencing,
        consecutive_failures: record.consecutive_failures,
        last_error: record.last_error.clone(),
        task_id: record.task_id.clone(),
        source_turn_id: record.source_turn_id.clone(),
        root_correlation_id: record.root_correlation_id.clone(),
        causal_depth: record.causal_depth,
        next_check_at: truncate_to_micros(next_check_at),
        snoozed_until: snoozed_until.map(truncate_to_micros),
        expires_at: expires_at.map(truncate_to_micros),
        last_checked_at: last_checked_at.map(truncate_to_micros),
        last_triggered_at: last_triggered_at.map(truncate_to_micros),
    };

    Ok((record, agg))
}

pub(crate) fn scan_evaluation(row: &Row) -> Result<WatchEvaluationRecord, StoreError> {
    let outcome_str: String = row.get(2);
    let outcome = WatchEvalOutcome::parse(&outcome_str)?;
    let evidence_text: String = row.get(3);
    let evidence_json: Value = serde_json::from_str(&evidence_text)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let evaluated_at: SystemTime = row.get(7);
    Ok(WatchEvaluationRecord {
        eval_id: row.get(0),
        watch_id: row.get(1),
        outcome,
        evidence_json,
        artifact_id: row.get(4),
        trigger_event_id: row.get(5),
        duration_ms: row.get(6),
        evaluated_at: format_system_time_rfc3339(evaluated_at),
    })
}

async fn get_watch_tx(
    tx: &Transaction<'_>,
    watch_id: &str,
    for_update: bool,
) -> Result<(WatchRecord, WatchAggregate), StoreError> {
    let id = require_watch_id(watch_id)?;
    let lock_clause = if for_update { " FOR UPDATE" } else { "" };
    let sql =
        format!("SELECT {SELECT_WATCH_COLS} FROM qm.watches WHERE watch_id = $1{lock_clause}");
    let row = tx
        .query_opt(&sql, &[&id])
        .await
        .map_err(|source| StoreError::Query {
            context: "select watch",
            source,
        })?
        .ok_or_else(|| StoreError::NotFound(format!("watch {id} not found")))?;
    scan_watch(&row)
}

async fn list_watches_tx(
    tx: &Transaction<'_>,
    filter: &WatchListFilter,
) -> Result<Vec<WatchRecord>, StoreError> {
    let limit = if filter.limit <= 0 {
        100
    } else {
        filter.limit.clamp(1, 500)
    };
    let state_param = filter.state.map(|s| s.as_str().to_string());
    let kind_param = filter.probe_kind.map(|k| k.as_str().to_string());
    let include_terminal = filter.include_terminal || filter.state.is_some();

    let sql = format!(
        "SELECT {SELECT_WATCH_COLS} \
         FROM qm.watches \
         WHERE ($1::text IS NULL OR state = $1) \
           AND ($2::text IS NULL OR probe_kind = $2) \
           AND ($3::boolean OR state NOT IN ('triggered','expired','canceled')) \
         ORDER BY \
           CASE WHEN state IN ('armed','evaluating','snoozed','cooling_down','failed_backoff') THEN 0 ELSE 1 END ASC, \
           next_check_at ASC, \
           created_at DESC \
         LIMIT $4"
    );
    let rows = tx
        .query(
            &sql,
            &[&state_param, &kind_param, &include_terminal, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list watches",
            source,
        })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let (rec, _) = scan_watch(&row)?;
        out.push(rec);
    }
    Ok(out)
}

async fn list_watch_evaluations_tx(
    tx: &Transaction<'_>,
    watch_id: &str,
    limit: i64,
) -> Result<Vec<WatchEvaluationRecord>, StoreError> {
    let id = require_watch_id(watch_id)?;
    let lim = limit.clamp(1, 200);
    let rows = tx
        .query(
            "SELECT eval_id, watch_id, outcome, evidence_json::text, artifact_id, \
                    trigger_event_id, duration_ms, evaluated_at \
             FROM qm.watch_evaluations \
             WHERE watch_id = $1 \
             ORDER BY evaluated_at DESC, eval_id DESC \
             LIMIT $2",
            &[&id, &lim],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list watch evaluations",
            source,
        })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        out.push(scan_evaluation(&row)?);
    }
    Ok(out)
}

async fn insert_watch_probe_artifact_tx(
    tx: &Transaction<'_>,
    task_id: Option<&str>,
    receipt: &WatchProbeReceiptInput,
    now: SystemTime,
) -> Result<String, StoreError> {
    let artifact_id = mint_protocol_id("art")?;
    let evidence_text =
        serde_json::to_string(&receipt.raw_evidence).unwrap_or_else(|_| "{}".to_string());
    let stdout_sha256 = sha256_hex(evidence_text.as_bytes());
    let stderr_sha256 = sha256_hex(b"");
    let command = format!(
        "watch_probe:{} ({})",
        receipt.probe_kind,
        receipt.target_summary.trim()
    );
    let argv = vec![
        "watch_probe".to_string(),
        receipt.probe_kind.as_str().to_string(),
        receipt.watch_id.clone(),
    ];
    let exit_code = if receipt.passed { 0 } else { 1 };
    let task_id_for_hash = task_id.unwrap_or("");
    let receipt_sha256 = compute_evidence_receipt_sha256(
        &artifact_id,
        task_id_for_hash,
        EvidenceArtifactKind::WatchProbe,
        "",
        &command,
        &argv,
        exit_code,
        receipt.passed,
        &stdout_sha256,
        &stderr_sha256,
    )?;

    let (event_id, _seq) = append_minted_event_tx(
        tx,
        EVENT_WATCH_PROBE,
        "watch",
        &receipt.watch_id,
        &receipt.actor,
        &json!({
            "artifact_id": artifact_id,
            "watch_id": receipt.watch_id,
            "probe_kind": receipt.probe_kind.as_str(),
            "passed": receipt.passed,
            "receipt_sha256": receipt_sha256,
        }),
        now,
    )
    .await?;

    let argv_json = serde_json::to_string(&argv).unwrap_or_else(|_| "[]".to_string());
    let snippet = truncate_snippet(&receipt.output_snippet, MAX_ARTIFACT_SNIPPET_BYTES);
    let duration_ms = receipt.duration_ms.max(0);

    tx.execute(
        "INSERT INTO qm.evidence_artifacts ( \
             artifact_id, task_id, kind, gate_name, head_sha, command, argv_json, \
             exit_code, passed, stdout_sha256, stderr_sha256, output_snippet, \
             duration_ms, actor, review_round, cwd, receipt_sha256, event_id, recorded_at \
         ) VALUES ( \
             $1, $2, 'watch_probe', $3, '', $4, $5::text::jsonb, \
             $6, $7, $8, $9, $10, \
             $11, $12, NULL, '', $13, $14, $15 \
         )",
        &[
            &artifact_id,
            &task_id,
            &receipt.probe_kind.as_str(),
            &command,
            &argv_json,
            &exit_code,
            &receipt.passed,
            &stdout_sha256,
            &stderr_sha256,
            &snippet,
            &duration_ms,
            &receipt.actor,
            &receipt_sha256,
            &event_id,
            &now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert watch_probe evidence artifact",
        source,
    })?;

    Ok(artifact_id)
}

async fn update_watch_row_tx(
    tx: &Transaction<'_>,
    w: &WatchAggregate,
    now: SystemTime,
) -> Result<WatchRecord, StoreError> {
    let cursor_str = serde_json::to_string(&w.cursor_json)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let sql = format!(
        "UPDATE qm.watches \
         SET state = $2, \
             trigger_count = $3, \
             cursor_json = $4::text::jsonb, \
             eval_fencing = $5, \
             consecutive_failures = $6, \
             last_error = $7, \
             next_check_at = $8, \
             snoozed_until = $9, \
             last_checked_at = $10, \
             last_triggered_at = $11, \
             updated_at = $12 \
         WHERE watch_id = $1 \
         RETURNING {SELECT_WATCH_COLS}"
    );
    let row = tx
        .query_one(
            &sql,
            &[
                &w.watch_id,
                &w.state.as_str(),
                &w.trigger_count,
                &cursor_str,
                &w.eval_fencing,
                &w.consecutive_failures,
                &w.last_error,
                &w.next_check_at,
                &w.snoozed_until,
                &w.last_checked_at,
                &w.last_triggered_at,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update qm.watches row",
            source,
        })?;
    let (rec, _) = scan_watch(&row)?;
    Ok(rec)
}

impl Store {
    pub async fn get_watch(&self, watch_id: &str) -> Result<WatchRecord, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_watch tx",
                source,
            })?;
        let (rec, _) = get_watch_tx(&tx, watch_id, false).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_watch tx",
            source,
        })?;
        Ok(rec)
    }

    pub async fn list_watches(
        &self,
        filter: &WatchListFilter,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_watches tx",
                source,
            })?;
        let list = list_watches_tx(&tx, filter).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_watches tx",
            source,
        })?;
        Ok(list)
    }

    pub async fn list_watch_evaluations(
        &self,
        watch_id: &str,
        limit: i64,
    ) -> Result<Vec<WatchEvaluationRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_watch_evaluations tx",
                source,
            })?;
        let evals = list_watch_evaluations_tx(&tx, watch_id, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_watch_evaluations tx",
            source,
        })?;
        Ok(evals)
    }
}

impl WriteStore {
    pub async fn get_watch(&self, watch_id: &str) -> Result<WatchRecord, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_watch tx",
                source,
            })?;
        let (rec, _) = get_watch_tx(&tx, watch_id, false).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_watch tx",
            source,
        })?;
        Ok(rec)
    }

    pub async fn list_watches(
        &self,
        filter: &WatchListFilter,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_watches tx",
                source,
            })?;
        let list = list_watches_tx(&tx, filter).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_watches tx",
            source,
        })?;
        Ok(list)
    }

    pub async fn list_watch_evaluations(
        &self,
        watch_id: &str,
        limit: i64,
    ) -> Result<Vec<WatchEvaluationRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_watch_evaluations tx",
                source,
            })?;
        let evals = list_watch_evaluations_tx(&tx, watch_id, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_watch_evaluations tx",
            source,
        })?;
        Ok(evals)
    }

    /// Arms a new watch or cron routine in `qm.watches` and emits `watch.armed`
    /// (which fires `NOTIFY qm_events` to wake the min-heap scheduler).
    pub async fn arm_watch(&self, input: &CreateWatchInput) -> Result<WatchRecord, StoreError> {
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let watch_id = mint_protocol_id("wtc")?;
        if let Some(ref tid) = input.task_id {
            let _ = require_task_id(tid, "task_id")?;
        }
        if let Some(ref turn_id) = input.source_turn_id {
            if !is_valid_turn_id(turn_id) {
                return Err(StoreError::Domain(DomainError::InvalidInput(format!(
                    "invalid source_turn_id {turn_id:?}"
                ))));
            }
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin arm_watch tx",
                source,
            })?;

        let mut root_correlation_id = input.root_correlation_id.trim().to_string();
        let mut causal_depth = input.causal_depth.unwrap_or(0);
        if let Some(ref turn_id) = input.source_turn_id {
            let turn_row = tx
                .query_opt(
                    "SELECT root_correlation_id, causal_depth FROM qm.desk_turns WHERE turn_id = $1",
                    &[turn_id],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "lookup source_turn_id provenance",
                    source,
                })?
                .ok_or_else(|| StoreError::NotFound(format!("source turn {turn_id} not found")))?;
            let turn_root: String = turn_row.get(0);
            let turn_depth: i32 = turn_row.get(1);
            if root_correlation_id.is_empty() {
                root_correlation_id = if !turn_root.trim().is_empty() {
                    turn_root.trim().to_string()
                } else {
                    turn_id.clone()
                };
            }
            causal_depth = match input.causal_depth {
                Some(explicit) if explicit < 0 => explicit,
                Some(explicit) => explicit.max(turn_depth),
                None => turn_depth,
            };
        }

        let tr = arm_watch(
            ArmWatchCommand {
                watch_id,
                label: input.label.clone(),
                probe_kind: input.probe_kind,
                probe_spec_json: input.probe_spec_json.clone(),
                on_trigger: input.on_trigger,
                interval_secs: input.interval_secs,
                max_triggers: input.max_triggers,
                wake_window: input.wake_window.clone(),
                initial_cursor: input.initial_cursor.clone(),
                task_id: input.task_id.clone(),
                source_turn_id: input.source_turn_id.clone(),
                root_correlation_id,
                causal_depth,
                next_check_at: input.next_check_at.map(truncate_to_micros),
                expires_at: input.expires_at.map(truncate_to_micros),
            },
            now,
        )?;
        let w = &tr.watch;

        let spec_str = serde_json::to_string(&w.probe_spec_json)
            .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
        let wake_window_str = w
            .wake_window
            .as_ref()
            .map(serde_json::to_string)
            .transpose()
            .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
        let cursor_str = serde_json::to_string(&w.cursor_json)
            .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;

        let sql = format!(
            "INSERT INTO qm.watches ( \
                 watch_id, label, probe_kind, probe_spec_json, state, on_trigger, \
                 interval_secs, max_triggers, trigger_count, wake_window_json, \
                 cursor_json, eval_fencing, consecutive_failures, last_error, \
                 task_id, source_turn_id, root_correlation_id, causal_depth, \
                 next_check_at, snoozed_until, expires_at, created_at, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4::text::jsonb, $5, $6, \
                 $7, $8, $9, $10::text::jsonb, \
                 $11::text::jsonb, $12, $13, $14, \
                 $15, $16, $17, $18, \
                 $19, $20, $21, $22, $22 \
             ) RETURNING {SELECT_WATCH_COLS}"
        );

        let row = tx
            .query_one(
                &sql,
                &[
                    &w.watch_id,
                    &w.label,
                    &w.probe_kind.as_str(),
                    &spec_str,
                    &w.state.as_str(),
                    &w.on_trigger.as_str(),
                    &w.interval_secs,
                    &w.max_triggers,
                    &w.trigger_count,
                    &wake_window_str,
                    &cursor_str,
                    &w.eval_fencing,
                    &w.consecutive_failures,
                    &w.last_error,
                    &w.task_id,
                    &w.source_turn_id,
                    &w.root_correlation_id,
                    &w.causal_depth,
                    &w.next_check_at,
                    &w.snoozed_until,
                    &w.expires_at,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.watches",
                source,
            })?;

        if let Some(ev_kind) = tr.event_kind {
            let _ = append_minted_event_tx(
                &tx,
                ev_kind,
                "watch",
                &w.watch_id,
                &input.actor,
                &json!({
                    "watch_id": w.watch_id,
                    "label": w.label,
                    "probe_kind": w.probe_kind.as_str(),
                    "on_trigger": w.on_trigger.as_str(),
                    "next_check_at": format_system_time_rfc3339(w.next_check_at),
                }),
                now,
            )
            .await?;
        }

        let (rec, _) = scan_watch(&row)?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit arm_watch tx",
            source,
        })?;
        Ok(rec)
    }

    /// Lists watches whose `expires_at <= now` and are still active.
    pub async fn list_expiring_watches(
        &self,
        now: SystemTime,
        limit: i64,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let client = self.get_conn().await?;
        let sql = format!(
            "SELECT {SELECT_WATCH_COLS} \
             FROM qm.watches \
             WHERE expires_at IS NOT NULL \
               AND expires_at <= $1 \
               AND state IN ('armed','cooling_down','snoozed','failed_backoff','paused') \
             ORDER BY expires_at ASC \
             LIMIT $2"
        );
        let rows = client
            .query(&sql, &[&truncate_to_micros(now), &limit.clamp(1, 200)])
            .await
            .map_err(|source| StoreError::Query {
                context: "list expiring watches",
                source,
            })?;
        rows.iter()
            .map(scan_watch)
            .map(|r| r.map(|(w, _)| w))
            .collect()
    }

    /// Lists `snoozed` watches whose `snoozed_until <= now`.
    pub async fn list_due_snoozed_watches(
        &self,
        now: SystemTime,
        limit: i64,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let client = self.get_conn().await?;
        let sql = format!(
            "SELECT {SELECT_WATCH_COLS} \
             FROM qm.watches \
             WHERE state = 'snoozed' \
               AND snoozed_until IS NOT NULL \
               AND snoozed_until <= $1 \
             ORDER BY snoozed_until ASC \
             LIMIT $2"
        );
        let rows = client
            .query(&sql, &[&truncate_to_micros(now), &limit.clamp(1, 200)])
            .await
            .map_err(|source| StoreError::Query {
                context: "list due snoozed watches",
                source,
            })?;
        rows.iter()
            .map(scan_watch)
            .map(|r| r.map(|(w, _)| w))
            .collect()
    }

    /// Lists schedulable watches (`armed`, `cooling_down`, `failed_backoff`) whose `next_check_at <= now`.
    pub async fn list_due_watches(
        &self,
        now: SystemTime,
        limit: i64,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let client = self.get_conn().await?;
        let sql = format!(
            "SELECT {SELECT_WATCH_COLS} \
             FROM qm.watches \
             WHERE state IN ('armed','cooling_down','failed_backoff') \
               AND next_check_at <= $1 \
               AND (expires_at IS NULL OR expires_at > $1) \
             ORDER BY next_check_at ASC \
             LIMIT $2"
        );
        let rows = client
            .query(&sql, &[&truncate_to_micros(now), &limit.clamp(1, 200)])
            .await
            .map_err(|source| StoreError::Query {
                context: "list due watches",
                source,
            })?;
        rows.iter()
            .map(scan_watch)
            .map(|r| r.map(|(w, _)| w))
            .collect()
    }

    /// Recovers any watches left in `evaluating` after a crash by returning them to `armed`.
    pub async fn recover_evaluating_watches(&self, now: SystemTime) -> Result<u64, StoreError> {
        let client = self.get_conn().await?;
        let n = client
            .execute(
                "UPDATE qm.watches \
                 SET state = 'armed', updated_at = $1 \
                 WHERE state = 'evaluating'",
                &[&truncate_to_micros(now)],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "recover evaluating watches",
                source,
            })?;
        Ok(n)
    }

    /// Atomically leases a watch for read-only evaluation (`-> evaluating`, `eval_fencing += 1`).
    /// When `force` is true, permits evaluating an armed/cooling_down/failed_backoff watch before `next_check_at`.
    pub async fn begin_watch_evaluation(
        &self,
        watch_id: &str,
        force: bool,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin begin_watch_evaluation tx",
                source,
            })?;

        let (_rec, mut agg) = get_watch_tx(&tx, watch_id, true).await?;
        if force && agg.state.is_schedulable_poll() && agg.next_check_at > now {
            agg.next_check_at = now;
        }
        let tr = transition_watch(&agg, WatchCommand::PollDue, now)?;
        let updated = update_watch_row_tx(&tx, &tr.watch, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit begin_watch_evaluation tx",
            source,
        })?;
        Ok(updated)
    }

    /// Commits a fenced watch evaluation result (`eval_fencing` must match),
    /// optionally recording a cryptographic `watch_probe` receipt in `qm.evidence_artifacts`,
    /// a `qm.watch_evaluations` row, updated watch state/cursor/trigger_count, and `qm.events`.
    pub async fn complete_watch_evaluation(
        &self,
        input: &CompleteWatchEvalInput,
    ) -> Result<CompleteWatchEvalResult, StoreError> {
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin complete_watch_evaluation tx",
                source,
            })?;

        let (_rec, agg) = get_watch_tx(&tx, &input.watch_id, true).await?;
        if agg.eval_fencing != input.eval_fencing {
            return Err(StoreError::Conflict(format!(
                "watch {} eval_fencing mismatch: expected {}, actual {}",
                agg.watch_id, input.eval_fencing, agg.eval_fencing
            )));
        }
        let tr = transition_watch(&agg, input.command.clone(), now)?;

        let artifact_id = match &input.receipt {
            Some(r) => {
                Some(insert_watch_probe_artifact_tx(&tx, agg.task_id.as_deref(), r, now).await?)
            }
            None => None,
        };

        let trigger_event_id = if let Some(ev_kind) = tr.event_kind {
            let (ev_id, _seq) = append_minted_event_tx(
                &tx,
                ev_kind,
                "watch",
                &agg.watch_id,
                &input.actor,
                &json!({
                    "watch_id": agg.watch_id,
                    "label": agg.label,
                    "probe_kind": agg.probe_kind.as_str(),
                    "state": tr.watch.state.as_str(),
                    "trigger_count": tr.watch.trigger_count,
                    "artifact_id": artifact_id,
                    "evidence": input.evidence_json,
                }),
                now,
            )
            .await?;
            Some(ev_id)
        } else {
            None
        };

        let updated = update_watch_row_tx(&tx, &tr.watch, now).await?;

        let outcome = tr.eval_outcome.unwrap_or(WatchEvalOutcome::NotMet);
        let ev_json_str =
            serde_json::to_string(&input.evidence_json).unwrap_or_else(|_| "{}".to_string());
        let eval_row = tx
            .query_one(
                "INSERT INTO qm.watch_evaluations ( \
                     watch_id, outcome, evidence_json, artifact_id, trigger_event_id, \
                     duration_ms, evaluated_at \
                 ) VALUES ($1, $2, $3::text::jsonb, $4, $5, $6, $7) \
                 RETURNING eval_id, watch_id, outcome, evidence_json::text, artifact_id, \
                           trigger_event_id, duration_ms, evaluated_at",
                &[
                    &agg.watch_id,
                    &outcome.as_str(),
                    &ev_json_str,
                    &artifact_id,
                    &trigger_event_id,
                    &input.duration_ms.max(0),
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.watch_evaluations",
                source,
            })?;
        let evaluation = scan_evaluation(&eval_row)?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit complete_watch_evaluation tx",
            source,
        })?;

        Ok(CompleteWatchEvalResult {
            watch: updated,
            evaluation,
            emit_trigger: tr.emit_trigger,
            trigger_event_id,
            alert_operator_failures: tr.alert_operator_failures,
        })
    }

    /// Wakes a `snoozed` watch whose `snoozed_until <= now`, re-checking whether
    /// its linked task (if any) was closed in the meantime.
    pub async fn wake_snoozed_watch(
        &self,
        watch_id: &str,
        next_check_override: Option<SystemTime>,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WakeSnoozedWatchResult, StoreError> {
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin wake_snoozed_watch tx",
                source,
            })?;

        let (_rec, agg) = get_watch_tx(&tx, watch_id, true).await?;
        let snoozed_payload = agg.cursor_json.get("_snoozed_payload").cloned();
        let linked_task_closed = if let Some(ref tid) = agg.task_id {
            tx.query_opt("SELECT status FROM qm.tasks WHERE id = $1", &[tid])
                .await
                .map_err(|source| StoreError::Query {
                    context: "check linked task status",
                    source,
                })?
                .is_some_and(|r| r.get::<_, String>(0) == "closed")
        } else {
            false
        };

        let tr = transition_watch(
            &agg,
            WatchCommand::WakeWindowOpened {
                linked_task_closed,
                next_check_override: next_check_override.map(truncate_to_micros),
            },
            now,
        )?;
        let trigger_event_id = if let Some(ev_kind) = tr.event_kind {
            let (ev_id, _) = append_minted_event_tx(
                &tx,
                ev_kind,
                "watch",
                &agg.watch_id,
                actor,
                &json!({
                    "watch_id": agg.watch_id,
                    "label": agg.label,
                    "state": tr.watch.state.as_str(),
                    "trigger_count": tr.watch.trigger_count,
                    "from_snoozed": true,
                }),
                now,
            )
            .await?;
            Some(ev_id)
        } else {
            None
        };

        let updated = update_watch_row_tx(&tx, &tr.watch, now).await?;
        if let Some(outcome) = tr.eval_outcome {
            let ev_str = serde_json::to_string(
                snoozed_payload
                    .as_ref()
                    .unwrap_or(&json!({ "from_snoozed": true })),
            )
            .unwrap_or_else(|_| "{}".to_string());
            let _ = tx
                .execute(
                    "INSERT INTO qm.watch_evaluations ( \
                         watch_id, outcome, evidence_json, artifact_id, trigger_event_id, \
                         duration_ms, evaluated_at \
                     ) VALUES ($1, $2, $3::text::jsonb, NULL, $4, 0, $5)",
                    &[
                        &agg.watch_id,
                        &outcome.as_str(),
                        &ev_str,
                        &trigger_event_id,
                        &now,
                    ],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "insert snoozed wake evaluation",
                    source,
                })?;
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit wake_snoozed_watch tx",
            source,
        })?;
        Ok(WakeSnoozedWatchResult {
            watch: updated,
            emit_trigger: tr.emit_trigger,
            trigger_event_id,
            snoozed_payload,
        })
    }

    /// Transitions a watch whose `expires_at <= now` to `Expired`.
    pub async fn expire_watch(
        &self,
        watch_id: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin expire_watch tx",
                source,
            })?;

        let (_rec, agg) = get_watch_tx(&tx, watch_id, true).await?;
        let tr = transition_watch(&agg, WatchCommand::TtlElapsed, now)?;
        let trigger_event_id = if let Some(ev_kind) = tr.event_kind {
            let (ev_id, _) = append_minted_event_tx(
                &tx,
                ev_kind,
                "watch",
                &agg.watch_id,
                actor,
                &json!({ "watch_id": agg.watch_id, "label": agg.label }),
                now,
            )
            .await?;
            Some(ev_id)
        } else {
            None
        };
        let updated = update_watch_row_tx(&tx, &tr.watch, now).await?;
        let _ = tx
            .execute(
                "INSERT INTO qm.watch_evaluations ( \
                     watch_id, outcome, evidence_json, artifact_id, trigger_event_id, \
                     duration_ms, evaluated_at \
                 ) VALUES ($1, 'expired', '{}'::jsonb, NULL, $2, 0, $3)",
                &[&agg.watch_id, &trigger_event_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert watch expired evaluation",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit expire_watch tx",
            source,
        })?;
        Ok(updated)
    }

    pub async fn pause_watch(
        &self,
        watch_id: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        self.apply_simple_watch_cmd(watch_id, WatchCommand::Pause, actor, now)
            .await
    }

    pub async fn resume_watch(
        &self,
        watch_id: &str,
        next_check_at: Option<SystemTime>,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        self.apply_simple_watch_cmd(
            watch_id,
            WatchCommand::Resume {
                next_check_at: next_check_at.map(truncate_to_micros),
            },
            actor,
            now,
        )
        .await
    }

    pub async fn cancel_watch(
        &self,
        watch_id: &str,
        reason: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        self.apply_simple_watch_cmd(
            watch_id,
            WatchCommand::Cancel {
                reason: reason.to_string(),
            },
            actor,
            now,
        )
        .await
    }

    /// Cancels all non-terminal watches linked to a closed task.
    pub async fn cancel_watches_for_task(
        &self,
        task_id: &str,
        reason: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<Vec<WatchRecord>, StoreError> {
        let tid = require_task_id(task_id, "task_id")?;
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin cancel_watches_for_task tx",
                source,
            })?;
        let sql = format!(
            "SELECT {SELECT_WATCH_COLS} FROM qm.watches \
             WHERE task_id = $1 AND state NOT IN ('triggered','expired','canceled') \
             FOR UPDATE"
        );
        let rows = tx
            .query(&sql, &[&tid])
            .await
            .map_err(|source| StoreError::Query {
                context: "select task watches to cancel",
                source,
            })?;
        let mut canceled = Vec::new();
        for row in rows {
            let (_rec, agg) = scan_watch(&row)?;
            let tr = transition_watch(
                &agg,
                WatchCommand::Cancel {
                    reason: reason.to_string(),
                },
                now,
            )?;
            if let Some(ev_kind) = tr.event_kind {
                let _ = append_minted_event_tx(
                    &tx,
                    ev_kind,
                    "watch",
                    &agg.watch_id,
                    actor,
                    &json!({ "watch_id": agg.watch_id, "task_id": tid, "reason": reason }),
                    now,
                )
                .await?;
            }
            canceled.push(update_watch_row_tx(&tx, &tr.watch, now).await?);
        }
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit cancel_watches_for_task tx",
            source,
        })?;
        Ok(canceled)
    }

    /// Counts automated wake inputs admitted for `root_correlation_id` within
    /// `WAKE_STORM_WINDOW_SECS` (10m) before `now`.
    pub async fn count_recent_wakes_for_root(
        &self,
        root_correlation_id: &str,
        now: SystemTime,
    ) -> Result<usize, StoreError> {
        let root = root_correlation_id.trim();
        if root.is_empty() {
            return Ok(0);
        }
        let cutoff = truncate_to_micros(
            now.checked_sub(Duration::from_secs(WAKE_STORM_WINDOW_SECS))
                .unwrap_or(SystemTime::UNIX_EPOCH),
        );
        let client = self.get_conn().await?;
        let row = client
            .query_one(
                "SELECT COUNT(*) FROM qm.desk_inputs \
                 WHERE source = 'automated' \
                   AND root_correlation_id = $1 \
                   AND admitted_at >= $2",
                &[&root, &cutoff],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "count recent automated wakes for root_correlation_id",
                source,
            })?;
        let count: i64 = row.get(0);
        Ok(count.max(0) as usize)
    }

    /// Records a wake-storm circuit breaker trip event and opens a single operator
    /// decision alert so the operator is informed without looping.
    pub async fn record_wake_storm_trip(
        &self,
        watch_id: &str,
        root_correlation_id: &str,
        reason: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<String, StoreError> {
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_wake_storm_trip tx",
                source,
            })?;
        let (event_id, _) = append_minted_event_tx(
            &tx,
            qm_core::EVENT_WATCH_WAKE_STORM_BLOCKED,
            "watch",
            watch_id,
            actor,
            &json!({
                "watch_id": watch_id,
                "root_correlation_id": root_correlation_id,
                "reason": reason,
            }),
            now,
        )
        .await?;

        // Open one operator decision alert if none is already open for this subject.
        let subject = format!("wake-storm:{watch_id}");
        let existing = tx
            .query_opt(
                "SELECT id FROM qm.decisions WHERE state = 'open' AND subject = $1 LIMIT 1",
                &[&subject],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check existing wake-storm decision",
                source,
            })?;
        if existing.is_none() {
            let dec_id = mint_protocol_id("dec")?;
            let question = format!(
                "Wake-storm circuit breaker tripped for watch {watch_id} (root={root_correlation_id}): {reason}. Review and acknowledge or cancel the watch."
            );
            tx.execute(
                "INSERT INTO qm.decisions ( \
                     id, kind, task_id, subject, class, state, question, opened_at \
                 ) VALUES ($1, 'critical', NULL, $2, 3, 'open', $3, $4)",
                &[&dec_id, &subject, &question, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert wake-storm operator decision",
                source,
            })?;
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_wake_storm_trip tx",
            source,
        })?;
        Ok(event_id)
    }

    async fn apply_simple_watch_cmd(
        &self,
        watch_id: &str,
        cmd: WatchCommand,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<WatchRecord, StoreError> {
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin watch command tx",
                source,
            })?;
        let (_rec, agg) = get_watch_tx(&tx, watch_id, true).await?;
        let tr = transition_watch(&agg, cmd, now)?;
        if let Some(ev_kind) = tr.event_kind {
            let _ = append_minted_event_tx(
                &tx,
                ev_kind,
                "watch",
                &agg.watch_id,
                actor,
                &json!({
                    "watch_id": agg.watch_id,
                    "state": tr.watch.state.as_str(),
                }),
                now,
            )
            .await?;
        }
        let updated = update_watch_row_tx(&tx, &tr.watch, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit watch command tx",
            source,
        })?;
        Ok(updated)
    }
}
