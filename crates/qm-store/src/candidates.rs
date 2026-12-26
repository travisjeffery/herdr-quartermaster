//! Postgres persistence for speculative multi-candidate dispatch runs (T3.2):
//! `qm.candidate_runs` and `qm.candidates`.

use std::collections::BTreeMap;
use std::time::SystemTime;

use qm_core::{
    format_system_time_rfc3339, is_valid_candidate_id, is_valid_candidate_run_id, require_head_sha,
    require_task_id, truncate_to_micros, validate_candidate_count, CandidateEntry, CandidateRun,
    CandidateRunState, CandidateState, CreateCandidateRunInput, DomainError,
    RecordCandidateGateInput, RecordCandidateInput, SelectCandidateWinnerInput,
    EVENT_CANDIDATE_CLEANED, EVENT_CANDIDATE_DISPATCHED, EVENT_CANDIDATE_GATED,
    EVENT_CANDIDATE_REVIEW_STARTED, EVENT_CANDIDATE_RUN_FAILED, EVENT_CANDIDATE_RUN_STARTED,
    EVENT_CANDIDATE_SELECTED,
};
use serde_json::json;
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_with_id_tx, WriteStore};

impl Store {
    /// Returns the latest candidate run (with its candidate entries) for `task_id`.
    pub async fn latest_candidate_run(
        &self,
        task_id: &str,
    ) -> Result<Option<CandidateRun>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin latest_candidate_run transaction",
                source,
            })?;
        let run = load_latest_candidate_run_tx(&tx, &task_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit latest_candidate_run transaction",
            source,
        })?;
        Ok(run)
    }

    /// Returns a candidate run by its `cnd-<12 hex>` ID.
    pub async fn get_candidate_run(&self, run_id: &str) -> Result<CandidateRun, StoreError> {
        let run_id = require_run_id(run_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_candidate_run transaction",
                source,
            })?;
        let run = load_candidate_run_by_id_tx(&tx, &run_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_candidate_run transaction",
            source,
        })?;
        run.ok_or_else(|| StoreError::NotFound(format!("candidate run {run_id}")))
    }

    /// Lists candidate runs (optionally filtered by task and/or active state).
    pub async fn list_candidate_runs(
        &self,
        task_id: Option<&str>,
        active_only: bool,
        limit: i64,
    ) -> Result<Vec<CandidateRun>, StoreError> {
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        let task_filter = match task_id.map(str::trim).filter(|s| !s.is_empty()) {
            Some(tid) => Some(require_task_id(tid, "task id")?),
            None => None,
        };
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_candidate_runs transaction",
                source,
            })?;
        let runs = load_candidate_runs_tx(&tx, task_filter.as_deref(), active_only, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_candidate_runs transaction",
            source,
        })?;
        Ok(runs)
    }
}

impl WriteStore {
    /// Returns the latest candidate run for `task_id`.
    pub async fn latest_candidate_run(
        &self,
        task_id: &str,
    ) -> Result<Option<CandidateRun>, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin latest_candidate_run transaction",
                source,
            })?;
        let run = load_latest_candidate_run_tx(&tx, &task_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit latest_candidate_run transaction",
            source,
        })?;
        Ok(run)
    }

    /// Returns a candidate run by its `cnd-<12 hex>` ID.
    pub async fn get_candidate_run(&self, run_id: &str) -> Result<CandidateRun, StoreError> {
        let run_id = require_run_id(run_id)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin get_candidate_run transaction",
                source,
            })?;
        let run = load_candidate_run_by_id_tx(&tx, &run_id).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit get_candidate_run transaction",
            source,
        })?;
        run.ok_or_else(|| StoreError::NotFound(format!("candidate run {run_id}")))
    }

    /// Lists candidate runs (optionally filtered by task and/or active state).
    pub async fn list_candidate_runs(
        &self,
        task_id: Option<&str>,
        active_only: bool,
        limit: i64,
    ) -> Result<Vec<CandidateRun>, StoreError> {
        if limit < 0 {
            return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
        }
        let task_filter = match task_id.map(str::trim).filter(|s| !s.is_empty()) {
            Some(tid) => Some(require_task_id(tid, "task id")?),
            None => None,
        };
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_candidate_runs transaction",
                source,
            })?;
        let runs = load_candidate_runs_tx(&tx, task_filter.as_deref(), active_only, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_candidate_runs transaction",
            source,
        })?;
        Ok(runs)
    }

    /// Creates a new multi-candidate run in `qm.candidate_runs` (`state = 'running'`).
    /// Refuses closed tasks and tasks that already have an active candidate run.
    pub async fn create_candidate_run(
        &self,
        input: &CreateCandidateRunInput,
    ) -> Result<CandidateRun, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let count = validate_candidate_count(input.candidate_count)? as i32;
        let actor = input.actor.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_candidate_run transaction",
                source,
            })?;

        let task_row = tx
            .query_opt(
                "SELECT status FROM qm.tasks WHERE id = $1 FOR UPDATE",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock task for create_candidate_run",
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
                "cannot start multi-candidate run on closed task {task_id}"
            )));
        }

        let active_existing = tx
            .query_opt(
                "SELECT run_id, state FROM qm.candidate_runs \
                 WHERE task_id = $1 AND state IN ('running', 'gating', 'reviewing') \
                 LIMIT 1",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "check existing active candidate run",
                source,
            })?;
        if let Some(row) = active_existing {
            let existing_id: String = row.get(0);
            let existing_state: String = row.get(1);
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "task {task_id} already has active candidate run {existing_id} (state={existing_state})"
            )));
        }

        let run_id = self.next_protocol_id("cnd")?;
        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "candidate_count": count,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_RUN_STARTED,
            "task",
            &task_id,
            &actor,
            &payload,
            now,
        )
        .await?;

        tx.execute(
            "INSERT INTO qm.candidate_runs ( \
                 run_id, task_id, state, candidate_count, actor, event_id, created_at, updated_at \
             ) VALUES ($1, $2, 'running', $3, $4, $5, $6, $6)",
            &[&run_id, &task_id, &count, &actor, &event_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.candidate_runs row",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_candidate_run transaction",
            source,
        })?;

        Ok(CandidateRun {
            run_id,
            task_id,
            state: CandidateRunState::Running,
            candidate_count: count,
            winner_candidate_id: None,
            reviewer_pane_id: String::new(),
            reviewer_agent_name: String::new(),
            actor,
            event_id,
            created_at: format_system_time_rfc3339(now),
            updated_at: format_system_time_rfc3339(now),
            completed_at: None,
            candidates: Vec::new(),
        })
    }

    /// Records one launched (or failed-to-launch) candidate row under `run_id`.
    pub async fn record_candidate(
        &self,
        input: &RecordCandidateInput,
    ) -> Result<CandidateEntry, StoreError> {
        let run_id = require_run_id(&input.run_id)?;
        let task_id = require_task_id(&input.task_id, "task id")?;
        let head_sha = if input.head_sha.trim().is_empty() {
            String::new()
        } else {
            require_head_sha(&input.head_sha)?
        };
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let actor = input.actor.trim().to_string();
        let state_str = input.state.as_str();
        let token_hash = input.session_token_hash.as_deref().unwrap_or("");

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_candidate transaction",
                source,
            })?;

        let candidate_id = self.next_protocol_id("cand")?;
        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "candidate_id": candidate_id,
            "candidate_index": input.candidate_index,
            "agent_name": input.agent_name,
            "agent_kind": input.agent_kind,
            "model": input.model,
            "workspace_id": input.workspace_id,
            "pane_id": input.pane_id,
            "tab_id": input.tab_id,
            "worktree_path": input.worktree_path,
            "branch": input.branch,
            "head_sha": head_sha,
            "state": state_str,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_DISPATCHED,
            "task",
            &task_id,
            &actor,
            &payload,
            now,
        )
        .await?;

        tx.execute(
            "INSERT INTO qm.candidates ( \
                 candidate_id, run_id, task_id, candidate_index, agent_name, agent_kind, \
                 model, workspace_id, pane_id, tab_id, worktree_path, branch, head_sha, \
                 state, session_token_hash, dispatch_event_id, created_at, updated_at \
             ) VALUES ( \
                 $1, $2, $3, $4, $5, $6, \
                 $7, $8, $9, $10, $11, $12, $13, \
                 $14, $15, $16, $17, $17 \
             )",
            &[
                &candidate_id,
                &run_id,
                &task_id,
                &input.candidate_index,
                &input.agent_name,
                &input.agent_kind,
                &input.model,
                &input.workspace_id,
                &input.pane_id,
                &input.tab_id,
                &input.worktree_path,
                &input.branch,
                &head_sha,
                &state_str,
                &token_hash,
                &event_id,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert qm.candidates row",
            source,
        })?;

        tx.execute(
            "UPDATE qm.candidate_runs SET updated_at = $2 WHERE run_id = $1",
            &[&run_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "touch qm.candidate_runs updated_at",
            source,
        })?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_candidate transaction",
            source,
        })?;

        Ok(CandidateEntry {
            candidate_id,
            run_id,
            task_id,
            candidate_index: input.candidate_index,
            agent_name: input.agent_name.clone(),
            agent_kind: input.agent_kind.clone(),
            model: input.model.clone(),
            workspace_id: input.workspace_id.clone(),
            pane_id: input.pane_id.clone(),
            tab_id: input.tab_id.clone(),
            worktree_path: input.worktree_path.clone(),
            branch: input.branch.clone(),
            head_sha,
            state: input.state,
            gate_passed: None,
            gate_summary: String::new(),
            gate_artifact_ids: Vec::new(),
            dispatch_event_id: Some(event_id),
            created_at: format_system_time_rfc3339(now),
            updated_at: format_system_time_rfc3339(now),
        })
    }

    /// Records deterministic conformance gate evaluation for one candidate.
    pub async fn record_candidate_gate(
        &self,
        input: &RecordCandidateGateInput,
    ) -> Result<CandidateEntry, StoreError> {
        let candidate_id = require_candidate_id(&input.candidate_id)?;
        let head_sha = if input.head_sha.trim().is_empty() {
            String::new()
        } else {
            require_head_sha(&input.head_sha)?
        };
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));
        let actor = input.actor.trim().to_string();
        let next_state = if input.passed {
            CandidateState::GatePassed
        } else {
            CandidateState::GateFailed
        };
        let state_str = next_state.as_str();
        let artifact_ids_json =
            serde_json::to_string(&input.artifact_ids).unwrap_or_else(|_| "[]".to_string());

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_candidate_gate transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT run_id, task_id, candidate_index FROM qm.candidates WHERE candidate_id = $1 FOR UPDATE",
                &[&candidate_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock candidate for gate result",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate {candidate_id}")));
        };
        let run_id: String = row.get(0);
        let task_id: String = row.get(1);
        let candidate_index: i32 = row.get(2);

        tx.execute(
            "UPDATE qm.candidates \
             SET head_sha = CASE WHEN $2 <> '' THEN $2 ELSE head_sha END, \
                 state = $3, \
                 gate_passed = $4, \
                 gate_summary = $5, \
                 gate_artifact_ids = $6::text::jsonb, \
                 updated_at = $7 \
             WHERE candidate_id = $1",
            &[
                &candidate_id,
                &head_sha,
                &state_str,
                &input.passed,
                &input.summary,
                &artifact_ids_json,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update candidate gate state",
            source,
        })?;

        tx.execute(
            "UPDATE qm.candidate_runs \
             SET state = CASE WHEN state = 'running' THEN 'gating' ELSE state END, \
                 updated_at = $2 \
             WHERE run_id = $1",
            &[&run_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update candidate run gating state",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "candidate_id": candidate_id,
            "candidate_index": candidate_index,
            "head_sha": head_sha,
            "passed": input.passed,
            "summary": input.summary,
            "artifact_ids": input.artifact_ids,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_GATED,
            "task",
            &task_id,
            &actor,
            &payload,
            now,
        )
        .await?;

        let updated = load_candidate_by_id_tx(&tx, &candidate_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("candidate {candidate_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_candidate_gate transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Marks a candidate run as `reviewing` once passing candidates have been
    /// routed to the single comparative reviewer.
    pub async fn mark_candidate_run_reviewing(
        &self,
        run_id: &str,
        reviewer_agent_name: &str,
        reviewer_pane_id: &str,
        passing_candidate_ids: &[String],
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<CandidateRun, StoreError> {
        let run_id = require_run_id(run_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_candidate_run_reviewing transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT task_id FROM qm.candidate_runs WHERE run_id = $1 FOR UPDATE",
                &[&run_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock candidate run for reviewing transition",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate run {run_id}")));
        };
        let task_id: String = row.get(0);

        tx.execute(
            "UPDATE qm.candidate_runs \
             SET state = 'reviewing', \
                 reviewer_agent_name = $2, \
                 reviewer_pane_id = $3, \
                 updated_at = $4 \
             WHERE run_id = $1",
            &[&run_id, &reviewer_agent_name, &reviewer_pane_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update candidate run to reviewing",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "reviewer_agent_name": reviewer_agent_name,
            "reviewer_pane_id": reviewer_pane_id,
            "passing_candidate_ids": passing_candidate_ids,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_REVIEW_STARTED,
            "task",
            &task_id,
            actor.trim(),
            &payload,
            now,
        )
        .await?;

        let run = load_candidate_run_by_id_tx(&tx, &run_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("candidate run {run_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_candidate_run_reviewing transaction",
            source,
        })?;
        Ok(run)
    }

    /// Marks a candidate run as `failed` (for example if all launches or all
    /// conformance gates fail).
    pub async fn mark_candidate_run_failed(
        &self,
        run_id: &str,
        reason: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<CandidateRun, StoreError> {
        let run_id = require_run_id(run_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_candidate_run_failed transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT task_id FROM qm.candidate_runs WHERE run_id = $1 FOR UPDATE",
                &[&run_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock candidate run for failure",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate run {run_id}")));
        };
        let task_id: String = row.get(0);

        tx.execute(
            "UPDATE qm.candidate_runs \
             SET state = 'failed', updated_at = $2, completed_at = $2 \
             WHERE run_id = $1",
            &[&run_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark candidate run failed",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "reason": reason,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_RUN_FAILED,
            "task",
            &task_id,
            actor.trim(),
            &payload,
            now,
        )
        .await?;

        let run = load_candidate_run_by_id_tx(&tx, &run_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("candidate run {run_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_candidate_run_failed transaction",
            source,
        })?;
        Ok(run)
    }

    /// Selects one winning candidate for `task_id` and marks all other
    /// non-cleaned candidates in the run as `eliminated`.
    pub async fn select_candidate_winner(
        &self,
        input: &SelectCandidateWinnerInput,
    ) -> Result<CandidateRun, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let candidate_id = require_candidate_id(&input.candidate_id)?;
        let actor = input.actor.trim().to_string();
        let reason = input.reason.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin select_candidate_winner transaction",
                source,
            })?;

        let cand_row = tx
            .query_opt(
                "SELECT run_id, task_id, candidate_index, gate_passed, state \
                 FROM qm.candidates \
                 WHERE candidate_id = $1 FOR UPDATE",
                &[&candidate_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock winning candidate",
                source,
            })?;
        let Some(cand_row) = cand_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate {candidate_id}")));
        };
        let run_id: String = cand_row.get(0);
        let cand_task_id: String = cand_row.get(1);
        let candidate_index: i32 = cand_row.get(2);
        let gate_passed: Option<bool> = cand_row.get(3);
        let cand_state: String = cand_row.get(4);

        if cand_task_id != task_id {
            tx.rollback().await.ok();
            return Err(DomainError::InvalidInput(format!(
                "candidate {candidate_id} belongs to task {cand_task_id}, not {task_id}"
            ))
            .into());
        }
        if cand_state == "failed" || cand_state == "cleaned" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot select candidate {candidate_id} in state {cand_state}"
            )));
        }
        if gate_passed == Some(false) && !input.allow_unvalidated {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "cannot select candidate {candidate_id}: deterministic conformance gates failed (pass --force to override)"
            )));
        }

        let run_row = tx
            .query_opt(
                "SELECT state, winner_candidate_id FROM qm.candidate_runs WHERE run_id = $1 FOR UPDATE",
                &[&run_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock candidate run for winner selection",
                source,
            })?;
        let Some(run_row) = run_row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate run {run_id}")));
        };
        let run_state: String = run_row.get(0);
        let existing_winner: Option<String> = run_row.get(1);
        if run_state == "selected" && existing_winner.as_deref() != Some(candidate_id.as_str()) {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "candidate run {run_id} already selected winner {}",
                existing_winner.unwrap_or_default()
            )));
        }

        tx.execute(
            "UPDATE qm.candidates SET state = 'winner', updated_at = $2 WHERE candidate_id = $1",
            &[&candidate_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark winner candidate",
            source,
        })?;

        tx.execute(
            "UPDATE qm.candidates \
             SET state = 'eliminated', updated_at = $3 \
             WHERE run_id = $1 AND candidate_id <> $2 AND state NOT IN ('cleaned')",
            &[&run_id, &candidate_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark losing candidates eliminated",
            source,
        })?;

        tx.execute(
            "UPDATE qm.candidate_runs \
             SET state = 'selected', winner_candidate_id = $2, updated_at = $3, completed_at = COALESCE(completed_at, $3) \
             WHERE run_id = $1",
            &[&run_id, &candidate_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark candidate run selected",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "winner_candidate_id": candidate_id,
            "winner_index": candidate_index,
            "reason": reason,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_SELECTED,
            "task",
            &task_id,
            &actor,
            &payload,
            now,
        )
        .await?;

        let updated = load_candidate_run_by_id_tx(&tx, &run_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("candidate run {run_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit select_candidate_winner transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Marks one eliminated/failed candidate as `cleaned` after its Herdr pane
    /// and git worktree/branch have been removed.
    pub async fn mark_candidate_cleaned(
        &self,
        candidate_id: &str,
        detail: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<CandidateEntry, StoreError> {
        let candidate_id = require_candidate_id(candidate_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin mark_candidate_cleaned transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT run_id, task_id, candidate_index FROM qm.candidates WHERE candidate_id = $1 FOR UPDATE",
                &[&candidate_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock candidate for cleanup",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("candidate {candidate_id}")));
        };
        let run_id: String = row.get(0);
        let task_id: String = row.get(1);
        let candidate_index: i32 = row.get(2);

        tx.execute(
            "UPDATE qm.candidates SET state = 'cleaned', updated_at = $2 WHERE candidate_id = $1",
            &[&candidate_id, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark candidate cleaned",
            source,
        })?;

        let event_id = self.next_protocol_id("evt")?;
        let payload = json!({
            "run_id": run_id,
            "candidate_id": candidate_id,
            "candidate_index": candidate_index,
            "detail": detail,
        });
        let _ = append_event_with_id_tx(
            &tx,
            &event_id,
            EVENT_CANDIDATE_CLEANED,
            "task",
            &task_id,
            actor.trim(),
            &payload,
            now,
        )
        .await?;

        let updated = load_candidate_by_id_tx(&tx, &candidate_id)
            .await?
            .ok_or_else(|| StoreError::NotFound(format!("candidate {candidate_id}")))?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit mark_candidate_cleaned transaction",
            source,
        })?;
        Ok(updated)
    }
}

fn require_run_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_candidate_run_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "candidate run id {trimmed:?} must match ^cnd-[0-9a-f]{{12}}$"
        )));
    }
    Ok(trimmed.to_string())
}

fn require_candidate_id(id: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if !is_valid_candidate_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "candidate id {trimmed:?} must match ^cand-[0-9a-f]{{12}}$"
        )));
    }
    Ok(trimmed.to_string())
}

pub(crate) async fn load_latest_candidate_run_tx(
    tx: &Transaction<'_>,
    task_id: &str,
) -> Result<Option<CandidateRun>, StoreError> {
    let runs = load_candidate_runs_tx(tx, Some(task_id), false, 1).await?;
    Ok(runs.into_iter().next())
}

pub(crate) async fn load_candidate_run_by_id_tx(
    tx: &Transaction<'_>,
    run_id: &str,
) -> Result<Option<CandidateRun>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT run_id, task_id, state, candidate_count, winner_candidate_id, \
                    reviewer_pane_id, reviewer_agent_name, actor, event_id, \
                    created_at, updated_at, completed_at \
             FROM qm.candidate_runs \
             WHERE run_id = $1",
            &[&run_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load candidate run by id",
            source,
        })?;
    let Some(row) = row else {
        return Ok(None);
    };
    let mut run = scan_candidate_run_row(&row)?;
    run.candidates = load_candidates_for_run_tx(tx, &run.run_id).await?;
    Ok(Some(run))
}

pub(crate) async fn load_candidate_runs_tx(
    tx: &Transaction<'_>,
    task_id: Option<&str>,
    active_only: bool,
    limit: i64,
) -> Result<Vec<CandidateRun>, StoreError> {
    let rows = match (task_id, active_only) {
        (Some(tid), true) => {
            tx.query(
                "SELECT run_id, task_id, state, candidate_count, winner_candidate_id, \
                        reviewer_pane_id, reviewer_agent_name, actor, event_id, \
                        created_at, updated_at, completed_at \
                 FROM qm.candidate_runs \
                 WHERE task_id = $1 AND state IN ('running', 'gating', 'reviewing') \
                 ORDER BY created_at DESC, run_id DESC \
                 LIMIT $2",
                &[&tid, &limit],
            )
            .await
        }
        (Some(tid), false) => {
            tx.query(
                "SELECT run_id, task_id, state, candidate_count, winner_candidate_id, \
                        reviewer_pane_id, reviewer_agent_name, actor, event_id, \
                        created_at, updated_at, completed_at \
                 FROM qm.candidate_runs \
                 WHERE task_id = $1 \
                 ORDER BY created_at DESC, run_id DESC \
                 LIMIT $2",
                &[&tid, &limit],
            )
            .await
        }
        (None, true) => {
            tx.query(
                "SELECT run_id, task_id, state, candidate_count, winner_candidate_id, \
                        reviewer_pane_id, reviewer_agent_name, actor, event_id, \
                        created_at, updated_at, completed_at \
                 FROM qm.candidate_runs \
                 WHERE state IN ('running', 'gating', 'reviewing') \
                 ORDER BY created_at DESC, run_id DESC \
                 LIMIT $1",
                &[&limit],
            )
            .await
        }
        (None, false) => {
            tx.query(
                "SELECT run_id, task_id, state, candidate_count, winner_candidate_id, \
                        reviewer_pane_id, reviewer_agent_name, actor, event_id, \
                        created_at, updated_at, completed_at \
                 FROM qm.candidate_runs \
                 ORDER BY created_at DESC, run_id DESC \
                 LIMIT $1",
                &[&limit],
            )
            .await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "list candidate runs",
        source,
    })?;

    if rows.is_empty() {
        return Ok(Vec::new());
    }

    let mut runs = Vec::with_capacity(rows.len());
    let mut run_ids = Vec::with_capacity(rows.len());
    for row in &rows {
        let run = scan_candidate_run_row(row)?;
        run_ids.push(run.run_id.clone());
        runs.push(run);
    }

    let cand_rows = tx
        .query(
            "SELECT candidate_id, run_id, task_id, candidate_index, agent_name, agent_kind, \
                    model, workspace_id, pane_id, tab_id, worktree_path, branch, head_sha, \
                    state, gate_passed, gate_summary, gate_artifact_ids::text, \
                    dispatch_event_id, created_at, updated_at \
             FROM qm.candidates \
             WHERE run_id = ANY($1) \
             ORDER BY run_id ASC, candidate_index ASC",
            &[&run_ids],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load candidates for runs",
            source,
        })?;

    let mut by_run: BTreeMap<String, Vec<CandidateEntry>> = BTreeMap::new();
    for r in &cand_rows {
        let c = scan_candidate_row(r)?;
        by_run.entry(c.run_id.clone()).or_default().push(c);
    }
    for run in &mut runs {
        if let Some(list) = by_run.remove(&run.run_id) {
            run.candidates = list;
        }
    }
    Ok(runs)
}

async fn load_candidates_for_run_tx(
    tx: &Transaction<'_>,
    run_id: &str,
) -> Result<Vec<CandidateEntry>, StoreError> {
    let rows = tx
        .query(
            "SELECT candidate_id, run_id, task_id, candidate_index, agent_name, agent_kind, \
                    model, workspace_id, pane_id, tab_id, worktree_path, branch, head_sha, \
                    state, gate_passed, gate_summary, gate_artifact_ids::text, \
                    dispatch_event_id, created_at, updated_at \
             FROM qm.candidates \
             WHERE run_id = $1 \
             ORDER BY candidate_index ASC",
            &[&run_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load candidates for run",
            source,
        })?;
    rows.iter().map(scan_candidate_row).collect()
}

async fn load_candidate_by_id_tx(
    tx: &Transaction<'_>,
    candidate_id: &str,
) -> Result<Option<CandidateEntry>, StoreError> {
    let row = tx
        .query_opt(
            "SELECT candidate_id, run_id, task_id, candidate_index, agent_name, agent_kind, \
                    model, workspace_id, pane_id, tab_id, worktree_path, branch, head_sha, \
                    state, gate_passed, gate_summary, gate_artifact_ids::text, \
                    dispatch_event_id, created_at, updated_at \
             FROM qm.candidates \
             WHERE candidate_id = $1",
            &[&candidate_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load candidate by id",
            source,
        })?;
    row.as_ref().map(scan_candidate_row).transpose()
}

fn scan_candidate_run_row(row: &Row) -> Result<CandidateRun, StoreError> {
    let state_raw: String = row.get(2);
    let created_at: SystemTime = row.get(9);
    let updated_at: SystemTime = row.get(10);
    let completed_at: Option<SystemTime> = row.get(11);
    Ok(CandidateRun {
        run_id: row.get(0),
        task_id: row.get(1),
        state: CandidateRunState::parse(&state_raw)?,
        candidate_count: row.get(3),
        winner_candidate_id: row.get(4),
        reviewer_pane_id: row.get(5),
        reviewer_agent_name: row.get(6),
        actor: row.get(7),
        event_id: row.get(8),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
        completed_at: completed_at.map(format_system_time_rfc3339),
        candidates: Vec::new(),
    })
}

fn scan_candidate_row(row: &Row) -> Result<CandidateEntry, StoreError> {
    let state_raw: String = row.get(13);
    let gate_ids_raw: String = row.get(16);
    let gate_artifact_ids: Vec<String> = serde_json::from_str(&gate_ids_raw).unwrap_or_default();
    let created_at: SystemTime = row.get(18);
    let updated_at: SystemTime = row.get(19);
    Ok(CandidateEntry {
        candidate_id: row.get(0),
        run_id: row.get(1),
        task_id: row.get(2),
        candidate_index: row.get(3),
        agent_name: row.get(4),
        agent_kind: row.get(5),
        model: row.get(6),
        workspace_id: row.get(7),
        pane_id: row.get(8),
        tab_id: row.get(9),
        worktree_path: row.get(10),
        branch: row.get(11),
        head_sha: row.get(12),
        state: CandidateState::parse(&state_raw)?,
        gate_passed: row.get(14),
        gate_summary: row.get(15),
        gate_artifact_ids,
        dispatch_event_id: row.get(17),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}
