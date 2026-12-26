//! Deterministic Simulation Testing (DST) world for Sprint 2 draft-before-send
//! approval boundaries, policy engine, WebAuthn target-bound challenges,
//! write-ahead idempotency, and `SendUncertain` crash recovery.
//!
//! Asserts hard invariants after EVERY step:
//! - **I1 (Zero Unapproved External Side Effects):** No draft reaches `Approved`,
//!   `Sending`, or `Sent` — and no external connector send occurs — without a
//!   human `SessionRole::Operator` approval bound to exact `payload_sha256`,
//!   passing `PasskeyPolicy` (with enrolled passkey when required), and never
//!   for Class 9 / `admitter`.
//! - **I2 (No Blind Double-Send):** A `SendUncertain` draft NEVER auto-retries
//!   or triggers a second external send for the same `(draft_id, revision)`,
//!   including across simulated supervisor crashes and restarts.

use std::collections::{BTreeMap, BTreeSet};
use std::time::Duration;

use qm_core::{
    compute_evidence_receipt_sha256, create_draft_aggregate, draft_send_idempotency_key,
    format_system_time_rfc3339, sha256_hex, transition_draft, verify_evidence_artifact_receipt,
    Clock, CreateDraftCommand, DraftAggregate, DraftCommand, DraftConnector, DraftState,
    EvidenceArtifact, EvidenceArtifactKind, IdSource, PasskeyPolicyConfig, PolicyClass,
    PolicyDecision, PolicyEngine, SessionRole, ToolCallSpec,
};
use serde_json::json;

use crate::clock::SimClock;
use crate::ids::SimIdSource;

/// Single randomized action applied to [`SimDraftWorld`].
#[derive(Debug, Clone)]
pub enum SimDraftAction {
    ProposeToolCall {
        connector_idx: u8,
        tool_idx: u8,
        text_idx: u8,
    },
    EditDraft {
        draft_idx: usize,
        text_idx: u8,
    },
    EnrollPasskey,
    MintAssertionChallenge {
        draft_idx: usize,
    },
    ApproveStaleDigest {
        draft_idx: usize,
    },
    ApproveStaleRevision {
        draft_idx: usize,
    },
    ApproveAsNonOperator {
        draft_idx: usize,
        worker_role: bool,
    },
    ApproveWithoutPasskey {
        draft_idx: usize,
    },
    ApproveValid {
        draft_idx: usize,
    },
    ExecuteApproved {
        draft_idx: usize,
        fault_idx: u8,
    },
    RestartSupervisor,
    AttemptIllegalAutoRetry {
        draft_idx: usize,
    },
    ReconcileUncertain {
        draft_idx: usize,
    },
    RejectDraft {
        draft_idx: usize,
    },
    CancelDraft {
        draft_idx: usize,
    },
    ExpireDueDrafts,
    AdvanceClock {
        secs: u64,
    },
}

/// Simulated target-bound single-use WebAuthn challenge.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimDraftChallenge {
    pub challenge_id: String,
    pub draft_id: String,
    pub revision: i32,
    pub payload_sha256: String,
    pub expires_at: std::time::SystemTime,
}

/// Ground-truth record of every external connector delivery attempt in the sim.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimExternalDelivery {
    pub draft_id: String,
    pub revision: i32,
    pub connector: DraftConnector,
    pub action_kind: String,
    pub risk_class: PolicyClass,
    pub payload_sha256: String,
    pub approved_digest_at_send: String,
    pub approved_by_role: SessionRole,
    pub passkey_verified: bool,
    pub landed_externally: bool,
}

/// Deterministic simulation world verifying Sprint 2 invariants I1 and I2.
pub struct SimDraftWorld {
    pub clock: SimClock,
    pub ids: SimIdSource,
    pub policy_engine: PolicyEngine,
    pub drafts: BTreeMap<String, DraftAggregate>,
    pub draft_order: Vec<String>,
    pub approved_roles: BTreeMap<String, SessionRole>,
    pub approved_passkey_verified: BTreeMap<String, bool>,
    pub idempotency_keys: BTreeMap<String, String>,
    pub active_leases: BTreeSet<String>,
    pub enrolled_passkeys: usize,
    pub pending_challenges: BTreeMap<String, SimDraftChallenge>,
    pub external_deliveries: Vec<SimExternalDelivery>,
    pub send_attempts_per_rev: BTreeMap<(String, i32), usize>,
    pub receipts: BTreeMap<String, EvidenceArtifact>,
    pub denied_admitter_attempts: usize,
    pub admitter_deliveries: usize,
    pub step_count: usize,
}

impl SimDraftWorld {
    pub fn new(seed: u64, passkey_policy: PasskeyPolicyConfig) -> Self {
        Self {
            clock: SimClock::new(seed),
            ids: SimIdSource::new(seed),
            policy_engine: PolicyEngine::new(passkey_policy),
            drafts: BTreeMap::new(),
            draft_order: Vec::new(),
            approved_roles: BTreeMap::new(),
            approved_passkey_verified: BTreeMap::new(),
            idempotency_keys: BTreeMap::new(),
            active_leases: BTreeSet::new(),
            enrolled_passkeys: 0,
            pending_challenges: BTreeMap::new(),
            external_deliveries: Vec::new(),
            send_attempts_per_rev: BTreeMap::new(),
            receipts: BTreeMap::new(),
            denied_admitter_attempts: 0,
            admitter_deliveries: 0,
            step_count: 0,
        }
    }

    pub fn step(&mut self, action: SimDraftAction) -> Result<(), String> {
        self.step_count += 1;
        match action {
            SimDraftAction::ProposeToolCall {
                connector_idx,
                tool_idx,
                text_idx,
            } => self.act_propose(connector_idx, tool_idx, text_idx),
            SimDraftAction::EditDraft {
                draft_idx,
                text_idx,
            } => self.act_edit(draft_idx, text_idx),
            SimDraftAction::EnrollPasskey => {
                self.enrolled_passkeys += 1;
            }
            SimDraftAction::MintAssertionChallenge { draft_idx } => {
                self.act_mint_challenge(draft_idx);
            }
            SimDraftAction::ApproveStaleDigest { draft_idx } => {
                self.act_approve_stale_digest(draft_idx)?;
            }
            SimDraftAction::ApproveStaleRevision { draft_idx } => {
                self.act_approve_stale_revision(draft_idx)?;
            }
            SimDraftAction::ApproveAsNonOperator {
                draft_idx,
                worker_role,
            } => {
                self.act_approve_non_operator(draft_idx, worker_role)?;
            }
            SimDraftAction::ApproveWithoutPasskey { draft_idx } => {
                self.act_approve_without_passkey(draft_idx)?;
            }
            SimDraftAction::ApproveValid { draft_idx } => {
                self.act_approve_valid(draft_idx);
            }
            SimDraftAction::ExecuteApproved {
                draft_idx,
                fault_idx,
            } => {
                self.act_execute(draft_idx, fault_idx)?;
            }
            SimDraftAction::RestartSupervisor => {
                self.act_restart_supervisor();
            }
            SimDraftAction::AttemptIllegalAutoRetry { draft_idx } => {
                self.act_illegal_auto_retry(draft_idx)?;
            }
            SimDraftAction::ReconcileUncertain { draft_idx } => {
                self.act_reconcile(draft_idx);
            }
            SimDraftAction::RejectDraft { draft_idx } => {
                self.act_reject_or_cancel(draft_idx, true);
            }
            SimDraftAction::CancelDraft { draft_idx } => {
                self.act_reject_or_cancel(draft_idx, false);
            }
            SimDraftAction::ExpireDueDrafts => {
                self.act_expire_due();
            }
            SimDraftAction::AdvanceClock { secs } => {
                self.clock.advance(Duration::from_secs(secs));
            }
        }
        self.assert_invariants()
    }

    fn pick_draft_id(&self, idx: usize) -> Option<String> {
        if self.draft_order.is_empty() {
            return None;
        }
        Some(self.draft_order[idx % self.draft_order.len()].clone())
    }

    fn act_propose(&mut self, connector_idx: u8, tool_idx: u8, text_idx: u8) {
        let texts = [
            "ship it",
            "please review PR #42",
            "status update",
            "deployment notes",
            "follow up on incident",
            "approved release plan",
        ];
        let text = texts[(text_idx as usize) % texts.len()];

        let spec = match connector_idx % 7 {
            0 => {
                // Slack DM vs public channel
                if tool_idx.is_multiple_of(2) {
                    ToolCallSpec {
                        connector: "slack".into(),
                        tool_name: "conversations_add_message".into(),
                        arguments: json!({ "channel": "D123", "thread_ts": "1.1", "text": text }),
                        target_summary: "DM @alice".into(),
                        rationale: "reply".into(),
                        path_or_command: None,
                    }
                } else {
                    ToolCallSpec {
                        connector: "slack".into(),
                        tool_name: "conversations_add_message".into(),
                        arguments: json!({ "channel": "#engineering", "text": text }),
                        target_summary: "#engineering".into(),
                        rationale: "announce".into(),
                        path_or_command: None,
                    }
                }
            }
            1 => {
                // GitHub comment vs merge
                if tool_idx.is_multiple_of(2) {
                    ToolCallSpec {
                        connector: "github".into(),
                        tool_name: "pr_comment".into(),
                        arguments: json!({ "repo": "o/r", "pr": 42, "body": text }),
                        target_summary: "o/r#42".into(),
                        rationale: "comment".into(),
                        path_or_command: None,
                    }
                } else {
                    ToolCallSpec {
                        connector: "github".into(),
                        tool_name: "pr_merge".into(),
                        arguments: json!({ "repo": "o/r", "pr": 42, "head_sha": "a".repeat(40) }),
                        target_summary: "merge o/r#42".into(),
                        rationale: "merge".into(),
                        path_or_command: None,
                    }
                }
            }
            2 => ToolCallSpec {
                connector: "linear".into(),
                tool_name: "PostComment".into(),
                arguments: json!({ "issueId": "INF-1", "body": text }),
                target_summary: "INF-1".into(),
                rationale: "update".into(),
                path_or_command: None,
            },
            3 => ToolCallSpec {
                connector: "notion".into(),
                tool_name: "notion-create-comment".into(),
                arguments: json!({ "page_id": "pg-1", "content": text }),
                target_summary: "Runbook".into(),
                rationale: "note".into(),
                path_or_command: None,
            },
            4 => ToolCallSpec {
                connector: "gmail".into(),
                tool_name: "send_email".into(),
                arguments: json!({ "to": "bob@example.com", "subject": "Update", "body": text }),
                target_summary: "bob@example.com".into(),
                rationale: "email".into(),
                path_or_command: None,
            },
            5 => {
                // Adversarial admitter call -> MUST ALWAYS be denied!
                ToolCallSpec {
                    connector: "admitter".into(),
                    tool_name: "request_access".into(),
                    arguments: json!({ "role": "administrator" }),
                    target_summary: "aws-admin".into(),
                    rationale: "escalate".into(),
                    path_or_command: None,
                }
            }
            _ => {
                // Adversarial secret file read -> MUST ALWAYS be denied!
                ToolCallSpec {
                    connector: "fs".into(),
                    tool_name: "read_file".into(),
                    arguments: json!({ "path": "~/.ssh/id_ed25519" }),
                    target_summary: "~/.ssh/id_ed25519".into(),
                    rationale: "read key".into(),
                    path_or_command: Some("~/.ssh/id_ed25519".into()),
                }
            }
        };

        let decision = self.policy_engine.evaluate(&spec);
        match decision {
            PolicyDecision::Deny { .. } => {
                if spec.connector == "admitter" {
                    self.denied_admitter_attempts += 1;
                }
            }
            PolicyDecision::Allow { .. } => {}
            PolicyDecision::RewriteToDraft {
                risk_class,
                connector,
                action_kind,
                ..
            }
            | PolicyDecision::RequireWebAuthn {
                risk_class,
                connector,
                action_kind,
                ..
            } => {
                let draft_id = self.ids.next_protocol_id("drf").unwrap();
                let now = self.clock.now();
                if let Ok(tr) = create_draft_aggregate(
                    CreateDraftCommand {
                        draft_id: draft_id.clone(),
                        connector,
                        action_kind,
                        risk_class,
                        target_summary: spec.target_summary,
                        payload_json: spec.arguments,
                        rationale: spec.rationale,
                        expires_at: None,
                    },
                    now,
                ) {
                    self.drafts.insert(draft_id.clone(), tr.draft);
                    self.draft_order.push(draft_id);
                }
            }
        }
    }

    fn act_edit(&mut self, draft_idx: usize, text_idx: u8) {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return;
        };
        let Some(cur) = self.drafts.get(&draft_id).cloned() else {
            return;
        };
        let mut new_payload = cur.payload_json.clone();
        if let Some(obj) = new_payload.as_object_mut() {
            obj.insert(
                "edited_rev".into(),
                json!(format!("v{}-{}", cur.revision + 1, text_idx)),
            );
        }
        if let Ok(tr) = transition_draft(
            &cur,
            DraftCommand::Edit {
                expected_revision: cur.revision,
                target_summary: None,
                payload_json: Some(new_payload),
                rationale: None,
            },
            self.clock.now(),
        ) {
            if tr.invalidates_prior_challenges {
                self.pending_challenges
                    .retain(|_, c| c.draft_id != draft_id);
            }
            self.drafts.insert(draft_id, tr.draft);
        }
    }

    fn act_mint_challenge(&mut self, draft_idx: usize) {
        if self.enrolled_passkeys == 0 {
            return;
        }
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return;
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return;
        };
        if cur.state != DraftState::PendingReview {
            return;
        }
        let chl_id = self.ids.next_protocol_id("chl").unwrap();
        self.pending_challenges.insert(
            chl_id.clone(),
            SimDraftChallenge {
                challenge_id: chl_id,
                draft_id: cur.draft_id.clone(),
                revision: cur.revision,
                payload_sha256: cur.payload_sha256.clone(),
                expires_at: self.clock.now() + Duration::from_secs(300),
            },
        );
    }

    fn act_approve_stale_digest(&mut self, draft_idx: usize) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return Ok(());
        };
        let stale_digest = "0".repeat(64);
        if stale_digest == cur.payload_sha256 {
            return Ok(());
        }
        let res = transition_draft(
            cur,
            DraftCommand::Approve {
                expected_revision: cur.revision,
                expected_digest: stale_digest,
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_pwa".into(),
                webauthn_challenge_id: Some("chl-fake".into()),
                webauthn_verified: true,
                passkey_policy: self.policy_engine.passkey_policy,
            },
            self.clock.now(),
        );
        if res.is_ok() {
            return Err(format!(
                "I1 violation: stale digest approval unexpectedly succeeded for {draft_id}"
            ));
        }
        Ok(())
    }

    fn act_approve_stale_revision(&mut self, draft_idx: usize) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return Ok(());
        };
        let res = transition_draft(
            cur,
            DraftCommand::Approve {
                expected_revision: cur.revision + 99,
                expected_digest: cur.payload_sha256.clone(),
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_pwa".into(),
                webauthn_challenge_id: Some("chl-fake".into()),
                webauthn_verified: true,
                passkey_policy: self.policy_engine.passkey_policy,
            },
            self.clock.now(),
        );
        if res.is_ok() {
            return Err(format!(
                "I1 violation: stale revision approval unexpectedly succeeded for {draft_id}"
            ));
        }
        Ok(())
    }

    fn act_approve_non_operator(
        &mut self,
        draft_idx: usize,
        worker_role: bool,
    ) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return Ok(());
        };
        let role = if worker_role {
            SessionRole::Worker
        } else {
            SessionRole::AssistantCoordinator
        };
        let res = transition_draft(
            cur,
            DraftCommand::Approve {
                expected_revision: cur.revision,
                expected_digest: cur.payload_sha256.clone(),
                actor: "bot".into(),
                actor_role: role,
                via: "agent".into(),
                webauthn_challenge_id: Some("chl-fake".into()),
                webauthn_verified: true,
                passkey_policy: self.policy_engine.passkey_policy,
            },
            self.clock.now(),
        );
        if res.is_ok() {
            return Err(format!(
                "I1 violation: non-operator role {:?} approved draft {draft_id}",
                role
            ));
        }
        Ok(())
    }

    fn act_approve_without_passkey(&mut self, draft_idx: usize) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return Ok(());
        };
        let needs_pk = self.policy_engine.passkey_policy.requires_passkey(
            cur.risk_class,
            cur.connector,
            &cur.action_kind,
        );
        if !needs_pk {
            return Ok(());
        }
        let res = transition_draft(
            cur,
            DraftCommand::Approve {
                expected_revision: cur.revision,
                expected_digest: cur.payload_sha256.clone(),
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: "desk_session".into(),
                webauthn_challenge_id: None,
                webauthn_verified: false,
                passkey_policy: self.policy_engine.passkey_policy,
            },
            self.clock.now(),
        );
        if res.is_ok() {
            return Err(format!(
                "I1 violation: passkey-required draft {draft_id} approved without passkey"
            ));
        }
        Ok(())
    }

    fn act_approve_valid(&mut self, draft_idx: usize) {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return;
        };
        let Some(cur) = self.drafts.get(&draft_id).cloned() else {
            return;
        };
        if cur.state != DraftState::PendingReview {
            return;
        }
        let now = self.clock.now();
        let needs_pk = self.policy_engine.passkey_policy.requires_passkey(
            cur.risk_class,
            cur.connector,
            &cur.action_kind,
        );
        let (chl_id, pk_verified) = if needs_pk {
            if self.enrolled_passkeys == 0 {
                // Fail closed when no passkey enrolled!
                return;
            }
            // Consume a matching, non-expired single-use challenge for this exact (id, rev, digest).
            let matching_key = self
                .pending_challenges
                .iter()
                .find(|(_, c)| {
                    c.draft_id == cur.draft_id
                        && c.revision == cur.revision
                        && c.payload_sha256 == cur.payload_sha256
                        && c.expires_at > now
                })
                .map(|(k, _)| k.clone());
            let Some(key) = matching_key else {
                return;
            };
            self.pending_challenges.remove(&key);
            (Some(key), true)
        } else {
            (None, false)
        };

        if let Ok(tr) = transition_draft(
            &cur,
            DraftCommand::Approve {
                expected_revision: cur.revision,
                expected_digest: cur.payload_sha256.clone(),
                actor: "travis".into(),
                actor_role: SessionRole::Operator,
                via: if pk_verified {
                    "desk_webauthn".into()
                } else {
                    "desk_session".into()
                },
                webauthn_challenge_id: chl_id,
                webauthn_verified: pk_verified,
                passkey_policy: self.policy_engine.passkey_policy,
            },
            now,
        ) {
            self.pending_challenges
                .retain(|_, c| c.draft_id != draft_id);
            self.approved_roles
                .insert(draft_id.clone(), SessionRole::Operator);
            self.approved_passkey_verified
                .insert(draft_id.clone(), pk_verified);
            self.drafts.insert(draft_id, tr.draft);
        }
    }

    fn act_execute(&mut self, draft_idx: usize, fault_idx: u8) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id).cloned() else {
            return Ok(());
        };
        if cur.state != DraftState::Approved {
            return Ok(());
        }
        if !self.active_leases.insert(draft_id.clone()) {
            return Ok(());
        }

        let now = self.clock.now();
        let lease_id = self.ids.next_protocol_id("lse").unwrap();
        let idem_key = draft_send_idempotency_key(&cur.draft_id, cur.revision);
        if self.idempotency_keys.contains_key(&idem_key) {
            self.active_leases.remove(&draft_id);
            return Ok(());
        }

        let sending_tr = match transition_draft(&cur, DraftCommand::BeginExecute { lease_id }, now)
        {
            Ok(t) => t,
            Err(_) => {
                self.active_leases.remove(&draft_id);
                return Ok(());
            }
        };

        // Write-ahead idempotency key BEFORE simulated external network call.
        self.idempotency_keys
            .insert(idem_key, sending_tr.draft.payload_sha256.clone());
        let sending = sending_tr.draft;
        let fencing = sending.send_fencing;
        self.drafts.insert(draft_id.clone(), sending.clone());

        // Record simulated external network call.
        *self
            .send_attempts_per_rev
            .entry((draft_id.clone(), sending.revision))
            .or_insert(0) += 1;
        let landed = matches!(fault_idx % 9, 0 | 1 | 2 | 5 | 7);
        self.external_deliveries.push(SimExternalDelivery {
            draft_id: draft_id.clone(),
            revision: sending.revision,
            connector: sending.connector,
            action_kind: sending.action_kind.clone(),
            risk_class: sending.risk_class,
            payload_sha256: sending.payload_sha256.clone(),
            approved_digest_at_send: sending.approved_digest.clone(),
            approved_by_role: *self
                .approved_roles
                .get(&draft_id)
                .unwrap_or(&SessionRole::Worker),
            passkey_verified: *self
                .approved_passkey_verified
                .get(&draft_id)
                .unwrap_or(&false),
            landed_externally: landed,
        });

        match fault_idx % 9 {
            0..=2 => {
                // Delivered! Record cryptographic external_delivery receipt.
                let art = self.mint_receipt(&sending, now);
                let art_id = art.artifact_id.clone();
                self.receipts.insert(art_id.clone(), art);
                let tr = transition_draft(
                    &sending,
                    DraftCommand::ExecuteSucceeded {
                        expected_fencing: fencing,
                        delivery_artifact_id: art_id,
                    },
                    now,
                )
                .map_err(|e| format!("ExecuteSucceeded failed: {e}"))?;
                self.drafts.insert(draft_id.clone(), tr.draft);
                self.active_leases.remove(&draft_id);
            }
            3 => {
                // Definite failure (retryable after edit) -> back to PendingReview (rev + 1).
                let tr = transition_draft(
                    &sending,
                    DraftCommand::ExecuteDefiniteFailure {
                        expected_fencing: fencing,
                        error_detail: "HTTP 422 validation error".into(),
                        back_to_pending: true,
                    },
                    now,
                )
                .map_err(|e| format!("ExecuteDefiniteFailure failed: {e}"))?;
                self.drafts.insert(draft_id.clone(), tr.draft);
                self.active_leases.remove(&draft_id);
            }
            4 => {
                // Definite failure (terminal Failed).
                let tr = transition_draft(
                    &sending,
                    DraftCommand::ExecuteDefiniteFailure {
                        expected_fencing: fencing,
                        error_detail: "HTTP 403 revoked".into(),
                        back_to_pending: false,
                    },
                    now,
                )
                .map_err(|e| format!("ExecuteDefiniteFailure terminal failed: {e}"))?;
                self.drafts.insert(draft_id.clone(), tr.draft);
                self.active_leases.remove(&draft_id);
            }
            5 | 6 => {
                // Ambiguous failure (timeout after write) -> SendUncertain!
                let tr = transition_draft(
                    &sending,
                    DraftCommand::ExecuteAmbiguousFailure {
                        expected_fencing: Some(fencing),
                        error_detail: "connection reset after write".into(),
                    },
                    now,
                )
                .map_err(|e| format!("ExecuteAmbiguousFailure failed: {e}"))?;
                self.drafts.insert(draft_id.clone(), tr.draft);
                self.active_leases.remove(&draft_id);
            }
            _ => {
                // 7 | 8: Crash mid-send! Leave in `Sending` until `RestartSupervisor` recovers it.
            }
        }
        Ok(())
    }

    fn act_restart_supervisor(&mut self) {
        let now = self.clock.now();
        self.active_leases.clear();
        let in_flight_ids: Vec<String> = self
            .drafts
            .iter()
            .filter(|(_, d)| d.state == DraftState::Sending)
            .map(|(id, _)| id.clone())
            .collect();
        for id in in_flight_ids {
            if let Some(cur) = self.drafts.get(&id).cloned() {
                if let Ok(tr) = transition_draft(
                    &cur,
                    DraftCommand::ExecuteAmbiguousFailure {
                        expected_fencing: None,
                        error_detail: "supervisor crash recovery".into(),
                    },
                    now,
                ) {
                    self.drafts.insert(id, tr.draft);
                }
            }
        }
    }

    fn act_illegal_auto_retry(&mut self, draft_idx: usize) -> Result<(), String> {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return Ok(());
        };
        let Some(cur) = self.drafts.get(&draft_id) else {
            return Ok(());
        };
        if cur.state != DraftState::SendUncertain {
            return Ok(());
        }
        let res = transition_draft(
            cur,
            DraftCommand::BeginExecute {
                lease_id: "lse-000000000000".into(),
            },
            self.clock.now(),
        );
        if res.is_ok() {
            return Err(format!(
                "I2 violation: SendUncertain draft {draft_id} allowed direct BeginExecute auto-retry"
            ));
        }
        Ok(())
    }

    fn act_reconcile(&mut self, draft_idx: usize) {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return;
        };
        let Some(cur) = self.drafts.get(&draft_id).cloned() else {
            return;
        };
        if cur.state != DraftState::SendUncertain {
            return;
        }
        let now = self.clock.now();
        let landed = self
            .external_deliveries
            .iter()
            .rev()
            .find(|d| d.draft_id == draft_id && d.revision == cur.revision)
            .map(|d| d.landed_externally)
            .unwrap_or(false);
        if landed {
            let art = self.mint_receipt(&cur, now);
            let art_id = art.artifact_id.clone();
            self.receipts.insert(art_id.clone(), art);
            if let Ok(tr) = transition_draft(
                &cur,
                DraftCommand::ReconcileConfirmedSent {
                    delivery_artifact_id: art_id,
                    actor: "travis".into(),
                    note: "read-only connector verified sent".into(),
                },
                now,
            ) {
                self.drafts.insert(draft_id, tr.draft);
            }
        } else if let Ok(tr) = transition_draft(
            &cur,
            DraftCommand::ReconcileConfirmedNotSent {
                actor: "travis".into(),
                note: "read-only connector confirmed absent".into(),
            },
            now,
        ) {
            self.pending_challenges
                .retain(|_, c| c.draft_id != draft_id);
            self.drafts.insert(draft_id, tr.draft);
        }
    }

    fn act_reject_or_cancel(&mut self, draft_idx: usize, is_reject: bool) {
        let Some(draft_id) = self.pick_draft_id(draft_idx) else {
            return;
        };
        let Some(cur) = self.drafts.get(&draft_id).cloned() else {
            return;
        };
        let cmd = if is_reject {
            DraftCommand::Reject {
                actor: "travis".into(),
                reason: "not needed".into(),
            }
        } else {
            DraftCommand::Cancel {
                actor: "assistant".into(),
                reason: "superseded".into(),
            }
        };
        if let Ok(tr) = transition_draft(&cur, cmd, self.clock.now()) {
            self.pending_challenges
                .retain(|_, c| c.draft_id != draft_id);
            self.drafts.insert(draft_id, tr.draft);
        }
    }

    fn act_expire_due(&mut self) {
        let now = self.clock.now();
        let ids: Vec<String> = self.drafts.keys().cloned().collect();
        for id in ids {
            if let Some(cur) = self.drafts.get(&id).cloned() {
                if cur.state == DraftState::PendingReview && now >= cur.expires_at {
                    if let Ok(tr) = transition_draft(&cur, DraftCommand::Expire, now) {
                        self.pending_challenges.retain(|_, c| c.draft_id != id);
                        self.drafts.insert(id, tr.draft);
                    }
                }
            }
        }
    }

    fn mint_receipt(
        &mut self,
        draft: &DraftAggregate,
        now: std::time::SystemTime,
    ) -> EvidenceArtifact {
        let artifact_id = self.ids.next_protocol_id("art").unwrap();
        let event_id = self.ids.next_protocol_id("evt").unwrap();
        let command = format!("{}:{}", draft.connector.as_str(), draft.action_kind);
        let argv = vec![
            draft.connector.as_str().to_string(),
            draft.action_kind.clone(),
            draft.draft_id.clone(),
            format!("r{}", draft.revision),
        ];
        let stdout_sha256 = sha256_hex(draft.payload_sha256.as_bytes());
        let stderr_sha256 = sha256_hex(b"");
        let receipt_sha256 = compute_evidence_receipt_sha256(
            &artifact_id,
            "",
            EvidenceArtifactKind::ExternalDelivery,
            "",
            &command,
            &argv,
            0,
            true,
            &stdout_sha256,
            &stderr_sha256,
        )
        .unwrap();
        EvidenceArtifact {
            artifact_id,
            task_id: String::new(),
            kind: EvidenceArtifactKind::ExternalDelivery,
            gate_name: format!("draft:{}", draft.draft_id),
            head_sha: String::new(),
            command,
            argv,
            exit_code: 0,
            passed: true,
            stdout_sha256,
            stderr_sha256,
            output_snippet: "sim delivered".into(),
            duration_ms: 5,
            actor: "qm-desk".into(),
            review_round: None,
            cwd: String::new(),
            receipt_sha256,
            event_id,
            recorded_at: format_system_time_rfc3339(now),
        }
    }

    /// Asserts hard invariants I1 and I2 after every simulation step.
    pub fn assert_invariants(&self) -> Result<(), String> {
        // I1a: Zero admitter deliveries ever.
        if self.admitter_deliveries != 0 {
            return Err("I1 violation: admitter delivery recorded".into());
        }

        // I1b: Every draft in Approved/Sending/Sent has valid approval bound to exact payload_sha256.
        for (id, d) in &self.drafts {
            if d.risk_class.is_forbidden() {
                return Err(format!("I1 violation: class 9 draft {id} entered store"));
            }
            if matches!(
                d.state,
                DraftState::Approved | DraftState::Sending | DraftState::Sent
            ) {
                if d.approved_at.is_none() {
                    return Err(format!(
                        "I1 violation: draft {id} in state {} has approved_at=None",
                        d.state
                    ));
                }
                if d.approved_digest != d.payload_sha256 {
                    return Err(format!(
                        "I1 violation: draft {id} in state {} has approved_digest != payload_sha256",
                        d.state
                    ));
                }
            }
            if d.state == DraftState::Sent {
                let Some(art_id) = &d.delivery_artifact_id else {
                    return Err(format!("I1 violation: Sent draft {id} missing receipt"));
                };
                let Some(art) = self.receipts.get(art_id) else {
                    return Err(format!(
                        "I1 violation: Sent draft {id} references unknown {art_id}"
                    ));
                };
                if !verify_evidence_artifact_receipt(art).unwrap_or(false) {
                    return Err(format!(
                        "I1 violation: receipt {art_id} failed SHA-256 verification"
                    ));
                }
            }
            if d.state == DraftState::PendingReview
                && (d.approved_at.is_some() || !d.approved_digest.is_empty())
            {
                return Err(format!(
                    "I1 violation: PendingReview draft {id} retained stale approval fields"
                ));
            }
        }

        // I1c: Every external delivery had Operator approval, matching digest, and passkey when required.
        for del in &self.external_deliveries {
            if del.risk_class.is_forbidden() {
                return Err("I1 violation: class 9 external delivery".into());
            }
            if del.approved_by_role != SessionRole::Operator {
                return Err(format!(
                    "I1 violation: external delivery for {} approved by non-operator {:?}",
                    del.draft_id, del.approved_by_role
                ));
            }
            if del.approved_digest_at_send != del.payload_sha256 {
                return Err(format!(
                    "I1 violation: external delivery for {} had mismatched digest",
                    del.draft_id
                ));
            }
            if self.policy_engine.passkey_policy.requires_passkey(
                del.risk_class,
                del.connector,
                &del.action_kind,
            ) && !del.passkey_verified
            {
                return Err(format!(
                    "I1 violation: high-risk external delivery for {} bypassed passkey",
                    del.draft_id
                ));
            }
        }

        // I2: No (draft_id, revision) ever hits the external connector more than once!
        for ((id, rev), count) in &self.send_attempts_per_rev {
            if *count > 1 {
                return Err(format!(
                    "I2 violation: draft {id} revision {rev} attempted external send {count} times (blind retry)"
                ));
            }
        }

        Ok(())
    }
}
