//! Postgres persistence for Sprint 2 draft-before-send actions (`qm.draft_actions`),
//! write-ahead idempotency keys (`qm.idempotency_keys`), cryptographic
//! `external_delivery` receipts (`qm.evidence_artifacts`), W3C WebAuthn passkey
//! credentials (`qm.webauthn_credentials`), and operator sessions
//! (`qm.desk_auth_sessions`).

use std::time::{Duration, SystemTime};

use qm_core::{
    compute_evidence_receipt_sha256, create_draft_aggregate, format_system_time_rfc3339,
    hash_session_token, is_valid_turn_id, require_draft_id, require_task_id, sha256_hex,
    transition_draft, truncate_snippet, truncate_to_micros, CreateDraftCommand, DomainError,
    DraftAction, DraftAggregate, DraftCommand, DraftConnector, DraftState, EvidenceArtifact,
    EvidenceArtifactKind, PasskeyPolicyConfig, PolicyClass, SessionRole, DRAFT_SEND_IDEM_FAMILY,
    ENVELOPE_VERSION, EVENT_EXTERNAL_DELIVERY, MAX_ARTIFACT_SNIPPET_BYTES,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_with_id_tx, WriteStore};

pub(crate) const SELECT_DRAFT_COLS: &str = "\
    draft_id, connector, action_kind, risk_class, state, revision, target_summary, \
    payload_json::text, payload_sha256, rationale, source_turn_id, task_id, \
    approved_by, approved_via, approved_digest, approved_at, webauthn_challenge_id, \
    send_fencing, attempt_started_at, delivery_artifact_id, error_detail, \
    expires_at, created_at, updated_at";

/// Filter parameters for listing draft actions.
#[derive(Debug, Clone, Default)]
pub struct DraftListFilter {
    pub state: Option<DraftState>,
    pub connector: Option<DraftConnector>,
    pub include_terminal: bool,
    pub limit: i64,
}

/// Input for persisting a new `PendingReview` draft action.
#[derive(Debug, Clone)]
pub struct CreateDraftInput {
    pub connector: DraftConnector,
    pub action_kind: String,
    pub risk_class: PolicyClass,
    pub target_summary: String,
    pub payload_json: Value,
    pub rationale: String,
    pub source_turn_id: Option<String>,
    pub task_id: Option<String>,
    pub actor: String,
    pub expires_at: Option<SystemTime>,
    pub now: Option<SystemTime>,
}

/// Input for editing a `PendingReview` draft (bumps revision + recomputes `payload_sha256`).
#[derive(Debug, Clone)]
pub struct EditDraftInput {
    pub draft_id: String,
    pub expected_revision: i32,
    pub target_summary: Option<String>,
    pub payload_json: Option<Value>,
    pub rationale: Option<String>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input for approving a `PendingReview` draft (operator only, digest + revision bound).
#[derive(Debug, Clone)]
pub struct ApproveDraftInput {
    pub draft_id: String,
    pub expected_revision: i32,
    pub expected_digest: String,
    pub actor: String,
    pub actor_role: SessionRole,
    pub via: String,
    pub webauthn_challenge_id: Option<String>,
    pub webauthn_verified: bool,
    pub passkey_policy: PasskeyPolicyConfig,
    pub now: Option<SystemTime>,
}

/// Result returned by [`WriteStore::begin_draft_execute`].
#[derive(Debug, Clone)]
pub struct BeginDraftExecuteResult {
    pub draft: DraftAction,
    pub idempotency_key: String,
    pub send_fencing: i64,
}

/// Metadata recorded into `qm.evidence_artifacts` (`kind = 'external_delivery'`).
#[derive(Debug, Clone)]
pub struct ExternalDeliveryReceiptInput {
    pub external_id: String,
    pub external_url: Option<String>,
    pub summary: String,
    pub response_json: Value,
    pub actor: String,
    pub duration_ms: i64,
    pub now: Option<SystemTime>,
}

/// Persisted WebAuthn credential row (`qm.webauthn_credentials`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct WebAuthnCredentialRecord {
    pub credential_id: String,
    pub label: String,
    pub passkey_json: Value,
    pub created_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_used_at: Option<String>,
}

/// Persisted operator WebAuthn login session row (`qm.desk_auth_sessions`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct DeskAuthSessionRecord {
    pub credential_id: String,
    pub device_name: String,
    pub login_name: String,
    pub created_at: String,
    pub expires_at: String,
}

pub(crate) fn scan_draft_row(row: &Row) -> Result<(DraftAction, DraftAggregate), StoreError> {
    let connector_raw: String = row.get(1);
    let risk_raw: i32 = row.get(3);
    let state_raw: String = row.get(4);
    let payload_text: String = row.get(7);
    let payload_json: Value = serde_json::from_str(&payload_text)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let approved_at: Option<SystemTime> = row.get(15);
    let attempt_started_at: Option<SystemTime> = row.get(18);
    let expires_at: SystemTime = row.get(21);
    let created_at: SystemTime = row.get(22);
    let updated_at: SystemTime = row.get(23);

    let connector = DraftConnector::parse(&connector_raw)?;
    let risk_class = PolicyClass::from_i32(risk_raw)?;
    let state = DraftState::parse(&state_raw)?;

    let action = DraftAction {
        draft_id: row.get(0),
        connector,
        action_kind: row.get(2),
        risk_class,
        state,
        revision: row.get(5),
        target_summary: row.get(6),
        payload_json: payload_json.clone(),
        payload_sha256: row.get(8),
        rationale: row.get(9),
        source_turn_id: row.get(10),
        task_id: row.get(11),
        approved_by: row.get(12),
        approved_via: row.get(13),
        approved_digest: row.get(14),
        approved_at: approved_at.map(format_system_time_rfc3339),
        webauthn_challenge_id: row.get(16),
        send_fencing: row.get(17),
        attempt_started_at: attempt_started_at.map(format_system_time_rfc3339),
        delivery_artifact_id: row.get(19),
        error_detail: row.get(20),
        expires_at: format_system_time_rfc3339(expires_at),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    };

    let agg = DraftAggregate {
        draft_id: action.draft_id.clone(),
        connector,
        action_kind: action.action_kind.clone(),
        risk_class,
        state,
        revision: action.revision,
        target_summary: action.target_summary.clone(),
        payload_json,
        payload_sha256: action.payload_sha256.clone(),
        rationale: action.rationale.clone(),
        approved_by: action.approved_by.clone(),
        approved_via: action.approved_via.clone(),
        approved_digest: action.approved_digest.clone(),
        approved_at,
        webauthn_challenge_id: action.webauthn_challenge_id.clone(),
        send_fencing: action.send_fencing,
        attempt_started_at,
        delivery_artifact_id: action.delivery_artifact_id.clone(),
        error_detail: action.error_detail.clone(),
        expires_at,
    };

    Ok((action, agg))
}

fn scan_webauthn_credential(row: &Row) -> Result<WebAuthnCredentialRecord, StoreError> {
    let passkey_text: String = row.get(2);
    let passkey_json: Value = serde_json::from_str(&passkey_text)
        .map_err(|e| StoreError::Domain(DomainError::InvalidInput(e.to_string())))?;
    let created_at: SystemTime = row.get(3);
    let last_used_at: Option<SystemTime> = row.get(4);
    Ok(WebAuthnCredentialRecord {
        credential_id: row.get(0),
        label: row.get(1),
        passkey_json,
        created_at: format_system_time_rfc3339(created_at),
        last_used_at: last_used_at.map(format_system_time_rfc3339),
    })
}

async fn list_drafts_tx(
    tx: &Transaction<'_>,
    filter: &DraftListFilter,
) -> Result<Vec<DraftAction>, StoreError> {
    let limit = if filter.limit <= 0 {
        100
    } else {
        filter.limit.clamp(1, 500)
    };
    let state_param = filter.state.map(|s| s.as_str().to_string());
    let conn_param = filter.connector.map(|c| c.as_str().to_string());
    let include_terminal = filter.include_terminal || filter.state.is_some();

    let sql = format!(
        "SELECT {SELECT_DRAFT_COLS} \
         FROM qm.draft_actions \
         WHERE ($1::text IS NULL OR state = $1) \
           AND ($2::text IS NULL OR connector = $2) \
           AND ($3::boolean OR state IN ('pending_review','approved','sending','send_uncertain')) \
         ORDER BY \
           CASE WHEN state IN ('pending_review','send_uncertain') THEN 0 ELSE 1 END ASC, \
           risk_class DESC, \
           created_at ASC \
         LIMIT $4"
    );

    let rows = tx
        .query(
            &sql,
            &[&state_param, &conn_param, &include_terminal, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list qm.draft_actions",
            source,
        })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in &rows {
        let (action, _) = scan_draft_row(row)?;
        out.push(action);
    }
    Ok(out)
}

async fn load_draft_for_update_tx(
    tx: &Transaction<'_>,
    draft_id: &str,
) -> Result<(DraftAction, DraftAggregate), StoreError> {
    let sql =
        format!("SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions WHERE draft_id = $1 FOR UPDATE");
    let row = tx
        .query_opt(&sql, &[&draft_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "lock qm.draft_actions row",
            source,
        })?
        .ok_or_else(|| StoreError::NotFound(format!("draft {draft_id}")))?;
    scan_draft_row(&row)
}

async fn load_draft_readonly_tx(
    tx: &Transaction<'_>,
    draft_id: &str,
) -> Result<DraftAction, StoreError> {
    let sql = format!("SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions WHERE draft_id = $1");
    let row = tx
        .query_opt(&sql, &[&draft_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.draft_actions row",
            source,
        })?
        .ok_or_else(|| StoreError::NotFound(format!("draft {draft_id}")))?;
    let (action, _) = scan_draft_row(&row)?;
    Ok(action)
}

async fn persist_draft_aggregate_tx(
    tx: &Transaction<'_>,
    agg: &DraftAggregate,
    now: SystemTime,
) -> Result<DraftAction, StoreError> {
    let payload_text = serde_json::to_string(&agg.payload_json).unwrap_or_else(|_| "{}".into());
    let state_str = agg.state.as_str();
    let sql = format!(
        "UPDATE qm.draft_actions \
         SET state = $2, \
             revision = $3, \
             target_summary = $4, \
             payload_json = $5::text::jsonb, \
             payload_sha256 = $6, \
             rationale = $7, \
             approved_by = $8, \
             approved_via = $9, \
             approved_digest = $10, \
             approved_at = $11, \
             webauthn_challenge_id = $12, \
             send_fencing = $13, \
             attempt_started_at = $14, \
             delivery_artifact_id = $15, \
             error_detail = $16, \
             updated_at = $17 \
         WHERE draft_id = $1 \
         RETURNING {SELECT_DRAFT_COLS}"
    );
    let row = tx
        .query_one(
            &sql,
            &[
                &agg.draft_id,
                &state_str,
                &agg.revision,
                &agg.target_summary,
                &payload_text,
                &agg.payload_sha256,
                &agg.rationale,
                &agg.approved_by,
                &agg.approved_via,
                &agg.approved_digest,
                &agg.approved_at,
                &agg.webauthn_challenge_id,
                &agg.send_fencing,
                &agg.attempt_started_at,
                &agg.delivery_artifact_id,
                &agg.error_detail,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update qm.draft_actions row",
            source,
        })?;
    let (action, _) = scan_draft_row(&row)?;
    Ok(action)
}

#[allow(clippy::too_many_arguments)]
async fn insert_external_delivery_artifact_tx(
    tx: &Transaction<'_>,
    artifact_id: &str,
    event_id: &str,
    draft: &DraftAction,
    receipt: &ExternalDeliveryReceiptInput,
    now: SystemTime,
) -> Result<EvidenceArtifact, StoreError> {
    let command = format!("{}:{}", draft.connector.as_str(), draft.action_kind);
    let argv = vec![
        draft.connector.as_str().to_string(),
        draft.action_kind.clone(),
        draft.draft_id.clone(),
        format!("r{}", draft.revision),
    ];
    let receipt_body = json!({
        "draft_id": draft.draft_id,
        "revision": draft.revision,
        "payload_sha256": draft.payload_sha256,
        "connector": draft.connector.as_str(),
        "action_kind": draft.action_kind,
        "target_summary": draft.target_summary,
        "external_id": receipt.external_id,
        "external_url": receipt.external_url,
        "summary": receipt.summary,
        "response": receipt.response_json,
    });
    let stdout_bytes = serde_json::to_vec(&receipt_body).unwrap_or_default();
    let stdout_sha256 = sha256_hex(&stdout_bytes);
    let stderr_sha256 = sha256_hex(b"");
    let task_id_str = draft.task_id.as_deref().unwrap_or("");
    let receipt_sha256 = compute_evidence_receipt_sha256(
        artifact_id,
        task_id_str,
        EvidenceArtifactKind::ExternalDelivery,
        "",
        &command,
        &argv,
        0,
        true,
        &stdout_sha256,
        &stderr_sha256,
    )?;

    let snippet = truncate_snippet(
        &serde_json::to_string(&receipt_body).unwrap_or_else(|_| receipt.summary.clone()),
        MAX_ARTIFACT_SNIPPET_BYTES,
    );
    let duration_ms = receipt.duration_ms.max(0);
    let actor = receipt.actor.trim();
    let gate_name = format!("draft:{}", draft.draft_id);
    let argv_text = serde_json::to_string(&argv).unwrap_or_else(|_| "[]".to_string());
    let kind_str = EvidenceArtifactKind::ExternalDelivery.as_str();

    let ev_payload = json!({
        "artifact_id": artifact_id,
        "draft_id": draft.draft_id,
        "revision": draft.revision,
        "connector": draft.connector.as_str(),
        "action_kind": draft.action_kind,
        "external_id": receipt.external_id,
        "external_url": receipt.external_url,
        "receipt_sha256": receipt_sha256,
    });
    let _ = append_event_with_id_tx(
        tx,
        event_id,
        EVENT_EXTERNAL_DELIVERY,
        "draft",
        &draft.draft_id,
        actor,
        &ev_payload,
        now,
    )
    .await?;

    tx.execute(
        "INSERT INTO qm.evidence_artifacts ( \
             artifact_id, task_id, kind, gate_name, head_sha, command, \
             argv_json, exit_code, passed, stdout_sha256, stderr_sha256, \
             output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
             event_id, recorded_at \
         ) VALUES ( \
             $1, $2, $3, $4, '', $5, \
             $6::text::jsonb, 0, TRUE, $7, $8, \
             $9, $10, $11, NULL, '', $12, \
             $13, $14 \
         )",
        &[
            &artifact_id,
            &draft.task_id,
            &kind_str,
            &gate_name,
            &command,
            &argv_text,
            &stdout_sha256,
            &stderr_sha256,
            &snippet,
            &duration_ms,
            &actor,
            &receipt_sha256,
            &event_id,
            &now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert external_delivery evidence artifact",
        source,
    })?;

    Ok(EvidenceArtifact {
        artifact_id: artifact_id.to_string(),
        task_id: task_id_str.to_string(),
        kind: EvidenceArtifactKind::ExternalDelivery,
        gate_name,
        head_sha: String::new(),
        command,
        argv,
        exit_code: 0,
        passed: true,
        stdout_sha256,
        stderr_sha256,
        output_snippet: snippet,
        duration_ms,
        actor: actor.to_string(),
        review_round: None,
        cwd: String::new(),
        receipt_sha256,
        event_id: event_id.to_string(),
        recorded_at: format_system_time_rfc3339(now),
    })
}

async fn list_webauthn_credentials_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<WebAuthnCredentialRecord>, StoreError> {
    let rows = tx
        .query(
            "SELECT credential_id, label, passkey_json::text, created_at, last_used_at \
             FROM qm.webauthn_credentials \
             ORDER BY created_at ASC, credential_id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "list qm.webauthn_credentials",
            source,
        })?;
    rows.iter().map(scan_webauthn_credential).collect()
}

async fn lookup_desk_auth_session_tx(
    tx: &Transaction<'_>,
    raw_token: &str,
    now: SystemTime,
) -> Result<Option<DeskAuthSessionRecord>, StoreError> {
    let trimmed = raw_token.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    let token_hash = hash_session_token(trimmed);
    let row = tx
        .query_opt(
            "SELECT credential_id, device_name, login_name, created_at, expires_at \
             FROM qm.desk_auth_sessions \
             WHERE session_token_hash = $1 AND revoked_at IS NULL AND expires_at > $2",
            &[&token_hash, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "lookup qm.desk_auth_sessions",
            source,
        })?;
    Ok(row.map(|r| {
        let created_at: SystemTime = r.get(3);
        let expires_at: SystemTime = r.get(4);
        DeskAuthSessionRecord {
            credential_id: r.get(0),
            device_name: r.get(1),
            login_name: r.get(2),
            created_at: format_system_time_rfc3339(created_at),
            expires_at: format_system_time_rfc3339(expires_at),
        }
    }))
}

impl Store {
    pub async fn list_drafts(
        &self,
        filter: &DraftListFilter,
    ) -> Result<Vec<DraftAction>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_drafts transaction",
                source,
            })?;
        let items = list_drafts_tx(&tx, filter).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_drafts transaction",
            source,
        })?;
        Ok(items)
    }

    pub async fn get_draft(&self, draft_id: &str) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_draft transaction",
                source,
            })?;
        let draft = load_draft_readonly_tx(&tx, &draft_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_draft transaction",
            source,
        })?;
        Ok(draft)
    }

    pub async fn list_webauthn_credentials(
        &self,
    ) -> Result<Vec<WebAuthnCredentialRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_webauthn_credentials transaction",
                source,
            })?;
        let creds = list_webauthn_credentials_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_webauthn_credentials transaction",
            source,
        })?;
        Ok(creds)
    }

    pub async fn lookup_desk_auth_session(
        &self,
        raw_token: &str,
    ) -> Result<Option<DeskAuthSessionRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin lookup_desk_auth_session transaction",
                source,
            })?;
        let sess = lookup_desk_auth_session_tx(&tx, raw_token, SystemTime::now()).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit lookup_desk_auth_session transaction",
            source,
        })?;
        Ok(sess)
    }
}

impl WriteStore {
    pub async fn list_drafts(
        &self,
        filter: &DraftListFilter,
    ) -> Result<Vec<DraftAction>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_drafts transaction",
                source,
            })?;
        let items = list_drafts_tx(&tx, filter).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_drafts transaction",
            source,
        })?;
        Ok(items)
    }

    pub async fn get_draft(&self, draft_id: &str) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_draft transaction",
                source,
            })?;
        let draft = load_draft_readonly_tx(&tx, &draft_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_draft transaction",
            source,
        })?;
        Ok(draft)
    }

    pub async fn create_draft(&self, input: &CreateDraftInput) -> Result<DraftAction, StoreError> {
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let draft_id = self.next_protocol_id("drf")?;
        if let Some(tid) = input.source_turn_id.as_deref() {
            if !is_valid_turn_id(tid) {
                return Err(
                    DomainError::InvalidInput(format!("invalid source_turn_id {tid:?}")).into(),
                );
            }
        }
        let task_id = match input.task_id.as_deref().map(str::trim) {
            Some(tid) if !tid.is_empty() => Some(require_task_id(tid, "task_id")?),
            _ => None,
        };

        let tr = create_draft_aggregate(
            CreateDraftCommand {
                draft_id: draft_id.clone(),
                connector: input.connector,
                action_kind: input.action_kind.clone(),
                risk_class: input.risk_class,
                target_summary: input.target_summary.clone(),
                payload_json: input.payload_json.clone(),
                rationale: input.rationale.clone(),
                expires_at: input.expires_at,
            },
            now,
        )?;

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_draft transaction",
                source,
            })?;

        let payload_text =
            serde_json::to_string(&tr.draft.payload_json).unwrap_or_else(|_| "{}".to_string());
        let conn_str = tr.draft.connector.as_str();
        let state_str = tr.draft.state.as_str();
        let risk_i32 = tr.draft.risk_class.as_i32();

        let sql = format!(
            "INSERT INTO qm.draft_actions ( \
                 draft_id, connector, action_kind, risk_class, state, revision, \
                 target_summary, payload_json, payload_sha256, rationale, \
                 source_turn_id, task_id, expires_at, created_at, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, \
                 $7, $8::text::jsonb, $9, $10, \
                 $11, $12, $13, $14, $14 \
             ) RETURNING {SELECT_DRAFT_COLS}"
        );
        let row = tx
            .query_one(
                &sql,
                &[
                    &tr.draft.draft_id,
                    &conn_str,
                    &tr.draft.action_kind,
                    &risk_i32,
                    &state_str,
                    &tr.draft.revision,
                    &tr.draft.target_summary,
                    &payload_text,
                    &tr.draft.payload_sha256,
                    &tr.draft.rationale,
                    &input.source_turn_id,
                    &task_id,
                    &tr.draft.expires_at,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.draft_actions row",
                source,
            })?;
        let (action, _) = scan_draft_row(&row)?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &action.draft_id,
            input.actor.trim(),
            &json!({
                "draft_id": action.draft_id,
                "connector": action.connector.as_str(),
                "action_kind": action.action_kind,
                "risk_class": action.risk_class.as_u8(),
                "revision": action.revision,
                "payload_sha256": action.payload_sha256,
                "target_summary": action.target_summary,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_draft transaction",
            source,
        })?;
        Ok(action)
    }

    pub async fn edit_draft(&self, input: &EditDraftInput) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(&input.draft_id)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin edit_draft transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::Edit {
                expected_revision: input.expected_revision,
                target_summary: input.target_summary.clone(),
                payload_json: input.payload_json.clone(),
                rationale: input.rationale.clone(),
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            input.actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "revision": updated.revision,
                "payload_sha256": updated.payload_sha256,
                "target_summary": updated.target_summary,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit edit_draft transaction",
            source,
        })?;
        Ok(updated)
    }

    pub async fn approve_draft(
        &self,
        input: &ApproveDraftInput,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(&input.draft_id)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin approve_draft transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::Approve {
                expected_revision: input.expected_revision,
                expected_digest: input.expected_digest.clone(),
                actor: input.actor.clone(),
                actor_role: input.actor_role,
                via: input.via.clone(),
                webauthn_challenge_id: input.webauthn_challenge_id.clone(),
                webauthn_verified: input.webauthn_verified,
                passkey_policy: input.passkey_policy,
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            input.actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "revision": updated.revision,
                "approved_digest": updated.approved_digest,
                "approved_via": updated.approved_via,
                "webauthn_challenge_id": updated.webauthn_challenge_id,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit approve_draft transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Transitions `Approved -> Sending`, increments `send_fencing`, and writes
    /// the write-ahead idempotency key `("draft_send", "<id>:r<rev>")` BEFORE
    /// any external network call is issued.
    pub async fn begin_draft_execute(
        &self,
        draft_id: &str,
        lease_id: &str,
        actor: &str,
    ) -> Result<BeginDraftExecuteResult, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin begin_draft_execute transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::BeginExecute {
                lease_id: lease_id.to_string(),
            },
            now,
        )?;
        let idem_key = tr.idempotency_key.clone().ok_or_else(|| {
            StoreError::InvalidTransition("BeginExecute did not produce idempotency key".into())
        })?;

        // Write-ahead idempotency key BEFORE any network call. If this revision
        // was already attempted, refuse immediately to prevent blind double-send.
        let existing_idem = tx
            .query_opt(
                "SELECT request_digest FROM qm.idempotency_keys \
                 WHERE family = $1 AND client_key = $2",
                &[&DRAFT_SEND_IDEM_FAMILY, &idem_key],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check write-ahead draft_send idempotency key",
                source,
            })?;
        if existing_idem.is_some() {
            tx.rollback().await.ok();
            return Err(StoreError::KeyConflict {
                family: DRAFT_SEND_IDEM_FAMILY.to_string(),
                key: idem_key,
            });
        }

        let initial_result = serde_json::to_string(&json!({
            "state": "sending",
            "draft_id": draft_id,
            "revision": tr.draft.revision,
            "send_fencing": tr.draft.send_fencing,
            "lease_id": lease_id,
        }))
        .unwrap_or_else(|_| "{}".to_string());

        tx.execute(
            "INSERT INTO qm.idempotency_keys ( \
                 family, client_key, schema_v, request_digest, object_id, result_json, created_at \
             ) VALUES ($1, $2, $3, $4, $5, $6::text::jsonb, $7)",
            &[
                &DRAFT_SEND_IDEM_FAMILY,
                &idem_key,
                &ENVELOPE_VERSION,
                &tr.draft.payload_sha256,
                &draft_id,
                &initial_result,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert write-ahead draft_send idempotency key",
            source,
        })?;

        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;
        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "revision": updated.revision,
                "send_fencing": updated.send_fencing,
                "idempotency_key": idem_key,
                "lease_id": lease_id,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit begin_draft_execute transaction",
            source,
        })?;

        Ok(BeginDraftExecuteResult {
            send_fencing: updated.send_fencing,
            draft: updated,
            idempotency_key: idem_key,
        })
    }

    /// Atomically records an `external_delivery` receipt in `qm.evidence_artifacts`
    /// and transitions `Sending -> Sent`.
    pub async fn complete_draft_sent(
        &self,
        draft_id: &str,
        expected_fencing: i64,
        receipt: &ExternalDeliveryReceiptInput,
    ) -> Result<(DraftAction, EvidenceArtifact), StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(receipt.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin complete_draft_sent transaction",
                source,
            })?;

        let (action, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let artifact_id = self.next_protocol_id("art")?;
        let tr = transition_draft(
            &agg,
            DraftCommand::ExecuteSucceeded {
                expected_fencing,
                delivery_artifact_id: artifact_id.clone(),
            },
            now,
        )?;

        let art_event_id = self.next_protocol_id("evt")?;
        let artifact = insert_external_delivery_artifact_tx(
            &tx,
            &artifact_id,
            &art_event_id,
            &action,
            receipt,
            now,
        )
        .await?;

        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;
        let idem_key = qm_core::draft_send_idempotency_key(&updated.draft_id, updated.revision);
        let final_result = serde_json::to_string(&json!({
            "state": "sent",
            "draft_id": updated.draft_id,
            "revision": updated.revision,
            "delivery_artifact_id": artifact.artifact_id,
            "receipt_sha256": artifact.receipt_sha256,
            "external_id": receipt.external_id,
        }))
        .unwrap_or_else(|_| "{}".to_string());
        tx.execute(
            "UPDATE qm.idempotency_keys SET result_json = $3::text::jsonb \
             WHERE family = $1 AND client_key = $2",
            &[&DRAFT_SEND_IDEM_FAMILY, &idem_key, &final_result],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update draft_send idempotency key result",
            source,
        })?;

        let sent_event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &sent_event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            receipt.actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "revision": updated.revision,
                "delivery_artifact_id": artifact.artifact_id,
                "receipt_sha256": artifact.receipt_sha256,
                "external_id": receipt.external_id,
                "external_url": receipt.external_url,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit complete_draft_sent transaction",
            source,
        })?;

        Ok((updated, artifact))
    }

    pub async fn fail_draft_definite(
        &self,
        draft_id: &str,
        expected_fencing: i64,
        error_detail: &str,
        back_to_pending: bool,
        actor: &str,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin fail_draft_definite transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::ExecuteDefiniteFailure {
                expected_fencing,
                error_detail: error_detail.to_string(),
                back_to_pending,
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "state": updated.state.as_str(),
                "revision": updated.revision,
                "error_detail": updated.error_detail,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit fail_draft_definite transaction",
            source,
        })?;
        Ok(updated)
    }

    pub async fn mark_draft_send_uncertain(
        &self,
        draft_id: &str,
        expected_fencing: Option<i64>,
        error_detail: &str,
        actor: &str,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_draft_send_uncertain transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::ExecuteAmbiguousFailure {
                expected_fencing,
                error_detail: error_detail.to_string(),
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "revision": updated.revision,
                "send_fencing": updated.send_fencing,
                "error_detail": updated.error_detail,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_draft_send_uncertain transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Startup crash recovery: transitions every draft left in `sending` to
    /// `send_uncertain`. NEVER auto-retries!
    pub async fn mark_in_flight_drafts_uncertain(
        &self,
        reason: &str,
        actor: &str,
    ) -> Result<Vec<DraftAction>, StoreError> {
        let now = truncate_to_micros(self.now());
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_in_flight_drafts_uncertain transaction",
                source,
            })?;

        let sql = format!(
            "SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions \
             WHERE state = 'sending' \
             ORDER BY created_at ASC FOR UPDATE"
        );
        let rows = tx
            .query(&sql, &[])
            .await
            .map_err(|source| StoreError::Query {
                context: "select in-flight sending drafts",
                source,
            })?;

        let mut recovered = Vec::with_capacity(rows.len());
        for row in &rows {
            let (_, agg) = scan_draft_row(row)?;
            let tr = transition_draft(
                &agg,
                DraftCommand::ExecuteAmbiguousFailure {
                    expected_fencing: None,
                    error_detail: reason.to_string(),
                },
                now,
            )?;
            let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;
            let event_id = self.next_protocol_id("evt")?;
            let _ = append_event_with_id_tx(
                &tx,
                &event_id,
                tr.event_kind,
                "draft",
                &updated.draft_id,
                actor.trim(),
                &json!({
                    "draft_id": updated.draft_id,
                    "revision": updated.revision,
                    "reason": reason,
                    "startup_recovery": true,
                }),
                now,
            )
            .await?;
            recovered.push(updated);
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_in_flight_drafts_uncertain transaction",
            source,
        })?;
        Ok(recovered)
    }

    pub async fn reconcile_draft_confirmed_sent(
        &self,
        draft_id: &str,
        actor: &str,
        note: &str,
        receipt: &ExternalDeliveryReceiptInput,
    ) -> Result<(DraftAction, EvidenceArtifact), StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(receipt.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin reconcile_draft_confirmed_sent transaction",
                source,
            })?;

        let (action, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let artifact_id = self.next_protocol_id("art")?;
        let tr = transition_draft(
            &agg,
            DraftCommand::ReconcileConfirmedSent {
                delivery_artifact_id: artifact_id.clone(),
                actor: actor.to_string(),
                note: note.to_string(),
            },
            now,
        )?;

        let art_event_id = self.next_protocol_id("evt")?;
        let artifact = insert_external_delivery_artifact_tx(
            &tx,
            &artifact_id,
            &art_event_id,
            &action,
            receipt,
            now,
        )
        .await?;

        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;
        let rec_event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &rec_event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "outcome": "confirmed_sent",
                "delivery_artifact_id": artifact.artifact_id,
                "note": note,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit reconcile_draft_confirmed_sent transaction",
            source,
        })?;
        Ok((updated, artifact))
    }

    pub async fn reconcile_draft_confirmed_not_sent(
        &self,
        draft_id: &str,
        actor: &str,
        note: &str,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin reconcile_draft_confirmed_not_sent transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::ReconcileConfirmedNotSent {
                actor: actor.to_string(),
                note: note.to_string(),
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let rec_event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &rec_event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "outcome": "confirmed_not_sent",
                "new_revision": updated.revision,
                "note": note,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit reconcile_draft_confirmed_not_sent transaction",
            source,
        })?;
        Ok(updated)
    }

    pub async fn reject_draft(
        &self,
        draft_id: &str,
        actor: &str,
        reason: &str,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin reject_draft transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::Reject {
                actor: actor.to_string(),
                reason: reason.to_string(),
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "reason": updated.error_detail,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit reject_draft transaction",
            source,
        })?;
        Ok(updated)
    }

    pub async fn cancel_draft(
        &self,
        draft_id: &str,
        actor: &str,
        reason: &str,
    ) -> Result<DraftAction, StoreError> {
        let draft_id = require_draft_id(draft_id)?;
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin cancel_draft transaction",
                source,
            })?;

        let (_, agg) = load_draft_for_update_tx(&tx, &draft_id).await?;
        let tr = transition_draft(
            &agg,
            DraftCommand::Cancel {
                actor: actor.to_string(),
                reason: reason.to_string(),
            },
            now,
        )?;
        let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;

        let event_id = self.next_protocol_id("evt")?;
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            tr.event_kind,
            "draft",
            &updated.draft_id,
            actor.trim(),
            &json!({
                "draft_id": updated.draft_id,
                "reason": updated.error_detail,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit cancel_draft transaction",
            source,
        })?;
        Ok(updated)
    }

    pub async fn expire_due_drafts(&self, actor: &str) -> Result<Vec<DraftAction>, StoreError> {
        let now = truncate_to_micros(self.now());
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin expire_due_drafts transaction",
                source,
            })?;

        let sql = format!(
            "SELECT {SELECT_DRAFT_COLS} FROM qm.draft_actions \
             WHERE state = 'pending_review' AND expires_at <= $1 \
             ORDER BY expires_at ASC FOR UPDATE"
        );
        let rows = tx
            .query(&sql, &[&now])
            .await
            .map_err(|source| StoreError::Query {
                context: "select due expired drafts",
                source,
            })?;

        let mut expired = Vec::with_capacity(rows.len());
        for row in &rows {
            let (_, agg) = scan_draft_row(row)?;
            let tr = transition_draft(&agg, DraftCommand::Expire, now)?;
            let updated = persist_draft_aggregate_tx(&tx, &tr.draft, now).await?;
            let event_id = self.next_protocol_id("evt")?;
            let _ = append_event_with_id_tx(
                &tx,
                &event_id,
                tr.event_kind,
                "draft",
                &updated.draft_id,
                actor.trim(),
                &json!({ "draft_id": updated.draft_id }),
                now,
            )
            .await?;
            expired.push(updated);
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit expire_due_drafts transaction",
            source,
        })?;
        Ok(expired)
    }

    // -----------------------------------------------------------------------
    // WebAuthn passkey credentials & operator sessions
    // -----------------------------------------------------------------------

    pub async fn list_webauthn_credentials(
        &self,
    ) -> Result<Vec<WebAuthnCredentialRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_webauthn_credentials transaction",
                source,
            })?;
        let creds = list_webauthn_credentials_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_webauthn_credentials transaction",
            source,
        })?;
        Ok(creds)
    }

    pub async fn save_webauthn_credential(
        &self,
        credential_id: &str,
        label: &str,
        passkey_json: &Value,
    ) -> Result<WebAuthnCredentialRecord, StoreError> {
        let cred_id = credential_id.trim();
        if cred_id.is_empty() {
            return Err(DomainError::InvalidInput("credential_id is required".into()).into());
        }
        let label = label.trim();
        if label.is_empty() || label.len() > 256 {
            return Err(DomainError::InvalidInput("label must be 1..=256 bytes".into()).into());
        }
        let now = truncate_to_micros(self.now());
        let json_text = serde_json::to_string(passkey_json).unwrap_or_else(|_| "{}".to_string());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin save_webauthn_credential transaction",
                source,
            })?;

        let row = tx
            .query_one(
                "INSERT INTO qm.webauthn_credentials (credential_id, label, passkey_json, created_at) \
                 VALUES ($1, $2, $3::text::jsonb, $4) \
                 ON CONFLICT (credential_id) DO UPDATE \
                   SET label = EXCLUDED.label, passkey_json = EXCLUDED.passkey_json \
                 RETURNING credential_id, label, passkey_json::text, created_at, last_used_at",
                &[&cred_id, &label, &json_text, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "upsert qm.webauthn_credentials",
                source,
            })?;
        let rec = scan_webauthn_credential(&row)?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit save_webauthn_credential transaction",
            source,
        })?;
        Ok(rec)
    }

    pub async fn touch_webauthn_credential_used(
        &self,
        credential_id: &str,
        updated_passkey_json: Option<&Value>,
    ) -> Result<(), StoreError> {
        let now = truncate_to_micros(self.now());
        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin touch_webauthn_credential_used transaction",
                source,
            })?;

        if let Some(val) = updated_passkey_json {
            let text = serde_json::to_string(val).unwrap_or_else(|_| "{}".to_string());
            tx.execute(
                "UPDATE qm.webauthn_credentials \
                 SET last_used_at = $2, passkey_json = $3::text::jsonb \
                 WHERE credential_id = $1",
                &[&credential_id, &now, &text],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update webauthn credential counter and last_used_at",
                source,
            })?;
        } else {
            tx.execute(
                "UPDATE qm.webauthn_credentials SET last_used_at = $2 WHERE credential_id = $1",
                &[&credential_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update webauthn credential last_used_at",
                source,
            })?;
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit touch_webauthn_credential_used transaction",
            source,
        })?;
        Ok(())
    }

    pub async fn create_desk_auth_session(
        &self,
        raw_token: &str,
        credential_id: &str,
        device_name: &str,
        login_name: &str,
        ttl_secs: u64,
    ) -> Result<DeskAuthSessionRecord, StoreError> {
        let now = truncate_to_micros(self.now());
        let expires_at = truncate_to_micros(now + Duration::from_secs(ttl_secs.max(60)));
        let token_hash = hash_session_token(raw_token);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_desk_auth_session transaction",
                source,
            })?;

        tx.execute(
            "INSERT INTO qm.desk_auth_sessions ( \
                 session_token_hash, credential_id, device_name, login_name, created_at, expires_at \
             ) VALUES ($1, $2, $3, $4, $5, $6)",
            &[
                &token_hash,
                &credential_id,
                &device_name,
                &login_name,
                &now,
                &expires_at,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.desk_auth_sessions",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_desk_auth_session transaction",
            source,
        })?;

        Ok(DeskAuthSessionRecord {
            credential_id: credential_id.to_string(),
            device_name: device_name.to_string(),
            login_name: login_name.to_string(),
            created_at: format_system_time_rfc3339(now),
            expires_at: format_system_time_rfc3339(expires_at),
        })
    }

    pub async fn lookup_desk_auth_session(
        &self,
        raw_token: &str,
    ) -> Result<Option<DeskAuthSessionRecord>, StoreError> {
        let now = truncate_to_micros(self.now());
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin lookup_desk_auth_session transaction",
                source,
            })?;
        let sess = lookup_desk_auth_session_tx(&tx, raw_token, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit lookup_desk_auth_session transaction",
            source,
        })?;
        Ok(sess)
    }

    pub async fn revoke_desk_auth_session(&self, raw_token: &str) -> Result<bool, StoreError> {
        let trimmed = raw_token.trim();
        if trimmed.is_empty() {
            return Ok(false);
        }
        let token_hash = hash_session_token(trimmed);
        let now = truncate_to_micros(self.now());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin revoke_desk_auth_session transaction",
                source,
            })?;
        let n = tx
            .execute(
                "UPDATE qm.desk_auth_sessions SET revoked_at = $2 \
                 WHERE session_token_hash = $1 AND revoked_at IS NULL",
                &[&token_hash, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "revoke qm.desk_auth_sessions",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit revoke_desk_auth_session transaction",
            source,
        })?;
        Ok(n > 0)
    }
}
