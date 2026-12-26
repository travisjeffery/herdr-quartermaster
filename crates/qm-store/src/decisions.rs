//! Postgres read/write operations for operator decisions (`qm.decisions`).
//!
//! Provides `get_decision`, `list_decisions`, `answer_decision`, and
//! `withdraw_decision` so open decisions (imported or newly opened) can be
//! cleanly resolved instead of remaining permanently stuck in `catchup`.

use std::time::SystemTime;

use qm_core::{
    format_system_time_rfc3339, require_decision_id, require_task_id, truncate_to_micros,
    validate_decision_text, AnswerDecisionInput, Decision, DecisionState, DomainError, TaskStatus,
    WithdrawDecisionInput, DECISION_MAX_ACTOR_CHARS, DECISION_MAX_ANSWER_CHARS,
    DECISION_MAX_VIA_CHARS, EVENT_DECISION_ANSWERED, EVENT_DECISION_WITHDRAWN,
};
use serde_json::json;
use tokio_postgres::{IsolationLevel, Row};

use crate::error::StoreError;
use crate::store::Store;
use crate::write::{append_event_tx, WriteStore};

pub(crate) const SELECT_DECISION_COLS: &str = "\
    d.id, d.kind, d.task_id, t.status, d.subject, d.class, d.state, \
    d.question, d.answer, d.answered_by, d.via, d.opened_at, d.resolved_at, \
    d.deadline_fired_at, d.deadline_outcome, d.deadline_canceled_at, d.deadline_canceled_by";

impl Store {
    /// Reads one decision row by ID (`dec-<12 hex>`).
    pub async fn get_decision(&self, id: &str) -> Result<Decision, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_decision(&mut client, id).await
    }

    /// Lists operator decisions (`state = 'open'` by default; `include_resolved = true`
    /// returns all states), optionally filtered by `task_id`.
    pub async fn list_decisions(
        &self,
        include_resolved: bool,
        task_id: Option<&str>,
        limit: i64,
    ) -> Result<Vec<Decision>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_decisions(&mut client, include_resolved, task_id, limit).await
    }
}

impl WriteStore {
    pub async fn get_decision(&self, id: &str) -> Result<Decision, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_decision(&mut client, id).await
    }

    pub async fn list_decisions(
        &self,
        include_resolved: bool,
        task_id: Option<&str>,
        limit: i64,
    ) -> Result<Vec<Decision>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_decisions(&mut client, include_resolved, task_id, limit).await
    }

    /// Answers an open decision (`state: open -> answered`, sets `resolved_at`),
    /// and appends a canonical `decision.answered` event to `qm.events`.
    pub async fn answer_decision(
        &self,
        input: &AnswerDecisionInput,
    ) -> Result<Decision, StoreError> {
        let id = require_decision_id(&input.decision_id)?;
        let answer =
            validate_decision_text("answer", &input.answer, DECISION_MAX_ANSWER_CHARS, false)?;
        let actor = validate_decision_text("actor", &input.actor, DECISION_MAX_ACTOR_CHARS, false)?;
        let via = validate_decision_text("via", &input.via, DECISION_MAX_VIA_CHARS, true)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin answer_decision transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT state, task_id FROM qm.decisions WHERE id = $1 FOR UPDATE",
                &[&id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock decision for answer",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("decision {id}")));
        };
        let raw_state: String = row.get(0);
        let state = DecisionState::parse(&raw_state)?;
        let task_id: Option<String> = row.get(1);
        if state != DecisionState::Open {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot answer decision {id}: state is already {state}"
            )));
        }

        tx.execute(
            "UPDATE qm.decisions \
             SET state = 'answered', \
                 answer = $2, \
                 answered_by = $3, \
                 via = $4, \
                 resolved_at = $5 \
             WHERE id = $1",
            &[&id, &answer, &actor, &via, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update decision to answered",
            source,
        })?;

        append_event_tx(
            &tx,
            EVENT_DECISION_ANSWERED,
            "decision",
            &id,
            &actor,
            &json!({
                "decision_id": id,
                "task_id": task_id,
                "answer": answer,
                "via": via,
            }),
            now,
        )
        .await?;

        let updated = tx
            .query_one(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     WHERE d.id = $1"
                ),
                &[&id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "reload answered decision",
                source,
            })?;
        let decision = scan_decision(&updated)?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit answer_decision transaction",
            source,
        })?;
        Ok(decision)
    }

    /// Withdraws an open decision (`state: open -> withdrawn`, sets `resolved_at`),
    /// and appends a canonical `decision.withdrawn` event to `qm.events`.
    pub async fn withdraw_decision(
        &self,
        input: &WithdrawDecisionInput,
    ) -> Result<Decision, StoreError> {
        let id = require_decision_id(&input.decision_id)?;
        let reason =
            validate_decision_text("reason", &input.reason, DECISION_MAX_ANSWER_CHARS, true)?;
        let actor = validate_decision_text("actor", &input.actor, DECISION_MAX_ACTOR_CHARS, false)?;
        let via = validate_decision_text("via", &input.via, DECISION_MAX_VIA_CHARS, true)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(|| self.now()));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin withdraw_decision transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT state, task_id FROM qm.decisions WHERE id = $1 FOR UPDATE",
                &[&id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock decision for withdraw",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("decision {id}")));
        };
        let raw_state: String = row.get(0);
        let state = DecisionState::parse(&raw_state)?;
        let task_id: Option<String> = row.get(1);
        if state != DecisionState::Open {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot withdraw decision {id}: state is already {state}"
            )));
        }

        tx.execute(
            "UPDATE qm.decisions \
             SET state = 'withdrawn', \
                 answer = $2, \
                 answered_by = $3, \
                 via = $4, \
                 resolved_at = $5 \
             WHERE id = $1",
            &[&id, &reason, &actor, &via, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update decision to withdrawn",
            source,
        })?;

        append_event_tx(
            &tx,
            EVENT_DECISION_WITHDRAWN,
            "decision",
            &id,
            &actor,
            &json!({
                "decision_id": id,
                "task_id": task_id,
                "reason": reason,
                "via": via,
            }),
            now,
        )
        .await?;

        let updated = tx
            .query_one(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     WHERE d.id = $1"
                ),
                &[&id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "reload withdrawn decision",
                source,
            })?;
        let decision = scan_decision(&updated)?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit withdraw_decision transaction",
            source,
        })?;
        Ok(decision)
    }
}

async fn fetch_decision(
    client: &mut deadpool_postgres::Object,
    id: &str,
) -> Result<Decision, StoreError> {
    let id = require_decision_id(id)?;
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin get_decision transaction",
            source,
        })?;
    let row = tx
        .query_opt(
            &format!(
                "SELECT {SELECT_DECISION_COLS} \
                 FROM qm.decisions d \
                 LEFT JOIN qm.tasks t ON t.id = d.task_id \
                 WHERE d.id = $1"
            ),
            &[&id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read qm.decisions by id",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit get_decision transaction",
        source,
    })?;
    let Some(row) = row else {
        return Err(StoreError::NotFound(format!("decision {id}")));
    };
    scan_decision(&row)
}

async fn fetch_decisions(
    client: &mut deadpool_postgres::Object,
    include_resolved: bool,
    task_id: Option<&str>,
    limit: i64,
) -> Result<Vec<Decision>, StoreError> {
    if limit < 0 {
        return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
    }
    let clean_task = match task_id.map(str::trim).filter(|s| !s.is_empty()) {
        Some(tid) => Some(require_task_id(tid, "task id")?),
        None => None,
    };

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_decisions transaction",
            source,
        })?;

    let rows = match (include_resolved, clean_task.as_deref()) {
        (false, None) => {
            tx.query(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     WHERE d.state = 'open' \
                     ORDER BY d.opened_at ASC, d.id ASC \
                     LIMIT $1"
                ),
                &[&limit],
            )
            .await
        }
        (true, None) => {
            tx.query(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     ORDER BY (d.state = 'open') DESC, d.opened_at DESC, d.id ASC \
                     LIMIT $1"
                ),
                &[&limit],
            )
            .await
        }
        (false, Some(tid)) => {
            tx.query(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     WHERE d.state = 'open' AND d.task_id = $1 \
                     ORDER BY d.opened_at ASC, d.id ASC \
                     LIMIT $2"
                ),
                &[&tid, &limit],
            )
            .await
        }
        (true, Some(tid)) => {
            tx.query(
                &format!(
                    "SELECT {SELECT_DECISION_COLS} \
                     FROM qm.decisions d \
                     LEFT JOIN qm.tasks t ON t.id = d.task_id \
                     WHERE d.task_id = $1 \
                     ORDER BY (d.state = 'open') DESC, d.opened_at DESC, d.id ASC \
                     LIMIT $2"
                ),
                &[&tid, &limit],
            )
            .await
        }
    }
    .map_err(|source| StoreError::Query {
        context: "list qm.decisions",
        source,
    })?;

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_decisions transaction",
        source,
    })?;

    rows.iter().map(scan_decision).collect()
}

pub(crate) fn scan_decision(r: &Row) -> Result<Decision, StoreError> {
    let raw_task_status: Option<String> = r.get(3);
    let task_status = raw_task_status
        .as_deref()
        .map(TaskStatus::parse)
        .transpose()?;
    let raw_state: String = r.get(6);
    let state = DecisionState::parse(&raw_state)?;
    let opened_at: SystemTime = r.get(11);
    let resolved_at: Option<SystemTime> = r.get(12);
    let deadline_fired_at: Option<SystemTime> = r.get(13);
    let deadline_canceled_at: Option<SystemTime> = r.get(15);

    Ok(Decision {
        id: r.get(0),
        kind: r.get(1),
        task_id: r.get(2),
        task_status,
        subject: r.get(4),
        class: r.get(5),
        state,
        question: r.get(7),
        answer: r.get(8),
        answered_by: r.get(9),
        via: r.get(10),
        opened_at: format_system_time_rfc3339(opened_at),
        resolved_at: resolved_at.map(format_system_time_rfc3339),
        deadline_fired_at: deadline_fired_at.map(format_system_time_rfc3339),
        deadline_outcome: r.get(14),
        deadline_canceled_at: deadline_canceled_at.map(format_system_time_rfc3339),
        deadline_canceled_by: r.get(16),
    })
}
