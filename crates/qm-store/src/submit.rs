//! Typed task submissions (`qm.task_submissions`), structured evidence
//! artifacts (`qm.evidence_artifacts`), and hashed per-dispatch session token
//! verification (`qm.task_dispatches.session_token_hash`).

use std::time::SystemTime;

use qm_core::{
    authorize_submit_with_session, compute_evidence_receipt_sha256, criteria_digest,
    enumerate_criteria, evaluation_context_digest, extract_evidence_pointers,
    format_system_time_rfc3339, hash_session_token, is_valid_artifact_id, require_head_sha,
    require_task_id, truncate_snippet, truncate_to_micros, DispatchSession, DomainError,
    EvidenceArtifact, EvidenceArtifactKind, EvidencePointers, RecordEvidenceArtifactInput,
    SessionRole, SubmitTaskInput, TaskNote, TaskSubmission, EVENT_COMMAND_RECEIPT,
    EVENT_EXTERNAL_DELIVERY, EVENT_REVIEW_GATE_FAILED, EVENT_REVIEW_GATE_PASSED,
    EVENT_TASK_SUBMITTED, EVENT_WATCH_PROBE, MAX_ARTIFACT_SNIPPET_BYTES,
};
use serde_json::json;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_with_id_tx, WriteStore};

impl Store {
    /// Returns the latest typed submission for `task_id`, if any.
    pub async fn latest_submission(
        &self,
        task_id: &str,
    ) -> Result<Option<TaskSubmission>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin latest_submission transaction",
                source,
            })?;
        let sub = load_latest_submission_tx(&tx, &task_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit latest_submission transaction",
            source,
        })?;
        Ok(sub)
    }

    /// Lists recorded evidence artifacts for `task_id` (newest first), optionally
    /// filtered by `head_sha`.
    pub async fn list_evidence_artifacts(
        &self,
        task_id: &str,
        head_sha: Option<&str>,
        limit: i64,
    ) -> Result<Vec<EvidenceArtifact>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_evidence_artifacts transaction",
                source,
            })?;
        let artifacts = load_evidence_artifacts_tx(&tx, &task_id, head_sha, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_evidence_artifacts transaction",
            source,
        })?;
        Ok(artifacts)
    }

    /// Reads one evidence artifact by its `art-<12 hex>` identifier.
    pub async fn get_evidence_artifact(
        &self,
        artifact_id: &str,
    ) -> Result<EvidenceArtifact, StoreError> {
        let artifact_id = require_artifact_id(artifact_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_evidence_artifact transaction",
                source,
            })?;
        let art = load_evidence_artifact_by_id_tx(&tx, &artifact_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_evidence_artifact transaction",
            source,
        })?;
        art.ok_or_else(|| StoreError::NotFound(format!("evidence artifact {artifact_id}")))
    }

    /// Resolves a raw `QM_SESSION_TOKEN` by looking up its SHA-256 hash in
    /// `qm.task_dispatches`. Returns `Ok(None)` if no row matches.
    pub async fn resolve_session_token(
        &self,
        raw_token: &str,
    ) -> Result<Option<DispatchSession>, StoreError> {
        let trimmed = raw_token.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin resolve_session_token transaction",
                source,
            })?;
        let sess = lookup_session_token_tx(&tx, trimmed).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit resolve_session_token transaction",
            source,
        })?;
        Ok(sess)
    }
}

impl WriteStore {
    /// Returns the latest typed submission for `task_id`, if any.
    pub async fn latest_submission(
        &self,
        task_id: &str,
    ) -> Result<Option<TaskSubmission>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin latest_submission transaction",
                source,
            })?;
        let sub = load_latest_submission_tx(&tx, &task_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit latest_submission transaction",
            source,
        })?;
        Ok(sub)
    }

    /// Lists recorded evidence artifacts for `task_id` (newest first).
    pub async fn list_evidence_artifacts(
        &self,
        task_id: &str,
        head_sha: Option<&str>,
        limit: i64,
    ) -> Result<Vec<EvidenceArtifact>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_evidence_artifacts transaction",
                source,
            })?;
        let artifacts = load_evidence_artifacts_tx(&tx, &task_id, head_sha, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_evidence_artifacts transaction",
            source,
        })?;
        Ok(artifacts)
    }

    /// Reads one evidence artifact by its `art-<12 hex>` identifier.
    pub async fn get_evidence_artifact(
        &self,
        artifact_id: &str,
    ) -> Result<EvidenceArtifact, StoreError> {
        let artifact_id = require_artifact_id(artifact_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_evidence_artifact transaction",
                source,
            })?;
        let art = load_evidence_artifact_by_id_tx(&tx, &artifact_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_evidence_artifact transaction",
            source,
        })?;
        art.ok_or_else(|| StoreError::NotFound(format!("evidence artifact {artifact_id}")))
    }

    /// Resolves a raw `QM_SESSION_TOKEN` by looking up its SHA-256 hash.
    pub async fn resolve_session_token(
        &self,
        raw_token: &str,
    ) -> Result<Option<DispatchSession>, StoreError> {
        let trimmed = raw_token.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin resolve_session_token transaction",
                source,
            })?;
        let sess = lookup_session_token_tx(&tx, trimmed).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit resolve_session_token transaction",
            source,
        })?;
        Ok(sess)
    }

    /// Records a first-class typed task submission (`quartermaster submit`) in
    /// `qm.task_submissions` + `task.submitted` event without polluting
    /// `qm.task_notes`.
    pub async fn submit_task(&self, input: &SubmitTaskInput) -> Result<TaskSubmission, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let head_sha = require_head_sha(&input.head_sha)?;
        let summary = input.summary.trim();
        if summary.is_empty() {
            return Err(
                DomainError::InvalidInput("submission summary is required".to_string()).into(),
            );
        }
        let actor = input.actor.trim();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("actor is required".to_string()).into());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin submit_task transaction",
                source,
            })?;

        let session = resolve_required_session_tx(&tx, input.session_token.as_deref()).await?;
        authorize_submit_with_session(&task_id, session.as_ref())
            .map_err(|e| StoreError::NotAuthorized(e.to_string()))?;

        let task_row = tx
            .query_opt(
                "SELECT title, status, description, acceptance_criteria, claim_fencing \
                 FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for submit_task",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };

        let title: String = task_row.get(0);
        let status: String = task_row.get(1);
        let description: String = task_row.get(2);
        let acceptance_criteria: String = task_row.get(3);
        let claim_fencing: i64 = task_row.get(4);

        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot submit closed task {task_id}"
            )));
        }

        let note_rows = tx
            .query(
                "SELECT id, seq, actor, body, created_at \
                 FROM qm.task_notes \
                 WHERE task_id = $1 \
                 ORDER BY seq ASC, id ASC",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read task notes for submission context digest",
                source,
            })?;
        let notes: Vec<TaskNote> = note_rows
            .into_iter()
            .map(|r| {
                let ts: SystemTime = r.get(4);
                TaskNote {
                    id: r.get(0),
                    seq: r.get(1),
                    actor: r.get(2),
                    body: r.get(3),
                    created_at: format_system_time_rfc3339(ts),
                }
            })
            .collect();

        let criteria = enumerate_criteria(&acceptance_criteria);
        let crit_digest = criteria_digest(&criteria)?;
        let ptrs = load_evidence_pointers_tx(&tx, &task_id, &notes).await?;
        let ctx_digest = evaluation_context_digest(&title, &description, &criteria, &ptrs)?;

        let submission_id = self.next_protocol_id("sub")?;
        let event_id = self.next_protocol_id("evt")?;
        let effective_actor = session
            .as_ref()
            .filter(|s| s.role == SessionRole::Worker && !s.actor.trim().is_empty())
            .map(|s| s.actor.as_str())
            .unwrap_or(actor);

        let payload = json!({
            "submission_id": submission_id,
            "head_sha": head_sha,
            "summary": summary,
            "criteria_digest": crit_digest,
            "context_digest": ctx_digest,
            "claim_fencing": claim_fencing,
        });

        let event_seq = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_TASK_SUBMITTED,
            "task",
            &task_id,
            effective_actor,
            &payload,
            now,
        )
        .await?;

        tx.execute(
            "INSERT INTO qm.task_submissions ( \
                 submission_id, task_id, submitted_by, head_sha, summary, \
                 criteria_digest, context_digest, claim_fencing, event_id, event_seq, submitted_at \
             ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
            &[
                &submission_id,
                &task_id,
                &effective_actor,
                &head_sha,
                &summary,
                &crit_digest,
                &ctx_digest,
                &claim_fencing,
                &event_id,
                &event_seq,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.task_submissions row",
            source,
        })?;

        tx.execute(
            "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch task updated_at after submission",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit submit_task transaction",
            source,
        })?;

        Ok(TaskSubmission {
            submission_id,
            task_id,
            submitted_by: effective_actor.to_string(),
            head_sha,
            summary: summary.to_string(),
            criteria_digest: crit_digest,
            context_digest: ctx_digest,
            claim_fencing,
            event_id,
            submitted_at: format_system_time_rfc3339(now),
        })
    }

    /// Records a structured evidence artifact (deterministic pre-review
    /// conformance gate result or command receipt) into `qm.evidence_artifacts`
    /// + canonical event (`review.gate_passed` / `review.gate_failed`).
    pub async fn record_evidence_artifact(
        &self,
        input: &RecordEvidenceArtifactInput,
    ) -> Result<EvidenceArtifact, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let command = input.command.trim();
        if command.is_empty() {
            return Err(
                DomainError::InvalidInput("artifact command is required".to_string()).into(),
            );
        }
        let head_sha = if input.head_sha.trim().is_empty() {
            String::new()
        } else {
            require_head_sha(&input.head_sha)?
        };
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let actor = input.actor.trim();
        let gate_name = input.gate_name.trim();
        let snippet = truncate_snippet(&input.output_snippet, MAX_ARTIFACT_SNIPPET_BYTES);
        let duration_ms = input.duration_ms.max(0);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_evidence_artifact transaction",
                source,
            })?;

        let exists = tx
            .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&task_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "verify task exists for evidence artifact",
                source,
            })?;
        if exists.is_none() {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        }

        let artifact_id = self.next_protocol_id("art")?;
        let event_id = self.next_protocol_id("evt")?;
        let event_kind = match input.kind {
            EvidenceArtifactKind::CommandReceipt => EVENT_COMMAND_RECEIPT,
            EvidenceArtifactKind::ReviewGate => {
                if input.passed {
                    EVENT_REVIEW_GATE_PASSED
                } else {
                    EVENT_REVIEW_GATE_FAILED
                }
            }
            EvidenceArtifactKind::ExternalDelivery => EVENT_EXTERNAL_DELIVERY,
            EvidenceArtifactKind::WatchProbe => EVENT_WATCH_PROBE,
        };
        let cwd = input.cwd.trim();
        let receipt_sha256 = compute_evidence_receipt_sha256(
            &artifact_id,
            &task_id,
            input.kind,
            &head_sha,
            command,
            &input.argv,
            input.exit_code,
            input.passed,
            &input.stdout_sha256,
            &input.stderr_sha256,
        )?;

        let payload = json!({
            "artifact_id": artifact_id,
            "kind": input.kind.as_str(),
            "gate_name": gate_name,
            "head_sha": head_sha,
            "command": command,
            "argv": input.argv,
            "exit_code": input.exit_code,
            "passed": input.passed,
            "stdout_sha256": input.stdout_sha256,
            "stderr_sha256": input.stderr_sha256,
            "receipt_sha256": receipt_sha256,
            "cwd": cwd,
            "duration_ms": duration_ms,
            "review_round": input.review_round,
        });

        let _ = append_event_with_id_tx(
            &tx, &event_id, event_kind, "task", &task_id, actor, &payload, now,
        )
        .await?;

        let argv_text = serde_json::to_string(&input.argv).unwrap_or_else(|_| "[]".to_string());
        let kind_str = input.kind.as_str();
        tx.execute(
            "INSERT INTO qm.evidence_artifacts ( \
                 artifact_id, task_id, kind, gate_name, head_sha, command, \
                 argv_json, exit_code, passed, stdout_sha256, stderr_sha256, \
                 output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                 event_id, recorded_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, \
                 $7::text::jsonb, $8, $9, $10, $11, \
                 $12, $13, $14, $15, $16, $17, \
                 $18, $19 \
             )",
            &[
                &artifact_id,
                &task_id,
                &kind_str,
                &gate_name,
                &head_sha,
                &command,
                &argv_text,
                &input.exit_code,
                &input.passed,
                &input.stdout_sha256,
                &input.stderr_sha256,
                &snippet,
                &duration_ms,
                &actor,
                &input.review_round,
                &cwd,
                &receipt_sha256,
                &event_id,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.evidence_artifacts row",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_evidence_artifact transaction",
            source,
        })?;

        Ok(EvidenceArtifact {
            artifact_id,
            task_id,
            kind: input.kind,
            gate_name: gate_name.to_string(),
            head_sha,
            command: command.to_string(),
            argv: input.argv.clone(),
            exit_code: input.exit_code,
            passed: input.passed,
            stdout_sha256: input.stdout_sha256.clone(),
            stderr_sha256: input.stderr_sha256.clone(),
            output_snippet: snippet,
            duration_ms,
            actor: actor.to_string(),
            review_round: input.review_round,
            cwd: cwd.to_string(),
            receipt_sha256,
            event_id,
            recorded_at: format_system_time_rfc3339(now),
        })
    }
}

/// Fail-closed session token resolver for write transactions:
/// - `None` or whitespace-only -> `Ok(None)` (local operator session).
/// - Non-empty token -> hashes with SHA-256 and looks up `qm.task_dispatches`.
///   Returns `Err(StoreError::NotAuthorized)` if unknown or if its dispatch is
///   not active/launching (e.g. failed/detached/cleaned).
pub(crate) async fn resolve_required_session_tx(
    tx: &Transaction<'_>,
    raw_token: Option<&str>,
) -> Result<Option<DispatchSession>, StoreError> {
    let Some(token) = raw_token.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    let Some(sess) = lookup_session_token_tx(tx, token).await? else {
        return Err(StoreError::NotAuthorized(
            "invalid or unknown QM_SESSION_TOKEN".to_string(),
        ));
    };
    if !sess.is_live() {
        return Err(StoreError::NotAuthorized(format!(
            "QM_SESSION_TOKEN for dispatch {} is no longer active (state={})",
            sess.dispatch_event_id, sess.state
        )));
    }
    Ok(Some(sess))
}

pub(crate) async fn lookup_session_token_tx(
    tx: &Transaction<'_>,
    raw_token: &str,
) -> Result<Option<DispatchSession>, StoreError> {
    let hash = hash_session_token(raw_token);
    let row = tx
        .query_opt(
            "SELECT event_id, task_id, session_role, actor, claim_fencing, \
                    session_review_round, state \
             FROM qm.task_dispatches \
             WHERE session_token_hash = $1",
            &[&hash],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "resolve hashed session token",
            source,
        })?;
    let Some(row) = row else {
        // Fallback: check speculative multi-candidate worker sessions (`qm.candidates`).
        let cand = tx
            .query_opt(
                "SELECT c.candidate_id, c.task_id, c.agent_kind, c.state, t.claim_fencing \
                 FROM qm.candidates c \
                 JOIN qm.tasks t ON t.id = c.task_id \
                 WHERE c.session_token_hash = $1",
                &[&hash],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "resolve candidate hashed session token",
                source,
            })?;
        let Some(cand) = cand else {
            return Ok(None);
        };
        let cand_state: String = cand.get(3);
        let mapped_state = match cand_state.as_str() {
            "launching" => "launching",
            "running" | "gate_passed" | "winner" => "active",
            _ => "detached",
        };
        return Ok(Some(DispatchSession {
            dispatch_event_id: cand.get(0),
            task_id: cand.get(1),
            role: SessionRole::Worker,
            actor: cand.get(2),
            claim_fencing: cand.get(4),
            review_round: None,
            state: mapped_state.to_string(),
        }));
    };
    let role_raw: String = row.get(2);
    let role = if role_raw.is_empty() {
        SessionRole::Worker
    } else {
        SessionRole::parse(&role_raw)?
    };
    Ok(Some(DispatchSession {
        dispatch_event_id: row.get(0),
        task_id: row.get(1),
        role,
        actor: row.get(3),
        claim_fencing: row.get(4),
        review_round: row.get(5),
        state: row.get(6),
    }))
}

pub(crate) async fn load_latest_submission_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<TaskSubmission>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT submission_id, task_id, submitted_by, head_sha, summary, \
                    criteria_digest, context_digest, claim_fencing, event_id, submitted_at \
             FROM qm.task_submissions \
             WHERE task_id = $1 \
             ORDER BY event_seq DESC \
             LIMIT 1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load latest task submission",
            source,
        })?;
    Ok(row.map(|r| scan_submission_row(&r)))
}

fn require_artifact_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_artifact_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "evidence artifact id {trimmed:?} must match ^art-[0-9a-f]{{12}}$"
        )));
    }
    Ok(trimmed.to_string())
}

/// Extracts evidence pointers from `notes` and augments them with recorded
/// `command_receipt` artifact IDs for `task_id` (ordered deterministically) so
/// `evaluation_context_digest` binds to command receipts identically across
/// `prime`, `submit`, `close`, `verdicts`, and `catchup`.
pub(crate) async fn load_evidence_pointers_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    notes: &[TaskNote],
) -> Result<EvidencePointers, StoreError> {
    let mut ptrs = extract_evidence_pointers(notes);
    let rows = tx
        .query(
            "SELECT artifact_id FROM qm.evidence_artifacts \
             WHERE task_id = $1 AND kind = 'command_receipt' \
             ORDER BY recorded_at ASC, artifact_id ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load command receipt IDs for evidence pointers",
            source,
        })?;
    ptrs.artifact_ids = rows.into_iter().map(|r| r.get(0)).collect();
    Ok(ptrs)
}

pub(crate) async fn load_evidence_artifact_by_id_tx(
    tx: &Transaction<'_>,
    artifact_id: &str,
) -> Result<Option<EvidenceArtifact>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT artifact_id, task_id, kind, gate_name, head_sha, command, \
                    argv_json::text, exit_code, passed, stdout_sha256, stderr_sha256, \
                    output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                    event_id, recorded_at \
             FROM qm.evidence_artifacts \
             WHERE artifact_id = $1",
            &[&artifact_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load evidence artifact by id",
            source,
        })?;
    row.as_ref().map(scan_artifact_row).transpose()
}

pub(crate) async fn load_evidence_artifacts_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    head_sha: Option<&str>,
    limit: i64,
) -> Result<Vec<EvidenceArtifact>, StoreError> {
    let rows = if let Some(sha) = head_sha.map(str::trim).filter(|s| !s.is_empty()) {
        let sha_lower = sha.to_ascii_lowercase();
        tx.query(
            "SELECT artifact_id, task_id, kind, gate_name, head_sha, command, \
                    argv_json::text, exit_code, passed, stdout_sha256, stderr_sha256, \
                    output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                    event_id, recorded_at \
             FROM qm.evidence_artifacts \
             WHERE task_id = $1 AND head_sha = $2 \
             ORDER BY recorded_at DESC, artifact_id DESC \
             LIMIT $3",
            &[&task_id, &sha_lower, &limit],
        )
        .await
    } else {
        tx.query(
            "SELECT artifact_id, task_id, kind, gate_name, head_sha, command, \
                    argv_json::text, exit_code, passed, stdout_sha256, stderr_sha256, \
                    output_snippet, duration_ms, actor, review_round, cwd, receipt_sha256, \
                    event_id, recorded_at \
             FROM qm.evidence_artifacts \
             WHERE task_id = $1 \
             ORDER BY recorded_at DESC, artifact_id DESC \
             LIMIT $2",
            &[&task_id, &limit],
        )
        .await
    }
    .map_err(|source| StoreError::Query {
        context: "load evidence artifacts",
        source,
    })?;

    rows.iter().map(scan_artifact_row).collect()
}

fn scan_submission_row(row: &Row) -> TaskSubmission {
    let submitted_at: SystemTime = row.get(9);
    TaskSubmission {
        submission_id: row.get(0),
        task_id: row.get(1),
        submitted_by: row.get(2),
        head_sha: row.get(3),
        summary: row.get(4),
        criteria_digest: row.get(5),
        context_digest: row.get(6),
        claim_fencing: row.get(7),
        event_id: row.get(8),
        submitted_at: format_system_time_rfc3339(submitted_at),
    }
}

fn scan_artifact_row(row: &Row) -> Result<EvidenceArtifact, StoreError> {
    let kind_raw: String = row.get(2);
    let kind = EvidenceArtifactKind::parse(&kind_raw)?;
    let argv_raw: String = row.get(6);
    let argv: Vec<String> = serde_json::from_str(&argv_raw).unwrap_or_default();
    let recorded_at: SystemTime = row.get(18);
    let task_id: Option<String> = row.get(1);
    Ok(EvidenceArtifact {
        artifact_id: row.get(0),
        task_id: task_id.unwrap_or_default(),
        kind,
        gate_name: row.get(3),
        head_sha: row.get(4),
        command: row.get(5),
        argv,
        exit_code: row.get(7),
        passed: row.get(8),
        stdout_sha256: row.get(9),
        stderr_sha256: row.get(10),
        output_snippet: row.get(11),
        duration_ms: row.get(12),
        actor: row.get(13),
        review_round: row.get(14),
        cwd: row.get(15),
        receipt_sha256: row.get(16),
        event_id: row.get(17),
        recorded_at: format_system_time_rfc3339(recorded_at),
    })
}
