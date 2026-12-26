//! Leased, write-ahead idempotent draft executor (`DraftExecutor`) with
//! cryptographic `external_delivery` receipts and crash-safe `SendUncertain`
//! handling (never auto-retries).

use std::sync::Arc;
use std::time::Instant;

use qm_core::{
    draft_lease_resource, DraftAction, DraftReconcileOutcome, DraftState, EvidenceArtifact,
    LeaseAcquireInput, LeaseOutcome, LeaseReleaseInput,
};
use qm_store::{ExternalDeliveryReceiptInput, WriteStore};
use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::connectors::{ConnectorDeliveryOutcome, ConnectorRegistry, ConnectorVerifyOutcome};
use crate::policy::redact_json_secrets;
use crate::runner::redact_secrets;
use crate::turn_loop::AssistantError;

const DEFAULT_DRAFT_LEASE_TTL_SECS: i64 = 120;

/// Result of executing an approved draft via [`DraftExecutor::execute_approved_draft`].
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DraftExecutionResult {
    pub draft: DraftAction,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delivery_artifact: Option<EvidenceArtifact>,
    pub idempotency_key: String,
    pub send_fencing: i64,
}

/// Result of reconciling a `SendUncertain` draft via [`DraftExecutor::reconcile_uncertain_draft`].
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DraftReconcileResult {
    pub draft: DraftAction,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub delivery_artifact: Option<EvidenceArtifact>,
    pub verification_detail: String,
    pub resolved: bool,
}

/// Orchestrates safe execution and reconciliation of human-approved drafts:
/// 1. Acquires an exclusive Postgres resource lease (`draft:<draft_id>`).
/// 2. Calls `begin_draft_execute`, which verifies `Approved` + `approved_digest == payload_sha256`,
///    writes the write-ahead idempotency key `("draft_send", "<id>:r<rev>")`, and
///    increments `send_fencing` BEFORE any external network call.
/// 3. Executes the draft through the allowlisted [`ConnectorRegistry`].
/// 4. Persists a cryptographic `external_delivery` receipt (`art-<12 hex>`) on
///    success, reverts/fails on definite failure, or marks `SendUncertain` on
///    ambiguous failure (NEVER auto-retrying).
/// 5. Releases the exclusive lease cleanly.
#[derive(Clone)]
pub struct DraftExecutor {
    store: WriteStore,
    connectors: Arc<ConnectorRegistry>,
    lease_ttl_secs: i64,
}

impl DraftExecutor {
    pub fn new(store: WriteStore, connectors: Arc<ConnectorRegistry>) -> Self {
        Self {
            store,
            connectors,
            lease_ttl_secs: DEFAULT_DRAFT_LEASE_TTL_SECS,
        }
    }

    pub fn store(&self) -> &WriteStore {
        &self.store
    }

    pub fn connectors(&self) -> &ConnectorRegistry {
        &self.connectors
    }

    /// Startup crash recovery: transitions every draft stranded in `sending`
    /// to `send_uncertain`. NEVER auto-retries!
    pub async fn recover_on_startup(&self) -> Result<Vec<DraftAction>, AssistantError> {
        let recovered = self
            .store
            .mark_in_flight_drafts_uncertain(
                "supervisor restarted while draft execution was in-flight; verify before retrying",
                "qm-desk",
            )
            .await?;
        Ok(recovered)
    }

    /// Executes an already-approved draft under an exclusive lease and
    /// write-ahead idempotency key.
    pub async fn execute_approved_draft(
        &self,
        draft_id: &str,
        actor: &str,
    ) -> Result<DraftExecutionResult, AssistantError> {
        let draft = self.store.get_draft(draft_id).await?;
        if draft.state == DraftState::SendUncertain {
            return Err(AssistantError::Conflict(format!(
                "draft {draft_id} is send_uncertain and cannot be auto-retried; reconcile first"
            )));
        }
        if draft.state != DraftState::Approved {
            return Err(AssistantError::Conflict(format!(
                "draft {draft_id} must be approved before execution (state={})",
                draft.state
            )));
        }

        let connector = self.connectors.get(draft.connector).ok_or_else(|| {
            AssistantError::InvalidInput(format!(
                "connector {:?} is not configured in the connector registry",
                draft.connector.as_str()
            ))
        })?;

        // 1. Acquire exclusive Postgres lease (`draft:<draft_id>`).
        let resource = draft_lease_resource(&draft.draft_id);
        let lease_res = self
            .store
            .acquire_lease(&LeaseAcquireInput {
                resource: resource.clone(),
                task_id: draft.draft_id.clone(),
                ttl_seconds: Some(self.lease_ttl_secs),
                purpose: Some(format!(
                    "execute approved draft {} r{}",
                    draft.draft_id, draft.revision
                )),
                key: None,
                actor: actor.to_string(),
                now: None,
            })
            .await?;
        if lease_res.outcome != LeaseOutcome::Acquired {
            return Err(AssistantError::Conflict(format!(
                "draft {} execution lease already held ({:?})",
                draft.draft_id, lease_res.outcome
            )));
        }
        let lease_id = lease_res.lease.lease_id.clone();

        // Execute under lease guard; always release lease before returning.
        let exec_result = self
            .execute_under_lease(&draft.draft_id, &lease_id, actor, connector)
            .await;

        let _ = self
            .store
            .release_lease(&LeaseReleaseInput {
                lease_id,
                task_id: draft.draft_id,
                actor: actor.to_string(),
                now: None,
            })
            .await;

        exec_result
    }

    async fn execute_under_lease(
        &self,
        draft_id: &str,
        lease_id: &str,
        actor: &str,
        connector: Arc<dyn crate::connectors::ExternalConnector>,
    ) -> Result<DraftExecutionResult, AssistantError> {
        // 2. Write-ahead idempotency key + fencing increment BEFORE any network call.
        let begin = self
            .store
            .begin_draft_execute(draft_id, lease_id, actor)
            .await?;
        let send_fencing = begin.send_fencing;
        let idempotency_key = begin.idempotency_key.clone();

        // 3. Perform external delivery call.
        let started = Instant::now();
        let outcome = connector.execute_approved(&begin.draft).await;
        let duration_ms = started.elapsed().as_millis() as i64;

        // 4. Persist cryptographic receipt or explicit failure/uncertain transition.
        match outcome {
            ConnectorDeliveryOutcome::Delivered {
                external_id,
                external_url,
                summary,
                raw_response,
            } => {
                let (updated, artifact) = self
                    .store
                    .complete_draft_sent(
                        draft_id,
                        send_fencing,
                        &ExternalDeliveryReceiptInput {
                            external_id: redact_secrets(&external_id),
                            external_url: external_url.map(|u| redact_secrets(&u)),
                            summary: redact_secrets(&summary),
                            response_json: redact_json_secrets(&raw_response),
                            actor: actor.to_string(),
                            duration_ms,
                            now: None,
                        },
                    )
                    .await?;
                Ok(DraftExecutionResult {
                    draft: updated,
                    delivery_artifact: Some(artifact),
                    idempotency_key,
                    send_fencing,
                })
            }
            ConnectorDeliveryOutcome::DefiniteFailure {
                message,
                retryable_after_edit,
            } => {
                let updated = self
                    .store
                    .fail_draft_definite(
                        draft_id,
                        send_fencing,
                        &redact_secrets(&message),
                        retryable_after_edit,
                        actor,
                    )
                    .await?;
                Ok(DraftExecutionResult {
                    draft: updated,
                    delivery_artifact: None,
                    idempotency_key,
                    send_fencing,
                })
            }
            ConnectorDeliveryOutcome::AmbiguousFailure { message } => {
                let updated = self
                    .store
                    .mark_draft_send_uncertain(
                        draft_id,
                        Some(send_fencing),
                        &redact_secrets(&message),
                        actor,
                    )
                    .await?;
                Ok(DraftExecutionResult {
                    draft: updated,
                    delivery_artifact: None,
                    idempotency_key,
                    send_fencing,
                })
            }
        }
    }

    /// Reconciles a `SendUncertain` draft either via mechanical read-only
    /// connector verification (`manual_override = None`) or explicit operator
    /// confirmation (`manual_override = Some(...)`).
    pub async fn reconcile_uncertain_draft(
        &self,
        draft_id: &str,
        actor: &str,
        manual_override: Option<DraftReconcileOutcome>,
        note: &str,
        manual_external_id: Option<&str>,
        manual_external_url: Option<&str>,
    ) -> Result<DraftReconcileResult, AssistantError> {
        let draft = self.store.get_draft(draft_id).await?;
        if draft.state != DraftState::SendUncertain {
            return Err(AssistantError::Conflict(format!(
                "draft {draft_id} is in state {}, not send_uncertain",
                draft.state
            )));
        }

        let started = Instant::now();
        let verify_outcome = match manual_override {
            Some(DraftReconcileOutcome::ConfirmedSent) => ConnectorVerifyOutcome::ConfirmedSent {
                external_id: manual_external_id
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .unwrap_or("operator-confirmed")
                    .to_string(),
                external_url: manual_external_url
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(ToString::to_string),
                summary: if note.trim().is_empty() {
                    "operator confirmed delivery".to_string()
                } else {
                    redact_secrets(note.trim())
                },
                raw_response: json!({ "manual_reconcile": true, "note": redact_secrets(note.trim()) }),
            },
            Some(DraftReconcileOutcome::ConfirmedNotSent) => {
                ConnectorVerifyOutcome::ConfirmedNotSent {
                    detail: if note.trim().is_empty() {
                        "operator confirmed not sent".to_string()
                    } else {
                        redact_secrets(note.trim())
                    },
                }
            }
            None => {
                let connector = self.connectors.get(draft.connector).ok_or_else(|| {
                    AssistantError::InvalidInput(format!(
                        "connector {:?} not configured for read-only verification",
                        draft.connector.as_str()
                    ))
                })?;
                connector.verify_delivery(&draft).await
            }
        };
        let duration_ms = started.elapsed().as_millis() as i64;

        match verify_outcome {
            ConnectorVerifyOutcome::ConfirmedSent {
                external_id,
                external_url,
                summary,
                raw_response,
            } => {
                let final_note = if note.trim().is_empty() {
                    summary.clone()
                } else {
                    format!("{} ({})", redact_secrets(note.trim()), summary)
                };
                let (updated, artifact) = self
                    .store
                    .reconcile_draft_confirmed_sent(
                        draft_id,
                        actor,
                        &final_note,
                        &ExternalDeliveryReceiptInput {
                            external_id: redact_secrets(&external_id),
                            external_url: external_url.map(|u| redact_secrets(&u)),
                            summary: redact_secrets(&summary),
                            response_json: redact_json_secrets(&raw_response),
                            actor: actor.to_string(),
                            duration_ms,
                            now: None,
                        },
                    )
                    .await?;
                Ok(DraftReconcileResult {
                    draft: updated,
                    delivery_artifact: Some(artifact),
                    verification_detail: final_note,
                    resolved: true,
                })
            }
            ConnectorVerifyOutcome::ConfirmedNotSent { detail } => {
                let final_note = if note.trim().is_empty() {
                    redact_secrets(&detail)
                } else {
                    format!(
                        "{} ({})",
                        redact_secrets(note.trim()),
                        redact_secrets(&detail)
                    )
                };
                let updated = self
                    .store
                    .reconcile_draft_confirmed_not_sent(draft_id, actor, &final_note)
                    .await?;
                Ok(DraftReconcileResult {
                    draft: updated,
                    delivery_artifact: None,
                    verification_detail: final_note,
                    resolved: true,
                })
            }
            ConnectorVerifyOutcome::StillUncertain { detail } => Ok(DraftReconcileResult {
                draft,
                delivery_artifact: None,
                verification_detail: redact_secrets(&detail),
                resolved: false,
            }),
        }
    }
}
