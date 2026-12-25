use std::time::{Duration, SystemTime};

use qm_core::{
    advisory_lock_id, criteria_digest, enumerate_criteria, evaluation_context_digest,
    extract_evidence_pointers, format_dispatch_attach_note, format_dispatch_failed_note,
    format_dispatch_note, format_system_time_rfc3339, require_task_id, sort_prime_dependencies,
    truncate_to_micros, validate_claim_ttl, ActiveDispatch, AttachDispatchResult, ClaimTaskInput,
    DispatchFailureRecord, DispatchMode, DispatchRecord, DispatchRetrySummary, DomainError,
    PrimeData, PrimeDependency, RecordDispatchAttachInput, RecordDispatchFailureInput,
    RecordDispatchInput, TaskClaim, TaskDetail, TaskHold, TaskNote, TaskRelationSummary,
    WorkerIdentity, DEFAULT_PRIME_CHILDREN_LIMIT, DEP_BLOCKS, EVENT_TASK_DISPATCHED,
    EVENT_TASK_DISPATCH_ATTACHED, EVENT_TASK_DISPATCH_FAILED,
};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Transaction};

use crate::close::load_task_detail_verification_tx;
use crate::error::{AlreadyClaimedInfo, StoreError};
use crate::messages::{load_prime_sibling_inbox_tx, settle_overdue_messages_tx};
use crate::projections::{
    insert_failed_dispatch_tx, normalize_worktree_path, scan_dispatch_projection_row,
    upsert_active_dispatch_tx, UpsertDispatchProjection,
};
use crate::review::load_review_loop_tx;
use crate::store::{fetch_task_detail, Store};
use crate::write::{append_event_tx, append_event_with_seq_tx, WriteStore};

/// Non-mutating eligibility snapshot returned by [`WriteStore::preflight_dispatch`].
#[derive(Debug, Clone)]
pub struct DispatchPreflight {
    pub task: TaskDetail,
    pub latest_dispatch: Option<DispatchRecord>,
    pub already_claimed_by_actor: bool,
}

/// Result of atomically claiming a task for dispatch via [`WriteStore::claim_for_dispatch`].
#[derive(Debug, Clone)]
pub struct DispatchClaimResult {
    pub task: TaskDetail,
    pub fencing: i64,
    /// True when this dispatch acquired a fresh claim (incrementing `claim_fencing`),
    /// so a downstream launch failure can safely roll back with `unclaim_task`.
    pub acquired_new_claim: bool,
}

/// Summary extracted from a task's latest `task.dispatch_failed` event so
/// `dispatch --attach` can correlate recovery with a prior failed dispatch.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DispatchFailureSummary {
    pub event_id: String,
    pub agent_name: String,
    pub agent_kind: String,
    pub model: Option<String>,
    pub workspace_id: String,
    pub pane_id: String,
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub branch: String,
    pub claim_fencing: i64,
}

impl Store {
    /// Loads the complete read-only priming snapshot for `id` in one
    /// `READ ONLY` `REPEATABLE READ` transaction, using the exact Phase 3
    /// criteria enumeration, evidence-pointer extraction, and context digest.
    pub async fn task_prime_data(
        &self,
        id: &str,
        notes_limit: i64,
        worker_task_env: Option<&str>,
    ) -> Result<PrimeData, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_prime_data(&mut client, id, notes_limit, worker_task_env).await
    }

    /// Resolves the latest recorded `task.dispatched` event for `task_id`.
    /// Returns [`StoreError::TaskNotFound`] when `task_id` does not exist.
    pub async fn latest_dispatch(
        &self,
        task_id: &str,
    ) -> Result<Option<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_dispatch(&mut client, task_id, None).await
    }

    /// Resolves the latest recorded `task.dispatched` event of a specific mode
    /// (`Work` or `Verify`) for `task_id`.
    pub async fn latest_dispatch_by_mode(
        &self,
        task_id: &str,
        mode: DispatchMode,
    ) -> Result<Option<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_dispatch(&mut client, task_id, Some(mode)).await
    }
}

impl WriteStore {
    /// Read-only prime snapshot helper for callers that already hold a [`WriteStore`].
    pub async fn task_prime_data(
        &self,
        id: &str,
        notes_limit: i64,
        worker_task_env: Option<&str>,
    ) -> Result<PrimeData, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_task_prime_data(&mut client, id, notes_limit, worker_task_env).await
    }

    /// Resolves the latest recorded `task.dispatched` event for `task_id`.
    pub async fn latest_dispatch(
        &self,
        task_id: &str,
    ) -> Result<Option<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_dispatch(&mut client, task_id, None).await
    }

    /// Resolves the latest recorded `task.dispatched` event of a specific mode
    /// (`Work` or `Verify`) for `task_id`.
    pub async fn latest_dispatch_by_mode(
        &self,
        task_id: &str,
        mode: DispatchMode,
    ) -> Result<Option<DispatchRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_latest_dispatch(&mut client, task_id, Some(mode)).await
    }

    /// Checks whether `task_id` is eligible for dispatch (not closed, not
    /// actively held, no unfinished `blocks` dependencies, and not actively
    /// claimed by another actor) without mutating the store.
    pub async fn preflight_dispatch(
        &self,
        task_id: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<DispatchPreflight, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let actor = actor.trim();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("dispatch actor is required".to_string()).into());
        }
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin preflight_dispatch transaction",
                source,
            })?;

        let state = check_dispatch_eligibility_tx(&tx, &task_id, actor, now, false).await?;
        let latest_dispatch = load_latest_dispatch_tx(&tx, &task_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit preflight_dispatch transaction",
            source,
        })?;

        let task = fetch_task_detail(&mut client, &task_id, 20).await?;
        Ok(DispatchPreflight {
            task,
            latest_dispatch,
            already_claimed_by_actor: state.is_actively_claimed && state.current_holder == actor,
        })
    }

    /// Atomically verifies dispatch eligibility (`FOR UPDATE`) and claims
    /// `task_id` using Phase 2 fenced claim semantics.
    ///
    /// Refuses tasks that are closed, actively held, blocked by unfinished
    /// local `blocks` dependencies, or actively claimed by someone else.
    pub async fn claim_for_dispatch(
        &self,
        input: &ClaimTaskInput,
    ) -> Result<DispatchClaimResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("claim actor is required".to_string()).into());
        }
        if let Some(ttl) = input.ttl_seconds {
            validate_claim_ttl(ttl)?;
        }

        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let expires_at = input
            .ttl_seconds
            .map(|secs| truncate_to_micros(now + Duration::from_secs(secs as u64)));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin claim_for_dispatch transaction",
                source,
            })?;

        let state = check_dispatch_eligibility_tx(&tx, &task_id, actor, now, true).await?;
        let acquired_new_claim = !(state.is_actively_claimed && state.current_holder == actor);
        let new_fencing = if acquired_new_claim {
            state.current_fencing + 1
        } else {
            state.current_fencing
        };
        let new_status = if state.current_status == "open" {
            "in_progress"
        } else {
            state.current_status.as_str()
        };

        tx.execute(
            "UPDATE qm.tasks \
             SET claimed_by = $2, claim_fencing = $3, claimed_at = $4, \
                 claim_expires_at = $5, status = $6, updated_at = $4 \
             WHERE id = $1",
            &[
                &task_id,
                &actor,
                &new_fencing,
                &now,
                &expires_at,
                &new_status,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update task claim for dispatch",
            source,
        })?;

        append_event_tx(
            &tx,
            "task.claimed",
            "task",
            &task_id,
            actor,
            &json!({
                "claimed_by": actor,
                "fencing": new_fencing,
                "expires_at": expires_at.map(format_system_time_rfc3339),
                "previous_holder": if state.current_holder.is_empty() { Value::Null } else { Value::String(state.current_holder) },
                "previous_status": state.current_status,
                "status": new_status,
                "source": "dispatch",
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit claim_for_dispatch transaction",
            source,
        })?;

        let task = fetch_task_detail(&mut client, &task_id, 20).await?;
        Ok(DispatchClaimResult {
            task,
            fencing: new_fencing,
            acquired_new_claim,
        })
    }

    /// Atomically records a Herdr dispatch on `task_id`: appends a
    /// `task.dispatched` event in `qm.events` and a `DISPATCH:` note in
    /// `qm.task_notes` naming the workspace, pane, worktree, and branch.
    pub async fn record_dispatch(
        &self,
        input: &RecordDispatchInput,
    ) -> Result<DispatchRecord, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        let agent_name = input.agent_name.trim();
        let agent_kind = input.agent_kind.trim();
        let workspace_id = input.workspace_id.trim();
        let pane_id = input.pane_id.trim();
        let worktree_path = input.worktree_path.trim();
        let branch = input.branch.trim();
        if agent_name.is_empty()
            || agent_kind.is_empty()
            || workspace_id.is_empty()
            || pane_id.is_empty()
            || worktree_path.is_empty()
        {
            return Err(DomainError::InvalidInput(
                "record_dispatch requires non-empty agent_name, agent_kind, workspace_id, pane_id, and worktree_path"
                    .to_string(),
            )
            .into());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let dispatched_at = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_dispatch transaction",
                source,
            })?;

        // Match add_note / close.rs lock ordering: task_notes advisory lock first.
        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for dispatch",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for record_dispatch",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let status: String = task_row.get(0);
        if status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot record dispatch on closed task {task_id}"
            )));
        }

        let payload = build_dispatch_event_payload(
            agent_name,
            agent_kind,
            input.model.as_deref(),
            input.mode,
            workspace_id,
            pane_id,
            input.tab_id.as_deref(),
            worktree_path,
            branch,
            input.claim_fencing,
            &input.retries,
        );

        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_DISPATCHED,
            "task",
            &task_id,
            actor,
            &payload,
            now,
        )
        .await?;

        let model_opt = input
            .model
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let tab_opt = input
            .tab_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        upsert_active_dispatch_tx(
            &tx,
            UpsertDispatchProjection {
                event_id: &event_id,
                event_seq,
                task_id: &task_id,
                mode: input.mode,
                actor,
                agent_name,
                agent_kind,
                model: model_opt,
                workspace_id,
                pane_id,
                tab_id: tab_opt,
                worktree_path,
                branch,
                claim_fencing: input.claim_fencing,
                retries: &input.retries,
                dispatched_at: now,
            },
        )
        .await?;

        let note_body = format_dispatch_note(input);
        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq for dispatch",
                source,
            })?
            .get(0);

        let note_row = tx
            .query_one(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 RETURNING id, seq",
                &[&task_id, &next_seq, &actor, &note_body, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert dispatch task note",
                source,
            })?;
        let note_id: i64 = note_row.get(0);
        let note_seq: i32 = note_row.get(1);

        append_event_tx(
            &tx,
            "task.note_added",
            "task",
            &task_id,
            actor,
            &json!({
                "note_id": note_id,
                "seq": note_seq,
            }),
            now,
        )
        .await?;

        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        tx.execute(
            "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch task updated_at after dispatch",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_dispatch transaction",
            source,
        })?;

        Ok(DispatchRecord {
            task_id,
            event_id,
            dispatched_at,
            actor: actor.to_string(),
            agent_name: agent_name.to_string(),
            agent_kind: agent_kind.to_string(),
            model: input
                .model
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string),
            mode: input.mode,
            workspace_id: workspace_id.to_string(),
            pane_id: pane_id.to_string(),
            tab_id: input
                .tab_id
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string),
            worktree_path: worktree_path.to_string(),
            branch: branch.to_string(),
            claim_fencing: input.claim_fencing,
            retries: input.retries.clone(),
        })
    }

    /// Resolves the latest `task.dispatch_failed` event summary for `task_id`,
    /// if any, so `dispatch --attach` can correlate recovery with a failed launch.
    pub async fn latest_dispatch_failure(
        &self,
        task_id: &str,
    ) -> Result<Option<DispatchFailureSummary>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin latest_dispatch_failure transaction",
                source,
            })?;
        let row = tx
            .query_opt(
                "SELECT event_id, agent_name, agent_kind, model, workspace_id, \
                        pane_id, tab_id, worktree_path, branch, claim_fencing \
                 FROM qm.task_dispatches \
                 WHERE task_id = $1 \
                   AND state = 'failed' \
                 ORDER BY event_seq DESC \
                 LIMIT 1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read latest failed dispatch projection",
                source,
            })?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit latest_dispatch_failure transaction",
            source,
        })?;
        let Some(row) = row else {
            return Ok(None);
        };
        Ok(Some(DispatchFailureSummary {
            event_id: row.get(0),
            agent_name: row.get(1),
            agent_kind: row.get(2),
            model: row.get::<_, Option<String>>(3).filter(|s| !s.is_empty()),
            workspace_id: row.get(4),
            pane_id: row.get(5),
            tab_id: row.get::<_, Option<String>>(6).filter(|s| !s.is_empty()),
            worktree_path: row.get(7),
            branch: row.get(8),
            claim_fencing: row.get(9),
        }))
    }

    /// Checks whether any OTHER non-closed task's latest dispatch is already
    /// bound to `pane_id` or `worktree_path`.
    pub async fn find_conflicting_active_dispatch(
        &self,
        task_id: &str,
        pane_id: &str,
        worktree_path: &str,
    ) -> Result<Option<ActiveDispatch>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin find_conflicting_active_dispatch transaction",
                source,
            })?;
        let conflict =
            find_conflicting_active_dispatch_tx(&tx, &task_id, pane_id, worktree_path).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit find_conflicting_active_dispatch transaction",
            source,
        })?;
        Ok(conflict)
    }

    /// Atomically binds an existing Herdr pane and worktree to a task claim
    /// (`dispatch --attach`):
    ///
    /// - Verifies dispatch eligibility (`FOR UPDATE`) and ensures no other
    ///   non-closed task is already bound to the same pane or worktree.
    /// - Preserves an existing active claim held by `actor` (keeping its exact
    ///   `claim_fencing`, and preserving its TTL unless `ttl_seconds` is passed)
    ///   or acquires a fresh claim (bumping `claim_fencing` monotonically and
    ///   moving `open` or `needs_me` -> `in_progress`).
    /// - Writes a `task.dispatched` event with the exact same shape and fields
    ///   as a clean dispatch, tied to the claim's fencing token.
    /// - Writes a linked `task.dispatch_attached` event and a single-line
    ///   `DISPATCH:` note recording the bound pane identity and fence state
    ///   (without introducing evidence pointers that alter `context_digest`).
    pub async fn attach_dispatch(
        &self,
        input: &RecordDispatchAttachInput,
    ) -> Result<AttachDispatchResult, StoreError> {
        let d = &input.dispatch;
        let task_id = require_task_id(&d.task_id, "task id")?;
        let actor = d.actor.trim();
        let agent_name = d.agent_name.trim();
        let agent_kind = d.agent_kind.trim();
        let workspace_id = d.workspace_id.trim();
        let pane_id = d.pane_id.trim();
        let worktree_path = d.worktree_path.trim();
        let branch = d.branch.trim();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("attach actor is required".to_string()).into());
        }
        if agent_name.is_empty()
            || agent_kind.is_empty()
            || workspace_id.is_empty()
            || pane_id.is_empty()
            || worktree_path.is_empty()
        {
            return Err(DomainError::InvalidInput(
                "attach_dispatch requires non-empty agent_name, agent_kind, workspace_id, pane_id, and worktree_path"
                    .to_string(),
            )
            .into());
        }
        if let Some(ttl) = input.ttl_seconds {
            validate_claim_ttl(ttl)?;
        }

        let now = truncate_to_micros(d.now.unwrap_or_else(SystemTime::now));
        let dispatched_at = format_system_time_rfc3339(now);
        let requested_expires_at = input
            .ttl_seconds
            .map(|secs| truncate_to_micros(now + Duration::from_secs(secs as u64)));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin attach_dispatch transaction",
                source,
            })?;

        // Match add_note / record_dispatch lock ordering: task_notes advisory lock first.
        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for dispatch attach",
                source,
            })?;

        let state = check_dispatch_eligibility_tx(&tx, &task_id, actor, now, true).await?;

        if let Some(conflict) =
            find_conflicting_active_dispatch_tx(&tx, &task_id, pane_id, worktree_path).await?
        {
            tx.rollback().await.ok();
            let reason = if conflict.dispatch.pane_id == pane_id {
                format!(
                    "cannot attach task {task_id} to pane {pane_id}: pane {pane_id} is already bound to active task {}",
                    conflict.task_id
                )
            } else {
                format!(
                    "cannot attach task {task_id} to pane {pane_id}: worktree {worktree_path} is already bound to active task {}",
                    conflict.task_id
                )
            };
            return Err(StoreError::Conflict(reason));
        }

        let acquired_new_claim = !(state.is_actively_claimed && state.current_holder == actor);
        let claim_fencing = if acquired_new_claim {
            state.current_fencing + 1
        } else {
            state.current_fencing
        };
        let new_status = if state.current_status == "open" || state.current_status == "needs_me" {
            "in_progress"
        } else {
            state.current_status.as_str()
        };

        if acquired_new_claim {
            tx.execute(
                "UPDATE qm.tasks \
                 SET claimed_by = $2, claim_fencing = $3, claimed_at = $4, \
                     claim_expires_at = $5, status = $6, updated_at = $4 \
                 WHERE id = $1",
                &[
                    &task_id,
                    &actor,
                    &claim_fencing,
                    &now,
                    &requested_expires_at,
                    &new_status,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update task claim for dispatch attach",
                source,
            })?;

            if state.current_status == "needs_me" && new_status == "in_progress" {
                append_event_tx(
                    &tx,
                    "task.status_changed",
                    "task",
                    &task_id,
                    actor,
                    &json!({
                        "from": state.current_status,
                        "to": new_status,
                        "reason": "dispatch_attach",
                    }),
                    now,
                )
                .await?;
            }

            append_event_tx(
                &tx,
                "task.claimed",
                "task",
                &task_id,
                actor,
                &json!({
                    "claimed_by": actor,
                    "fencing": claim_fencing,
                    "expires_at": requested_expires_at.map(format_system_time_rfc3339),
                    "previous_holder": if state.current_holder.is_empty() { Value::Null } else { Value::String(state.current_holder.clone()) },
                    "previous_status": state.current_status,
                    "status": new_status,
                    "source": "dispatch",
                }),
                now,
            )
            .await?;
        } else {
            // Preserve the caller's existing claim fencing (and existing TTL unless
            // an explicit --ttl override was supplied).
            if let Some(exp) = requested_expires_at {
                tx.execute(
                    "UPDATE qm.tasks \
                     SET claim_expires_at = $2, status = $3, updated_at = $4 \
                     WHERE id = $1",
                    &[&task_id, &Some(exp), &new_status, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "refresh existing claim TTL for dispatch attach",
                    source,
                })?;
                if state.current_status != new_status {
                    append_event_tx(
                        &tx,
                        "task.status_changed",
                        "task",
                        &task_id,
                        actor,
                        &json!({
                            "from": state.current_status,
                            "to": new_status,
                            "reason": "dispatch_attach",
                        }),
                        now,
                    )
                    .await?;
                }
                append_event_tx(
                    &tx,
                    "task.claimed",
                    "task",
                    &task_id,
                    actor,
                    &json!({
                        "claimed_by": actor,
                        "fencing": claim_fencing,
                        "expires_at": Some(format_system_time_rfc3339(exp)),
                        "previous_holder": actor,
                        "previous_status": state.current_status,
                        "status": new_status,
                        "source": "dispatch",
                    }),
                    now,
                )
                .await?;
            } else if state.current_status != new_status {
                tx.execute(
                    "UPDATE qm.tasks SET status = $2, updated_at = $3 WHERE id = $1",
                    &[&task_id, &new_status, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "move task in_progress on dispatch attach",
                    source,
                })?;
                append_event_tx(
                    &tx,
                    "task.status_changed",
                    "task",
                    &task_id,
                    actor,
                    &json!({
                        "from": state.current_status,
                        "to": new_status,
                        "reason": "dispatch_attach",
                    }),
                    now,
                )
                .await?;
            }
        }

        let model_clean = d
            .model
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);
        let tab_clean = d
            .tab_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);

        // Emit `task.dispatched` with the exact same payload shape and fields as
        // a clean dispatch, tied to the bound claim's fencing token.
        let dispatch_payload = build_dispatch_event_payload(
            agent_name,
            agent_kind,
            model_clean.as_deref(),
            d.mode,
            workspace_id,
            pane_id,
            tab_clean.as_deref(),
            worktree_path,
            branch,
            claim_fencing,
            &d.retries,
        );
        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_DISPATCHED,
            "task",
            &task_id,
            actor,
            &dispatch_payload,
            now,
        )
        .await?;

        upsert_active_dispatch_tx(
            &tx,
            UpsertDispatchProjection {
                event_id: &event_id,
                event_seq,
                task_id: &task_id,
                mode: d.mode,
                actor,
                agent_name,
                agent_kind,
                model: model_clean.as_deref(),
                workspace_id,
                pane_id,
                tab_id: tab_clean.as_deref(),
                worktree_path,
                branch,
                claim_fencing,
                retries: &d.retries,
                dispatched_at: now,
            },
        )
        .await?;

        // Emit linked `task.dispatch_attached` audit event capturing pane identity
        // and explicit `QUARTERMASTER_TASK` fence verification state.
        let attach_payload = json!({
            "dispatch_event_id": event_id,
            "agent_name": agent_name,
            "agent_kind": agent_kind,
            "model": model_clean,
            "mode": d.mode,
            "workspace_id": workspace_id,
            "pane_id": pane_id,
            "tab_id": tab_clean,
            "worktree_path": worktree_path,
            "branch": branch,
            "claim_fencing": claim_fencing,
            "fence_state": input.fence.status,
            "fence_armed": input.fence.armed,
            "fence_var": input.fence.env_var,
            "fence_verified_pid": input.fence.verified_pid,
            "fence_detail": input.fence.detail,
        });
        let attach_event_id = append_event_tx(
            &tx,
            EVENT_TASK_DISPATCH_ATTACHED,
            "task",
            &task_id,
            actor,
            &attach_payload,
            now,
        )
        .await?;

        let finalized_dispatch_input = RecordDispatchInput {
            task_id: task_id.clone(),
            actor: actor.to_string(),
            agent_name: agent_name.to_string(),
            agent_kind: agent_kind.to_string(),
            model: model_clean.clone(),
            mode: d.mode,
            workspace_id: workspace_id.to_string(),
            pane_id: pane_id.to_string(),
            tab_id: tab_clean.clone(),
            worktree_path: worktree_path.to_string(),
            branch: branch.to_string(),
            claim_fencing,
            retries: d.retries.clone(),
            now: Some(now),
        };
        let note_body = format_dispatch_attach_note(&finalized_dispatch_input, &input.fence);
        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq for dispatch attach",
                source,
            })?
            .get(0);

        let note_row = tx
            .query_one(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 RETURNING id, seq",
                &[&task_id, &next_seq, &actor, &note_body, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert dispatch attach task note",
                source,
            })?;
        let note_id: i64 = note_row.get(0);
        let note_seq: i32 = note_row.get(1);

        append_event_tx(
            &tx,
            "task.note_added",
            "task",
            &task_id,
            actor,
            &json!({
                "note_id": note_id,
                "seq": note_seq,
            }),
            now,
        )
        .await?;

        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        tx.execute(
            "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
            &[&task_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch task updated_at after dispatch attach",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit attach_dispatch transaction",
            source,
        })?;

        Ok(AttachDispatchResult {
            dispatch: DispatchRecord {
                task_id,
                event_id,
                dispatched_at,
                actor: actor.to_string(),
                agent_name: agent_name.to_string(),
                agent_kind: agent_kind.to_string(),
                model: model_clean,
                mode: d.mode,
                workspace_id: workspace_id.to_string(),
                pane_id: pane_id.to_string(),
                tab_id: tab_clean,
                worktree_path: worktree_path.to_string(),
                branch: branch.to_string(),
                claim_fencing,
                retries: d.retries.clone(),
            },
            attach_event_id,
            fence: input.fence.clone(),
            acquired_new_claim,
        })
    }

    /// Atomically records a loud dispatch failure on `task_id` before any claim
    /// release: moves the task to `needs_me` (so operators see it in `catchup`
    /// instead of a silent return to `open`), appends a `task.dispatch_failed`
    /// event in `qm.events`, and appends a `DISPATCH FAILED:` note stating that
    /// prime was never delivered.
    pub async fn record_dispatch_failure(
        &self,
        input: &RecordDispatchFailureInput,
    ) -> Result<DispatchFailureRecord, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim();
        let agent_name = input.agent_name.trim();
        let agent_kind = input.agent_kind.trim();
        let workspace_id = input.workspace_id.trim();
        let pane_id = input.pane_id.trim();
        let worktree_path = input.worktree_path.trim();
        let branch = input.branch.trim();
        let stage = input.stage.trim();
        let error = input.error.trim();
        if agent_name.is_empty() || agent_kind.is_empty() || error.is_empty() {
            return Err(DomainError::InvalidInput(
                "record_dispatch_failure requires non-empty agent_name, agent_kind, and error"
                    .to_string(),
            )
            .into());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let failed_at = format_system_time_rfc3339(now);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_dispatch_failure transaction",
                source,
            })?;

        // Match add_note / record_dispatch lock ordering: task_notes advisory lock first.
        let lock_id = advisory_lock_id("task_notes", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for dispatch failure",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for record_dispatch_failure",
                source,
            })?;
        let Some(task_row) = task_row else {
            tx.rollback().await.ok();
            return Err(StoreError::TaskNotFound(task_id));
        };
        let current_status: String = task_row.get(0);
        if current_status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot record dispatch failure on closed task {task_id}"
            )));
        }

        let target_status = "needs_me";
        if current_status != target_status {
            tx.execute(
                "UPDATE qm.tasks SET status = $2, updated_at = $3 WHERE id = $1",
                &[&task_id, &target_status, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "mark task needs_me after dispatch failure",
                source,
            })?;

            append_event_tx(
                &tx,
                "task.status_changed",
                "task",
                &task_id,
                actor,
                &json!({
                    "from": current_status,
                    "to": target_status,
                    "reason": "dispatch_failed",
                }),
                now,
            )
            .await?;
        } else {
            tx.execute(
                "UPDATE qm.tasks SET updated_at = $2 WHERE id = $1",
                &[&task_id, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "touch task updated_at after dispatch failure",
                source,
            })?;
        }

        let mut payload = json!({
            "agent_name": agent_name,
            "agent_kind": agent_kind,
            "model": input.model.as_deref().map(str::trim).filter(|s| !s.is_empty()),
            "mode": input.mode,
            "workspace_id": workspace_id,
            "pane_id": pane_id,
            "tab_id": input.tab_id.as_deref().map(str::trim).filter(|s| !s.is_empty()),
            "worktree_path": worktree_path,
            "branch": branch,
            "claim_fencing": input.claim_fencing,
            "stage": if stage.is_empty() { "readiness" } else { stage },
            "attempts": input.attempts.max(1),
            "prime_delivered": false,
            "error": error,
        });
        if !input.retries.is_empty() {
            if let Some(obj) = payload.as_object_mut() {
                obj.insert("retries".to_string(), json!(input.retries));
            }
        }

        let (event_id, event_seq) = append_event_with_seq_tx(
            &tx,
            EVENT_TASK_DISPATCH_FAILED,
            "task",
            &task_id,
            actor,
            &payload,
            now,
        )
        .await?;

        let fail_model = input
            .model
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let fail_tab = input
            .tab_id
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        insert_failed_dispatch_tx(
            &tx,
            UpsertDispatchProjection {
                event_id: &event_id,
                event_seq,
                task_id: &task_id,
                mode: input.mode,
                actor,
                agent_name,
                agent_kind,
                model: fail_model,
                workspace_id,
                pane_id,
                tab_id: fail_tab,
                worktree_path,
                branch,
                claim_fencing: input.claim_fencing,
                retries: &input.retries,
                dispatched_at: now,
            },
        )
        .await?;

        let note_body = format_dispatch_failed_note(input);
        let next_seq: i32 = tx
            .query_one(
                "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "compute next note seq for dispatch failure",
                source,
            })?
            .get(0);

        let note_row = tx
            .query_one(
                "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
                 VALUES ($1, $2, $3, $4, $5) \
                 RETURNING id, seq",
                &[&task_id, &next_seq, &actor, &note_body, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert dispatch failure task note",
                source,
            })?;
        let note_id: i64 = note_row.get(0);
        let note_seq: i32 = note_row.get(1);

        append_event_tx(
            &tx,
            "task.note_added",
            "task",
            &task_id,
            actor,
            &json!({
                "note_id": note_id,
                "seq": note_seq,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_dispatch_failure transaction",
            source,
        })?;

        Ok(DispatchFailureRecord {
            task_id,
            event_id,
            note_id,
            note_seq,
            status: target_status.to_string(),
            failed_at,
        })
    }
}

// ---------------------------------------------------------------------------
// Internal helpers shared by Store and WriteStore
// ---------------------------------------------------------------------------

struct EligibilityState {
    current_status: String,
    current_holder: String,
    current_fencing: i64,
    is_actively_claimed: bool,
}

async fn check_dispatch_eligibility_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    now: SystemTime,
    for_update: bool,
) -> Result<EligibilityState, StoreError> {
    let sql = if for_update {
        "SELECT status, claimed_by, claim_fencing, claim_expires_at, \
                hold_reason, hold_by, hold_until, held_at \
         FROM qm.tasks WHERE id = $1 FOR UPDATE"
    } else {
        "SELECT status, claimed_by, claim_fencing, claim_expires_at, \
                hold_reason, hold_by, hold_until, held_at \
         FROM qm.tasks WHERE id = $1"
    };
    let row = tx
        .query_opt(sql, &[&task_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "read task for dispatch eligibility",
            source,
        })?;
    let Some(row) = row else {
        return Err(StoreError::TaskNotFound(task_id.to_string()));
    };

    let current_status: String = row.get(0);
    let current_holder: String = row.get(1);
    let current_fencing: i64 = row.get(2);
    let current_expires_at: Option<SystemTime> = row.get(3);
    let hold_reason: String = row.get(4);
    let hold_by: String = row.get(5);
    let hold_until: Option<SystemTime> = row.get(6);
    let held_at: Option<SystemTime> = row.get(7);

    if current_status == "closed" {
        return Err(StoreError::InvalidTransition(format!(
            "cannot dispatch closed task {task_id}"
        )));
    }

    let hold_active = held_at.is_some() && hold_until.is_none_or(|until| until > now);
    if hold_active {
        let mut detail = format!("cannot dispatch held task {task_id}");
        if !hold_by.trim().is_empty() {
            detail.push_str(&format!(" (held by {}", hold_by.trim()));
            if let Some(until) = hold_until {
                detail.push_str(&format!(" until {}", format_system_time_rfc3339(until)));
            }
            detail.push(')');
        } else if let Some(until) = hold_until {
            detail.push_str(&format!(" (until {})", format_system_time_rfc3339(until)));
        }
        if !hold_reason.trim().is_empty() {
            detail.push_str(&format!(": {}", hold_reason.trim()));
        }
        return Err(StoreError::Conflict(detail));
    }

    let blocker_rows = tx
        .query(
            "SELECT COALESCE(d.depends_on_task_id, d.depends_on_external) AS dep_ref, \
                    CASE \
                        WHEN d.depends_on_external IS NOT NULL THEN 'external' \
                        ELSE COALESCE(blocker.status, 'unknown') \
                    END AS dep_status \
             FROM qm.task_dependencies d \
             LEFT JOIN qm.tasks blocker ON blocker.id = d.depends_on_task_id \
             WHERE d.task_id = $1 \
               AND d.dep_type = $2 \
               AND ( \
                   d.depends_on_external IS NOT NULL \
                   OR blocker.status IS DISTINCT FROM 'closed' \
               ) \
             ORDER BY dep_ref ASC",
            &[&task_id, &DEP_BLOCKS],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check unfinished blockers for dispatch",
            source,
        })?;
    if !blocker_rows.is_empty() {
        let blockers: Vec<String> = blocker_rows
            .into_iter()
            .map(|r| {
                let dep_id: String = r.get(0);
                let dep_status: String = r.get(1);
                format!("{dep_id} ({dep_status})")
            })
            .collect();
        return Err(StoreError::Conflict(format!(
            "cannot dispatch {task_id}: blocked by unfinished dependency(ies): {}",
            blockers.join(", ")
        )));
    }

    let is_actively_claimed =
        !current_holder.is_empty() && current_expires_at.is_none_or(|exp| exp > now);
    if is_actively_claimed && current_holder != actor {
        return Err(StoreError::AlreadyClaimed(Box::new(AlreadyClaimedInfo {
            task_id: task_id.to_string(),
            claimed_by: current_holder,
            fencing: current_fencing,
            expires_at: current_expires_at.map(format_system_time_rfc3339),
        })));
    }

    Ok(EligibilityState {
        current_status,
        current_holder,
        current_fencing,
        is_actively_claimed,
    })
}

pub(crate) async fn fetch_task_prime_data(
    client: &mut deadpool_postgres::Object,
    id: &str,
    notes_limit: i64,
    worker_task_env: Option<&str>,
) -> Result<PrimeData, StoreError> {
    let id = require_task_id(id, "task id")?;
    if notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("notes_limit must be non-negative".to_string()).into(),
        );
    }

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin task_prime_data transaction",
            source,
        })?;

    let task_row = tx
        .query_opt(
            "SELECT id, title, status, priority, issue_type, task_kind, repo, parent_id, \
                    claimed_by, claim_fencing, claimed_at, claim_expires_at, \
                    (claimed_by <> '' AND claim_expires_at IS NOT NULL AND claim_expires_at <= now()) AS claim_expired, \
                    hold_reason, hold_by, hold_until, held_at, \
                    (held_at IS NOT NULL AND (hold_until IS NULL OR hold_until > now())) AS hold_active, \
                    description, design, acceptance_criteria, close_verdict_id, \
                    created_at, updated_at \
             FROM qm.tasks \
             WHERE id = $1",
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read task for prime",
            source,
        })?;
    let Some(row) = task_row else {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(id));
    };

    let task_id: String = row.get(0);
    let title: String = row.get(1);
    let status: String = row.get(2);
    let priority: i32 = row.get(3);
    let issue_type: String = row.get(4);
    let task_kind: String = row.get(5);
    let repo: Option<String> = row.get(6);
    let parent_id: Option<String> = row.get(7);
    let claimed_by: String = row.get(8);
    let claim_fencing: i64 = row.get(9);
    let claimed_at: Option<SystemTime> = row.get(10);
    let claim_expires_at: Option<SystemTime> = row.get(11);
    let claim_expired: bool = row.get(12);
    let hold_reason: String = row.get(13);
    let hold_by: String = row.get(14);
    let hold_until: Option<SystemTime> = row.get(15);
    let held_at: Option<SystemTime> = row.get(16);
    let hold_active: bool = row.get(17);
    let description: String = row.get(18);
    let design: String = row.get(19);
    let acceptance_criteria: String = row.get(20);
    let close_verdict_id: Option<String> = row.get(21);
    let created_at: SystemTime = row.get(22);
    let updated_at: SystemTime = row.get(23);

    let label_rows = tx
        .query(
            "SELECT label FROM qm.task_labels WHERE task_id = $1 ORDER BY label ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read labels for prime",
            source,
        })?;
    let labels: Vec<String> = label_rows.into_iter().map(|r| r.get(0)).collect();

    let parent = match &parent_id {
        Some(pid) => tx
            .query_opt(
                "SELECT id, title, status, priority FROM qm.tasks WHERE id = $1",
                &[pid],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "read parent task for prime",
                source,
            })?
            .map(|r| TaskRelationSummary {
                id: r.get(0),
                title: r.get(1),
                status: r.get(2),
                priority: r.get(3),
            }),
        None => None,
    };

    let total_children: i64 = tx
        .query_one(
            "SELECT COUNT(*) FROM qm.tasks WHERE parent_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "count child tasks for prime",
            source,
        })?
        .get(0);

    let child_rows = tx
        .query(
            "SELECT id, title, status, priority \
             FROM qm.tasks \
             WHERE parent_id = $1 \
             ORDER BY priority ASC, created_at ASC, id ASC \
             LIMIT $2",
            &[&task_id, &DEFAULT_PRIME_CHILDREN_LIMIT],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read child tasks for prime",
            source,
        })?;
    let children: Vec<TaskRelationSummary> = child_rows
        .into_iter()
        .map(|r| TaskRelationSummary {
            id: r.get(0),
            title: r.get(1),
            status: r.get(2),
            priority: r.get(3),
        })
        .collect();
    let children_truncated = total_children > children.len() as i64;

    let dep_rows = tx
        .query(
            "SELECT d.id, \
                    COALESCE(d.depends_on_task_id, d.depends_on_external) AS depends_on, \
                    d.depends_on_external IS NOT NULL AS is_external, \
                    d.dep_type, \
                    dep_t.status AS depends_on_status, \
                    dep_t.title AS depends_on_title, \
                    d.created_at \
             FROM qm.task_dependencies d \
             LEFT JOIN qm.tasks dep_t ON dep_t.id = d.depends_on_task_id \
             WHERE d.task_id = $1 \
             ORDER BY d.id ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read dependencies for prime",
            source,
        })?;
    let mut dependencies: Vec<PrimeDependency> = dep_rows
        .into_iter()
        .map(|r| {
            let dep_type: String = r.get(3);
            let is_external: bool = r.get(2);
            let depends_on_status: Option<String> = r.get(4);
            let unresolved_blocker = dep_type == DEP_BLOCKS
                && !is_external
                && depends_on_status.as_deref() != Some("closed");
            let dep_created_at: SystemTime = r.get(6);
            PrimeDependency {
                id: r.get(0),
                depends_on: r.get(1),
                is_external,
                dep_type,
                depends_on_status,
                depends_on_title: r.get(5),
                unresolved_blocker,
                created_at: format_system_time_rfc3339(dep_created_at),
            }
        })
        .collect();
    sort_prime_dependencies(&mut dependencies);

    // Load ALL notes in deterministic seq ASC order so evidence pointers and
    // context digest match Phase 3 close.rs verbatim even when notes are truncated.
    let all_note_rows = tx
        .query(
            "SELECT id, seq, actor, body, created_at \
             FROM qm.task_notes \
             WHERE task_id = $1 \
             ORDER BY seq ASC, id ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read all task notes for prime",
            source,
        })?;
    let all_notes: Vec<TaskNote> = all_note_rows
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

    let total_notes = all_notes.len() as i64;
    let criteria = enumerate_criteria(&acceptance_criteria);
    let crit_digest = criteria_digest(&criteria)?;
    let evidence_pointers = extract_evidence_pointers(&all_notes);
    let context_digest =
        evaluation_context_digest(&title, &description, &criteria, &evidence_pointers)?;

    let take_count = usize::try_from(notes_limit).unwrap_or(usize::MAX);
    let notes: Vec<TaskNote> = all_notes.into_iter().rev().take(take_count).collect();
    let shown = notes.len() as i64;
    let notes_omitted = (total_notes - shown).max(0);
    let notes_truncated = notes_omitted > 0;

    let (close_verdict, latest_evaluation, pending_attestation) = load_task_detail_verification_tx(
        &tx,
        &task_id,
        &title,
        &description,
        &acceptance_criteria,
        &status,
        close_verdict_id.as_deref(),
        Some(&context_digest),
    )
    .await?;

    let latest_dispatch = load_latest_dispatch_tx(&tx, &task_id).await?;
    let now = SystemTime::now();
    let review_loop = load_review_loop_tx(&tx, &task_id, now).await?;
    let siblings =
        load_prime_sibling_inbox_tx(&tx, &task_id, parent_id.as_deref(), repo.as_deref(), now)
            .await?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit task_prime_data transaction",
        source,
    })?;

    let hold = held_at.map(|at| TaskHold {
        task_id: task_id.clone(),
        reason: hold_reason,
        by_actor: hold_by,
        until: hold_until.map(format_system_time_rfc3339),
        held_at: format_system_time_rfc3339(at),
    });

    let worker = WorkerIdentity::from_env_value(Some(&task_id), worker_task_env);

    Ok(PrimeData {
        id: task_id,
        title,
        status,
        priority,
        issue_type,
        task_kind,
        repo,
        description,
        design,
        labels,
        hold,
        hold_active,
        claim: TaskClaim {
            claimed_by,
            fencing: claim_fencing,
            claimed_at: claimed_at.map(format_system_time_rfc3339),
            expires_at: claim_expires_at.map(format_system_time_rfc3339),
        },
        claim_expired,
        parent,
        children,
        total_children,
        children_truncated,
        dependencies,
        criteria,
        criteria_digest: crit_digest,
        evidence_pointers,
        context_digest,
        notes,
        total_notes,
        notes_limit,
        notes_truncated,
        notes_omitted,
        latest_dispatch,
        close_verdict,
        latest_evaluation,
        pending_attestation,
        review_loop,
        siblings,
        worker,
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

async fn fetch_latest_dispatch(
    client: &mut deadpool_postgres::Object,
    task_id: &str,
    mode: Option<DispatchMode>,
) -> Result<Option<DispatchRecord>, StoreError> {
    let task_id = require_task_id(task_id, "task id")?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin latest_dispatch transaction",
            source,
        })?;

    let exists = tx
        .query_opt("SELECT 1 FROM qm.tasks WHERE id = $1", &[&task_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "verify task exists for latest_dispatch",
            source,
        })?;
    if exists.is_none() {
        tx.rollback().await.ok();
        return Err(StoreError::TaskNotFound(task_id));
    }

    let dispatch = match mode {
        Some(m) => load_latest_dispatch_by_mode_tx(&tx, &task_id, m).await?,
        None => load_latest_dispatch_tx(&tx, &task_id).await?,
    };
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit latest_dispatch transaction",
        source,
    })?;
    Ok(dispatch)
}

pub(crate) async fn load_latest_dispatch_by_mode_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    mode: DispatchMode,
) -> Result<Option<DispatchRecord>, StoreError> {
    let mode_str = mode.as_str();
    let row = tx
        .query_opt(
            "SELECT task_id, event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM qm.task_dispatches \
             WHERE task_id = $1 \
               AND state <> 'failed' \
               AND mode = $2 \
             ORDER BY event_seq DESC \
             LIMIT 1",
            &[&task_id, &mode_str],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read latest task dispatch projection by mode",
            source,
        })?;
    Ok(row.as_ref().map(|r| scan_dispatch_projection_row(r, 0)))
}

pub(crate) async fn load_latest_dispatch_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<DispatchRecord>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT task_id, event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM qm.task_dispatches \
             WHERE task_id = $1 \
               AND state <> 'failed' \
             ORDER BY event_seq DESC \
             LIMIT 1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read latest task dispatch projection",
            source,
        })?;
    Ok(row.as_ref().map(|r| scan_dispatch_projection_row(r, 0)))
}

pub(crate) async fn load_active_dispatches_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<ActiveDispatch>, StoreError> {
    let rows = tx
        .query(
            "SELECT task_id, title, status, priority, repo, claimed_by, \
                    event_id, dispatched_at, actor, agent_name, agent_kind, \
                    model, mode, workspace_id, pane_id, tab_id, worktree_path, \
                    branch, claim_fencing, retries_json::text \
             FROM ( \
                 SELECT DISTINCT ON (t.id) \
                        t.id AS task_id, t.title, t.status, t.priority, t.repo, t.claimed_by, \
                        d.event_id, d.dispatched_at, d.actor, d.agent_name, d.agent_kind, \
                        d.model, d.mode, d.workspace_id, d.pane_id, d.tab_id, d.worktree_path, \
                        d.branch, d.claim_fencing, d.retries_json, d.event_seq \
                 FROM qm.tasks t \
                 JOIN qm.task_dispatches d ON d.task_id = t.id \
                 WHERE t.status <> 'closed' \
                   AND d.state <> 'failed' \
                 ORDER BY t.id, d.event_seq DESC \
             ) latest \
             ORDER BY dispatched_at DESC, event_seq DESC, task_id ASC",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read active dispatches from projection",
            source,
        })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let task_id: String = row.get(0);
        let dispatched_at: SystemTime = row.get(7);
        let mode_raw: String = row.get(12);
        let mode = if mode_raw == "verify" {
            DispatchMode::Verify
        } else {
            DispatchMode::Work
        };
        let retries_raw: String = row.get(19);
        let retries =
            serde_json::from_str::<DispatchRetrySummary>(&retries_raw).unwrap_or_default();
        let dispatch = DispatchRecord {
            task_id: task_id.clone(),
            event_id: row.get(6),
            dispatched_at: format_system_time_rfc3339(dispatched_at),
            actor: row.get(8),
            agent_name: row.get(9),
            agent_kind: row.get(10),
            model: row.get::<_, Option<String>>(11).filter(|s| !s.is_empty()),
            mode,
            workspace_id: row.get(13),
            pane_id: row.get(14),
            tab_id: row.get::<_, Option<String>>(15).filter(|s| !s.is_empty()),
            worktree_path: row.get(16),
            branch: row.get(17),
            claim_fencing: row.get(18),
            retries,
        };
        out.push(ActiveDispatch {
            task_id,
            title: row.get(1),
            status: row.get(2),
            priority: row.get(3),
            repo: row.get(4),
            claimed_by: row.get(5),
            dispatch,
        });
    }
    Ok(out)
}

#[allow(clippy::too_many_arguments)]
fn build_dispatch_event_payload(
    agent_name: &str,
    agent_kind: &str,
    model: Option<&str>,
    mode: DispatchMode,
    workspace_id: &str,
    pane_id: &str,
    tab_id: Option<&str>,
    worktree_path: &str,
    branch: &str,
    claim_fencing: i64,
    retries: &DispatchRetrySummary,
) -> Value {
    let mut payload = json!({
        "agent_name": agent_name,
        "agent_kind": agent_kind,
        "model": model.map(str::trim).filter(|s| !s.is_empty()),
        "mode": mode,
        "workspace_id": workspace_id,
        "pane_id": pane_id,
        "tab_id": tab_id.map(str::trim).filter(|s| !s.is_empty()),
        "worktree_path": worktree_path,
        "branch": branch,
        "claim_fencing": claim_fencing,
    });
    if !retries.is_empty() {
        if let Some(obj) = payload.as_object_mut() {
            obj.insert("retries".to_string(), json!(retries));
        }
    }
    payload
}

async fn find_conflicting_active_dispatch_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    pane_id: &str,
    worktree_path: &str,
) -> Result<Option<ActiveDispatch>, StoreError> {
    let want_pane = pane_id.trim();
    let want_wt = normalize_worktree_path(worktree_path);
    let check_wt = !want_wt.is_empty() && want_wt != ".";
    if want_pane.is_empty() && !check_wt {
        return Ok(None);
    }

    let row = tx
        .query_opt(
            "SELECT t.id, t.title, t.status, t.priority, t.repo, t.claimed_by, \
                    d.event_id, d.dispatched_at, d.actor, d.agent_name, d.agent_kind, \
                    d.model, d.mode, d.workspace_id, d.pane_id, d.tab_id, d.worktree_path, \
                    d.branch, d.claim_fencing, d.retries_json::text \
             FROM qm.task_dispatches d \
             JOIN qm.tasks t ON t.id = d.task_id \
             WHERE d.state IN ('launching', 'active') \
               AND t.status <> 'closed' \
               AND d.task_id <> $1 \
               AND ( \
                   ($2 <> '' AND d.pane_id = $2) \
                   OR ($3 AND d.worktree_path_norm = $4) \
               ) \
             ORDER BY (d.pane_id = $2) DESC, d.event_seq DESC \
             LIMIT 1",
            &[&task_id, &want_pane, &check_wt, &want_wt],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check conflicting active dispatch in projection",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };
    let conflict_task_id: String = row.get(0);
    let dispatched_at: SystemTime = row.get(7);
    let mode_raw: String = row.get(12);
    let mode = if mode_raw == "verify" {
        DispatchMode::Verify
    } else {
        DispatchMode::Work
    };
    let retries_raw: String = row.get(19);
    let retries = serde_json::from_str::<DispatchRetrySummary>(&retries_raw).unwrap_or_default();
    let dispatch = DispatchRecord {
        task_id: conflict_task_id.clone(),
        event_id: row.get(6),
        dispatched_at: format_system_time_rfc3339(dispatched_at),
        actor: row.get(8),
        agent_name: row.get(9),
        agent_kind: row.get(10),
        model: row.get::<_, Option<String>>(11).filter(|s| !s.is_empty()),
        mode,
        workspace_id: row.get(13),
        pane_id: row.get(14),
        tab_id: row.get::<_, Option<String>>(15).filter(|s| !s.is_empty()),
        worktree_path: row.get(16),
        branch: row.get(17),
        claim_fencing: row.get(18),
        retries,
    };
    Ok(Some(ActiveDispatch {
        task_id: conflict_task_id,
        title: row.get(1),
        status: row.get(2),
        priority: row.get(3),
        repo: row.get(4),
        claimed_by: row.get(5),
        dispatch,
    }))
}
