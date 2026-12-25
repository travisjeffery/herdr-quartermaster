use std::collections::HashSet;
use std::time::{Duration, SystemTime};

use qm_core::{
    advisory_lock_id, file_claim_lease_fields, format_broadcast_note, format_system_time_rfc3339,
    is_valid_message_id, is_valid_message_kind, mint_protocol_id, normalize_file_claim_path,
    project_effective_state, require_message_id, require_task_id, truncate_to_micros,
    validate_message_text, validate_within_bounds, ActiveFileClaim, AnswerMessageInput,
    AskQuestionInput, BroadcastInput, DomainError, FileClaimInput, FileClaimResult, HandoffInput,
    InterfaceProposalInput, LeaseAcquireInput, LeaseReleaseInput, Message, MessageKind,
    MessageState, PickupHandoffInput, PrimeSiblingInbox, ReleaseFileClaimInput, SendTellInput,
    SettleMessagesReport, SiblingActivityItem, SteerDrainResult, SteerItem,
    BROADCAST_DEFAULT_TTL_SECS, BROADCAST_MAX_TTL_SECS, BROADCAST_MIN_TTL_SECS,
    DEFAULT_PRIME_SIBLING_LIMIT, EVENT_MESSAGE_ACKNOWLEDGED, EVENT_MESSAGE_ANSWERED,
    EVENT_MESSAGE_DEFAULTED, EVENT_MESSAGE_EXPIRED, EVENT_MESSAGE_HOOK_DELIVERED,
    EVENT_MESSAGE_PICKED_UP, EVENT_MESSAGE_SENT, EVENT_MESSAGE_WITHDRAWN,
    FILE_CLAIM_DEFAULT_TTL_SECS, HANDOFF_DEFAULT_WITHIN_SECS, HANDOFF_MAX_WITHIN_SECS,
    LEASE_STATE_HELD, MESSAGE_MAX_ANSWER_CHARS, MESSAGE_MAX_BODY_CHARS, MESSAGE_MAX_DEFAULT_CHARS,
    MSG_KIND_BROADCAST, MSG_KIND_FILE_CLAIM, MSG_KIND_HANDOFF, MSG_KIND_INTERFACE_PROPOSAL,
    MSG_KIND_QUESTION, MSG_KIND_REVIEW_QUESTION, MSG_KIND_TELL, MSG_META_ANSWER_URGENT,
    MSG_META_URGENT, MSG_STATE_ACKNOWLEDGED, MSG_STATE_ANSWERED, MSG_STATE_DEFAULTED,
    MSG_STATE_EXPIRED, MSG_STATE_GRANTED, MSG_STATE_OPEN, MSG_STATE_PICKED_UP, MSG_STATE_WITHDRAWN,
    QUESTION_DEFAULT_WITHIN_SECS, QUESTION_MAX_WITHIN_SECS, QUESTION_MIN_WITHIN_SECS,
};
use serde_json::{json, Value};
use tokio_postgres::{IsolationLevel, Row, Transaction};

use crate::error::StoreError;
use crate::projections::{DELIVERY_CHANNEL_HOOK_ANSWER, DELIVERY_CHANNEL_HOOK_INBOUND};
use crate::store::Store;
use crate::write::{acquire_lease_tx, append_event_tx, release_lease_tx, WriteStore};

const SELECT_MESSAGE_COLS: &str = "\
    m.id, m.kind, m.state, m.from_task_id, m.from_actor, m.to_task_id, m.reply_to_id, \
    m.body, m.default_action, m.answer_body, m.answered_by, m.answered_at, \
    m.late_answer_body, m.late_answered_by, m.late_answered_at, \
    m.deadline_at, m.settled_at, m.picked_up_by_task, m.picked_up_by_actor, m.picked_up_at, \
    m.lease_resource, m.lease_id, m.round_key, m.metadata::text, m.created_at, m.updated_at, \
    (t.status = 'closed') AS to_task_closed";

impl Store {
    /// Reads one sibling message by ID (`msg-<12 hex>`), lazily projecting any
    /// passed deadline into `effective_state` without mutating the store.
    pub async fn get_message(&self, msg_id: &str) -> Result<Message, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_message(&mut client, msg_id, self.now()).await
    }

    /// Lists messages, optionally filtered by task (`to_task_id` or `from_task_id`)
    /// and/or `kind`, with lazy deadline projection.
    pub async fn list_messages(
        &self,
        task_id: Option<&str>,
        kind: Option<&str>,
        include_settled: bool,
        limit: i64,
    ) -> Result<Vec<Message>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_messages(
            &mut client,
            task_id,
            kind,
            include_settled,
            limit,
            self.now(),
        )
        .await
    }
}

impl WriteStore {
    pub async fn get_message(&self, msg_id: &str) -> Result<Message, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_message(&mut client, msg_id, self.now()).await
    }

    pub async fn list_messages(
        &self,
        task_id: Option<&str>,
        kind: Option<&str>,
        include_settled: bool,
        limit: i64,
    ) -> Result<Vec<Message>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_messages(
            &mut client,
            task_id,
            kind,
            include_settled,
            limit,
            self.now(),
        )
        .await
    }

    /// Lazily settles any overdue `question`, `review_question`,
    /// `interface_proposal`, `broadcast`, or `handoff` rows touching `task_id`
    /// (or globally when `task_id` is `None`). No daemon or timer is required.
    pub async fn settle_messages(
        &self,
        task_id: Option<&str>,
        now: Option<SystemTime>,
    ) -> Result<SettleMessagesReport, StoreError> {
        let task_id = match task_id.map(str::trim).filter(|s| !s.is_empty()) {
            Some(id) => Some(require_task_id(id, "task id")?),
            None => None,
        };
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin settle_messages transaction",
                source,
            })?;
        let filter_slice: Option<Vec<&str>> = task_id.as_deref().map(|id| vec![id]);
        let report = settle_overdue_messages_tx(&tx, filter_slice.as_deref(), now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit settle_messages transaction",
            source,
        })?;
        Ok(report)
    }

    /// Records a direct store-and-forward `tell` message addressed to `to_task_id`.
    pub async fn send_tell(&self, input: &SendTellInput) -> Result<Message, StoreError> {
        let to_task_id = require_task_id(&input.to_task_id, "recipient task id")?;
        let from_task_id = normalize_optional_task_id(input.from_task_id.as_deref())?;
        let from_actor = input.from_actor.trim().to_string();
        let body = validate_message_text("message text", &input.body, MESSAGE_MAX_BODY_CHARS)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin send_tell transaction",
                source,
            })?;

        verify_task_exists_tx(&tx, &to_task_id).await?;
        if let Some(ref fid) = from_task_id {
            verify_task_exists_tx(&tx, fid).await?;
        }
        let touch = collect_task_refs(&to_task_id, from_task_id.as_deref());
        let _ = settle_overdue_messages_tx(&tx, Some(&touch), now).await?;

        let msg_id = mint_protocol_id("msg")?;
        let metadata = if input.urgent {
            json!({ MSG_META_URGENT: true })
        } else {
            json!({})
        };
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_TELL,
                state: MSG_STATE_OPEN,
                from_task_id: from_task_id.as_deref(),
                from_actor: &from_actor,
                to_task_id: &to_task_id,
                reply_to_id: None,
                body: &body,
                default_action: "",
                deadline_at: None,
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &metadata,
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &from_actor,
            &json!({
                "kind": MSG_KIND_TELL,
                "from_task_id": from_task_id,
                "to_task_id": to_task_id,
                "urgent": input.urgent,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit send_tell transaction",
            source,
        })?;
        Ok(msg)
    }

    /// Records a sibling `question` with a mandatory `default_action` and
    /// deadline (`within_seconds`, default 30m, 1m..=24h).
    pub async fn ask_question(&self, input: &AskQuestionInput) -> Result<Message, StoreError> {
        let to_task_id = require_task_id(&input.to_task_id, "recipient task id")?;
        let from_task_id = normalize_optional_task_id(input.from_task_id.as_deref())?;
        let from_actor = input.from_actor.trim().to_string();
        let body = validate_message_text("question", &input.question, MESSAGE_MAX_BODY_CHARS)?;
        let default_action =
            validate_message_text("default", &input.default_action, MESSAGE_MAX_DEFAULT_CHARS)?;
        let within = validate_within_bounds(
            "within",
            input.within_seconds.unwrap_or(QUESTION_DEFAULT_WITHIN_SECS),
            QUESTION_MIN_WITHIN_SECS,
            QUESTION_MAX_WITHIN_SECS,
        )?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let deadline_at = truncate_to_micros(now + Duration::from_secs(within as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin ask_question transaction",
                source,
            })?;

        let to_status = verify_task_exists_tx(&tx, &to_task_id).await?;
        if to_status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot ask closed task {to_task_id}"
            )));
        }
        if let Some(ref fid) = from_task_id {
            verify_task_exists_tx(&tx, fid).await?;
        }
        let touch = collect_task_refs(&to_task_id, from_task_id.as_deref());
        let _ = settle_overdue_messages_tx(&tx, Some(&touch), now).await?;

        let msg_id = mint_protocol_id("msg")?;
        let mut metadata = json!({ "within_seconds": within });
        if input.urgent {
            metadata[MSG_META_URGENT] = Value::Bool(true);
        }
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_QUESTION,
                state: MSG_STATE_OPEN,
                from_task_id: from_task_id.as_deref(),
                from_actor: &from_actor,
                to_task_id: &to_task_id,
                reply_to_id: None,
                body: &body,
                default_action: &default_action,
                deadline_at: Some(deadline_at),
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &metadata,
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &from_actor,
            &json!({
                "kind": MSG_KIND_QUESTION,
                "from_task_id": from_task_id,
                "to_task_id": to_task_id,
                "deadline_at": format_system_time_rfc3339(deadline_at),
                "urgent": input.urgent,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit ask_question transaction",
            source,
        })?;
        Ok(msg)
    }

    /// Records a lightweight store-and-forward `interface_proposal` (degraded
    /// to turn latency; same mandatory default + lazy deadline semantics as
    /// `ask_question`, with no negotiation engine).
    pub async fn propose_interface(
        &self,
        input: &InterfaceProposalInput,
    ) -> Result<Message, StoreError> {
        let to_task_id = require_task_id(&input.to_task_id, "recipient task id")?;
        let from_task_id = normalize_optional_task_id(input.from_task_id.as_deref())?;
        let from_actor = input.from_actor.trim().to_string();
        let body = validate_message_text("proposal", &input.proposal, MESSAGE_MAX_BODY_CHARS)?;
        let location = validate_message_text("location", &input.location, 500)?;
        let default_action =
            validate_message_text("default", &input.default_action, MESSAGE_MAX_DEFAULT_CHARS)?;
        let within = validate_within_bounds(
            "within",
            input.within_seconds.unwrap_or(QUESTION_DEFAULT_WITHIN_SECS),
            QUESTION_MIN_WITHIN_SECS,
            QUESTION_MAX_WITHIN_SECS,
        )?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let deadline_at = truncate_to_micros(now + Duration::from_secs(within as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin propose_interface transaction",
                source,
            })?;

        let to_status = verify_task_exists_tx(&tx, &to_task_id).await?;
        if to_status == "closed" {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "cannot propose interface to closed task {to_task_id}"
            )));
        }
        if let Some(ref fid) = from_task_id {
            verify_task_exists_tx(&tx, fid).await?;
        }
        let touch = collect_task_refs(&to_task_id, from_task_id.as_deref());
        let _ = settle_overdue_messages_tx(&tx, Some(&touch), now).await?;

        let msg_id = mint_protocol_id("msg")?;
        let mut metadata = json!({
            "location": location,
            "within_seconds": within,
        });
        if input.urgent {
            metadata[MSG_META_URGENT] = Value::Bool(true);
        }
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_INTERFACE_PROPOSAL,
                state: MSG_STATE_OPEN,
                from_task_id: from_task_id.as_deref(),
                from_actor: &from_actor,
                to_task_id: &to_task_id,
                reply_to_id: None,
                body: &body,
                default_action: &default_action,
                deadline_at: Some(deadline_at),
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &metadata,
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &from_actor,
            &json!({
                "kind": MSG_KIND_INTERFACE_PROPOSAL,
                "from_task_id": from_task_id,
                "to_task_id": to_task_id,
                "location": location,
                "deadline_at": format_system_time_rfc3339(deadline_at),
                "urgent": input.urgent,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit propose_interface transaction",
            source,
        })?;
        Ok(msg)
    }

    /// Answers a `question`, `review_question`, or `interface_proposal`.
    ///
    /// Lazily settles any passed deadline first: if the deadline already passed,
    /// the default stands (`state = 'defaulted'`) and the answer is recorded
    /// once as a clearly-labelled late answer (`late_answer_body`). A second
    /// answer of any kind is refused.
    pub async fn answer_message(&self, input: &AnswerMessageInput) -> Result<Message, StoreError> {
        let msg_id = require_message_id(&input.message_id)?;
        let actor = input.actor.trim().to_string();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("answer actor is required".to_string()).into());
        }
        let answer = validate_message_text("answer", &input.answer, MESSAGE_MAX_ANSWER_CHARS)?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin answer_message transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT id, kind, state, from_task_id, to_task_id, deadline_at, \
                        late_answered_at \
                 FROM qm.messages \
                 WHERE id = $1 \
                 FOR UPDATE",
                &[&msg_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock message for answer",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("message {msg_id}")));
        };

        let kind: String = row.get(1);
        let mut state: String = row.get(2);
        let from_task_id: Option<String> = row.get(3);
        let to_task_id: String = row.get(4);
        let deadline_at: Option<SystemTime> = row.get(5);
        let late_answered_at: Option<SystemTime> = row.get(6);

        if !matches!(
            kind.as_str(),
            MSG_KIND_QUESTION | MSG_KIND_REVIEW_QUESTION | MSG_KIND_INTERFACE_PROPOSAL
        ) {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "message {msg_id} is kind {kind:?} and cannot be answered"
            )));
        }

        // Lazily settle this message's own deadline first so default always wins on time.
        if state == MSG_STATE_OPEN {
            let to_closed: bool = tx
                .query_one(
                    "SELECT status = 'closed' FROM qm.tasks WHERE id = $1",
                    &[&to_task_id],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "check recipient task status",
                    source,
                })?
                .get(0);
            if to_closed || deadline_at.is_some_and(|d| d <= now) {
                let settled = deadline_at.map(|d| d.min(now)).unwrap_or(now);
                tx.execute(
                    "UPDATE qm.messages \
                     SET state = $2, settled_at = $3, updated_at = $4 \
                     WHERE id = $1",
                    &[&msg_id, &MSG_STATE_DEFAULTED, &settled, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "settle overdue question before answer",
                    source,
                })?;
                append_event_tx(
                    &tx,
                    EVENT_MESSAGE_DEFAULTED,
                    "message",
                    &msg_id,
                    "system",
                    &json!({
                        "kind": kind,
                        "to_task_id": to_task_id,
                        "from_task_id": from_task_id,
                        "reason": if to_closed { "recipient_closed" } else { "deadline_passed" },
                    }),
                    now,
                )
                .await?;
                state = MSG_STATE_DEFAULTED.to_string();
            }
        }

        match state.as_str() {
            MSG_STATE_OPEN => {
                if input.urgent {
                    tx.execute(
                        "UPDATE qm.messages \
                         SET state = $2, answer_body = $3, answered_by = $4, \
                             answered_at = $5, settled_at = $5, updated_at = $5, \
                             metadata = jsonb_set(metadata, ARRAY[$6::text], 'true'::jsonb, true) \
                         WHERE id = $1",
                        &[
                            &msg_id,
                            &MSG_STATE_ANSWERED,
                            &answer,
                            &actor,
                            &now,
                            &MSG_META_ANSWER_URGENT,
                        ],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "record urgent in-time message answer",
                        source,
                    })?;
                } else {
                    tx.execute(
                        "UPDATE qm.messages \
                         SET state = $2, answer_body = $3, answered_by = $4, \
                             answered_at = $5, settled_at = $5, updated_at = $5 \
                         WHERE id = $1",
                        &[&msg_id, &MSG_STATE_ANSWERED, &answer, &actor, &now],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "record in-time message answer",
                        source,
                    })?;
                }
                append_event_tx(
                    &tx,
                    EVENT_MESSAGE_ANSWERED,
                    "message",
                    &msg_id,
                    &actor,
                    &json!({
                        "kind": kind,
                        "late": false,
                        "to_task_id": to_task_id,
                        "from_task_id": from_task_id,
                        "urgent": input.urgent,
                    }),
                    now,
                )
                .await?;
            }
            MSG_STATE_DEFAULTED => {
                if late_answered_at.is_some() {
                    tx.rollback().await.ok();
                    return Err(StoreError::Conflict(format!(
                        "message {msg_id} already defaulted and already received a late answer"
                    )));
                }
                if input.urgent {
                    tx.execute(
                        "UPDATE qm.messages \
                         SET late_answer_body = $2, late_answered_by = $3, \
                             late_answered_at = $4, updated_at = $4, \
                             metadata = jsonb_set(metadata, ARRAY[$5::text], 'true'::jsonb, true) \
                         WHERE id = $1",
                        &[&msg_id, &answer, &actor, &now, &MSG_META_ANSWER_URGENT],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "record urgent late answer after default",
                        source,
                    })?;
                } else {
                    tx.execute(
                        "UPDATE qm.messages \
                         SET late_answer_body = $2, late_answered_by = $3, \
                             late_answered_at = $4, updated_at = $4 \
                         WHERE id = $1",
                        &[&msg_id, &answer, &actor, &now],
                    )
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "record late answer after default",
                        source,
                    })?;
                }
                append_event_tx(
                    &tx,
                    EVENT_MESSAGE_ANSWERED,
                    "message",
                    &msg_id,
                    &actor,
                    &json!({
                        "kind": kind,
                        "late": true,
                        "to_task_id": to_task_id,
                        "from_task_id": from_task_id,
                        "urgent": input.urgent,
                    }),
                    now,
                )
                .await?;
            }
            MSG_STATE_ANSWERED => {
                tx.rollback().await.ok();
                return Err(StoreError::Conflict(format!(
                    "message {msg_id} has already been answered"
                )));
            }
            other => {
                tx.rollback().await.ok();
                return Err(StoreError::InvalidTransition(format!(
                    "message {msg_id} is {other} and cannot be answered"
                )));
            }
        }

        let updated = fetch_message_tx(&tx, &msg_id, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit answer_message transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Marks an open direct `tell` message as `acknowledged` so it leaves the
    /// pending inbox on subsequent `prime` runs.
    pub async fn ack_message(
        &self,
        msg_id: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<Message, StoreError> {
        let msg_id = require_message_id(msg_id)?;
        let actor = actor.trim().to_string();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin ack_message transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT kind, state, to_task_id FROM qm.messages WHERE id = $1 FOR UPDATE",
                &[&msg_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock message for ack",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("message {msg_id}")));
        };
        let kind: String = row.get(0);
        let state: String = row.get(1);
        let to_task_id: String = row.get(2);

        if kind != MSG_KIND_TELL {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "ack only applies to tell messages ({msg_id} is {kind})"
            )));
        }
        if state == MSG_STATE_OPEN {
            tx.execute(
                "UPDATE qm.messages \
                 SET state = $2, settled_at = $3, updated_at = $3 \
                 WHERE id = $1",
                &[&msg_id, &MSG_STATE_ACKNOWLEDGED, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update tell message acknowledged",
                source,
            })?;
            append_event_tx(
                &tx,
                EVENT_MESSAGE_ACKNOWLEDGED,
                "message",
                &msg_id,
                &actor,
                &json!({ "to_task_id": to_task_id }),
                now,
            )
            .await?;
        }

        let updated = fetch_message_tx(&tx, &msg_id, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit ack_message transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Withdraws an open `broadcast`, `tell`, or `handoff` message.
    pub async fn withdraw_message(
        &self,
        msg_id: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<Message, StoreError> {
        let msg_id = require_message_id(msg_id)?;
        let actor = actor.trim().to_string();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin withdraw_message transaction",
                source,
            })?;

        let row = tx
            .query_opt(
                "SELECT kind, state, to_task_id FROM qm.messages WHERE id = $1 FOR UPDATE",
                &[&msg_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock message for withdraw",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("message {msg_id}")));
        };
        let kind: String = row.get(0);
        let state: String = row.get(1);
        let to_task_id: String = row.get(2);

        if !matches!(
            kind.as_str(),
            MSG_KIND_BROADCAST | MSG_KIND_TELL | MSG_KIND_HANDOFF
        ) {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "message {msg_id} ({kind}) cannot be withdrawn"
            )));
        }
        if state != MSG_STATE_WITHDRAWN {
            tx.execute(
                "UPDATE qm.messages \
                 SET state = $2, settled_at = $3, updated_at = $3 \
                 WHERE id = $1",
                &[&msg_id, &MSG_STATE_WITHDRAWN, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "withdraw message",
                source,
            })?;
            append_event_tx(
                &tx,
                EVENT_MESSAGE_WITHDRAWN,
                "message",
                &msg_id,
                &actor,
                &json!({ "kind": kind, "to_task_id": to_task_id }),
                now,
            )
            .await?;
        }

        let updated = fetch_message_tx(&tx, &msg_id, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit withdraw_message transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Records a durable plan `broadcast` addressed to `plan_task_id`, visible
    /// to `plan_task_id` and all its descendants at `prime`, and appends a
    /// `BROADCAST <msg-id>:` note to the plan task.
    pub async fn send_broadcast(&self, input: &BroadcastInput) -> Result<Message, StoreError> {
        let plan_task_id = require_task_id(&input.plan_task_id, "plan task id")?;
        let from_task_id = normalize_optional_task_id(input.from_task_id.as_deref())?;
        let from_actor = input.from_actor.trim().to_string();
        let body = validate_message_text("broadcast text", &input.body, MESSAGE_MAX_BODY_CHARS)?;
        let ttl = validate_within_bounds(
            "ttl",
            input.ttl_seconds.unwrap_or(BROADCAST_DEFAULT_TTL_SECS),
            BROADCAST_MIN_TTL_SECS,
            BROADCAST_MAX_TTL_SECS,
        )?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let expires_at = truncate_to_micros(now + Duration::from_secs(ttl as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin send_broadcast transaction",
                source,
            })?;

        // Lock task_notes before qm.tasks to match add_note/close lock ordering.
        let lock_id = advisory_lock_id("task_notes", &plan_task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire task_notes advisory lock for broadcast",
                source,
            })?;

        verify_task_exists_tx(&tx, &plan_task_id).await?;
        if let Some(ref fid) = from_task_id {
            verify_task_exists_tx(&tx, fid).await?;
        }
        let touch = collect_task_refs(&plan_task_id, from_task_id.as_deref());
        let _ = settle_overdue_messages_tx(&tx, Some(&touch), now).await?;

        let msg_id = mint_protocol_id("msg")?;
        let mut metadata = json!({ "ttl_seconds": ttl });
        if input.urgent {
            metadata[MSG_META_URGENT] = Value::Bool(true);
        }
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_BROADCAST,
                state: MSG_STATE_OPEN,
                from_task_id: from_task_id.as_deref(),
                from_actor: &from_actor,
                to_task_id: &plan_task_id,
                reply_to_id: None,
                body: &body,
                default_action: "",
                deadline_at: Some(expires_at),
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &metadata,
                now,
            },
        )
        .await?;

        let expires_str = format_system_time_rfc3339(expires_at);
        let note_body = format_broadcast_note(&msg.id, &from_actor, &expires_str, &body);
        append_message_note_tx(&tx, &plan_task_id, &from_actor, &note_body, now).await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &from_actor,
            &json!({
                "kind": MSG_KIND_BROADCAST,
                "plan_task_id": plan_task_id,
                "from_task_id": from_task_id,
                "expires_at": expires_str,
                "urgent": input.urgent,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit send_broadcast transaction",
            source,
        })?;
        Ok(msg)
    }

    /// Claims a file path for `task_id`, riding `qm.leases` on
    /// `file:<sha256_prefix>` for monotonic fencing and TTL expiry, and records
    /// a `file_claim` message referencing the granted lease — atomically inside
    /// a single Postgres transaction so lease and message can never split-brain.
    pub async fn claim_file(&self, input: &FileClaimInput) -> Result<FileClaimResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let clean_path = normalize_file_claim_path(&input.path)?;
        let why = validate_message_text("why", &input.why, 1000)?;
        let actor = input.actor.trim().to_string();
        let ttl = input.ttl_seconds.unwrap_or(FILE_CLAIM_DEFAULT_TTL_SECS);
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let (resource, purpose) = file_claim_lease_fields(&clean_path, &why);

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin claim_file transaction",
                source,
            })?;

        // Verify the task exists and acquire the lease + insert the file_claim
        // message atomically inside ONE transaction.
        let _ = verify_task_exists_tx(&tx, &task_id).await?;
        let lease_res = acquire_lease_tx(
            &tx,
            &LeaseAcquireInput {
                resource: resource.clone(),
                task_id: task_id.clone(),
                ttl_seconds: Some(ttl),
                purpose: Some(purpose),
                key: None,
                actor: actor.clone(),
                now: Some(now),
            },
        )
        .await?;

        let msg_id = mint_protocol_id("msg")?;
        let body = format!("File claim on {clean_path}: {why}");
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_FILE_CLAIM,
                state: MSG_STATE_GRANTED,
                from_task_id: Some(&task_id),
                from_actor: &actor,
                to_task_id: &task_id,
                reply_to_id: None,
                body: &body,
                default_action: "",
                deadline_at: None,
                lease_resource: &resource,
                lease_id: &lease_res.lease.lease_id,
                round_key: "",
                metadata: &json!({
                    "path": clean_path,
                    "why": why,
                    "fencing": lease_res.lease.fencing,
                    "expires_at": lease_res.lease.expires_at,
                }),
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &actor,
            &json!({
                "kind": MSG_KIND_FILE_CLAIM,
                "task_id": task_id,
                "path": clean_path,
                "lease_resource": resource,
                "lease_id": lease_res.lease.lease_id,
                "fencing": lease_res.lease.fencing,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit claim_file transaction",
            source,
        })?;

        Ok(FileClaimResult {
            message: msg,
            lease: lease_res,
            path: clean_path,
        })
    }

    /// Releases a file claim by file path or `msg-<12 hex>` ID, releasing the
    /// underlying `qm.leases` row and marking the claim message `withdrawn`
    /// atomically inside a single Postgres transaction.
    pub async fn release_file_claim(
        &self,
        input: &ReleaseFileClaimInput,
    ) -> Result<FileClaimResult, StoreError> {
        let task_id = require_task_id(&input.task_id, "task id")?;
        let actor = input.actor.trim().to_string();
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let target = input.target.trim();
        if target.is_empty() {
            return Err(DomainError::InvalidInput(
                "file path or message id is required".to_string(),
            )
            .into());
        }

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin release_file_claim transaction",
                source,
            })?;

        let (msg_id, lease_id, path) = if is_valid_message_id(target) {
            let msg = fetch_message_tx(&tx, target, now).await?;
            if msg.kind != MessageKind::FileClaim {
                return Err(StoreError::InvalidTransition(format!(
                    "message {} is {}, not a file_claim",
                    msg.id, msg.kind
                )));
            }
            let path = msg
                .metadata
                .get("path")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_string();
            (msg.id, msg.lease_id, path)
        } else {
            let clean_path = normalize_file_claim_path(target)?;
            let (resource, _) = file_claim_lease_fields(&clean_path, "");
            let lease_row = tx
                .query_opt(
                    "SELECT lease_id FROM qm.leases WHERE resource = $1",
                    &[&resource],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "lookup lease for file claim release",
                    source,
                })?;
            let Some(lease_row) = lease_row else {
                return Err(StoreError::LeaseNotFound(format!(
                    "{resource} has never been leased"
                )));
            };
            let lease_id: String = lease_row.get(0);
            let row = tx
                .query_opt(
                    "SELECT id FROM qm.messages \
                     WHERE kind = $1 AND lease_id = $2 \
                     ORDER BY created_at DESC, id DESC LIMIT 1",
                    &[&MSG_KIND_FILE_CLAIM, &lease_id],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "lookup file_claim message for lease",
                    source,
                })?;
            let msg_id = row
                .map(|r| r.get::<_, String>(0))
                .ok_or_else(|| StoreError::NotFound(format!("file claim for {clean_path}")))?;
            (msg_id, lease_id, clean_path)
        };

        let lease_res = release_lease_tx(
            &tx,
            &LeaseReleaseInput {
                lease_id: lease_id.clone(),
                task_id: task_id.clone(),
                actor: actor.clone(),
                now: Some(now),
            },
        )
        .await?;

        tx.execute(
            "UPDATE qm.messages \
             SET state = $2, settled_at = $3, updated_at = $3 \
             WHERE id = $1",
            &[&msg_id, &MSG_STATE_WITHDRAWN, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark file_claim message withdrawn",
            source,
        })?;
        append_event_tx(
            &tx,
            EVENT_MESSAGE_WITHDRAWN,
            "message",
            &msg_id,
            &actor,
            &json!({
                "kind": MSG_KIND_FILE_CLAIM,
                "task_id": task_id,
                "path": path,
                "lease_id": lease_id,
            }),
            now,
        )
        .await?;
        let updated = fetch_message_tx(&tx, &msg_id, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit release_file_claim transaction",
            source,
        })?;

        Ok(FileClaimResult {
            message: updated,
            lease: lease_res,
            path,
        })
    }

    /// Records a partial-work `handoff` addressed to a task or parent/plan task.
    /// Requires `proven`, `unproven`, and `stopped_at` so caveats are never omitted.
    pub async fn create_handoff(&self, input: &HandoffInput) -> Result<Message, StoreError> {
        let to_task_id = require_task_id(&input.to_task_id, "recipient task id")?;
        let from_task_id = normalize_optional_task_id(input.from_task_id.as_deref())?;
        let from_actor = input.from_actor.trim().to_string();
        let summary =
            validate_message_text("handoff summary", &input.summary, MESSAGE_MAX_BODY_CHARS)?;
        let proven = validate_message_text("proven", &input.proven, MESSAGE_MAX_DEFAULT_CHARS)?;
        let unproven =
            validate_message_text("unproven", &input.unproven, MESSAGE_MAX_DEFAULT_CHARS)?;
        let stopped_at =
            validate_message_text("stopped", &input.stopped_at, MESSAGE_MAX_DEFAULT_CHARS)?;
        let within = validate_within_bounds(
            "within",
            input.within_seconds.unwrap_or(HANDOFF_DEFAULT_WITHIN_SECS),
            QUESTION_MIN_WITHIN_SECS,
            HANDOFF_MAX_WITHIN_SECS,
        )?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let deadline_at = truncate_to_micros(now + Duration::from_secs(within as u64));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_handoff transaction",
                source,
            })?;

        verify_task_exists_tx(&tx, &to_task_id).await?;
        if let Some(ref fid) = from_task_id {
            verify_task_exists_tx(&tx, fid).await?;
        }
        let touch = collect_task_refs(&to_task_id, from_task_id.as_deref());
        let _ = settle_overdue_messages_tx(&tx, Some(&touch), now).await?;

        let msg_id = mint_protocol_id("msg")?;
        let cp = input.checkpoint.as_ref();
        let branch_val = input
            .branch
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .or_else(|| {
                cp.and_then(|c| c.branch.as_deref())
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
            });
        let head_val = input
            .head_sha
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .or_else(|| {
                cp.and_then(|c| c.head_sha.as_deref())
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
            });
        let worktree_val = input
            .worktree_path
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .or_else(|| {
                cp.and_then(|c| c.worktree_path.as_deref())
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
            });
        let mut metadata = json!({
            "proven": proven,
            "unproven": unproven,
            "stopped_at": stopped_at,
            "branch": branch_val,
            "head_sha": head_val,
            "worktree_path": worktree_val,
            "within_seconds": within,
        });
        if let Some(cp) = cp {
            if let Some(ref ds) = cp.diffstat {
                if !ds.trim().is_empty() {
                    metadata["diffstat"] = Value::String(ds.clone());
                }
            }
            if !cp.untracked_files.is_empty() {
                metadata["untracked_files"] = json!(cp.untracked_files);
            }
            if let Some(ref patch) = cp.wip_patch {
                if !patch.is_empty() {
                    metadata["wip_patch"] = Value::String(patch.clone());
                }
            }
            if let Some(ref sha) = cp.wip_patch_sha256 {
                if !sha.trim().is_empty() {
                    metadata["wip_patch_sha256"] = Value::String(sha.clone());
                }
            }
            if cp.wip_patch_truncated {
                metadata["wip_patch_truncated"] = Value::Bool(true);
            }
            if !cp.failing_tests.is_empty() {
                metadata["failing_tests"] = json!(cp.failing_tests);
            }
            if !cp.receipt_ids.is_empty() {
                metadata["receipt_ids"] = json!(cp.receipt_ids);
            }
        }
        if input.urgent {
            metadata[MSG_META_URGENT] = Value::Bool(true);
        }
        let msg = insert_message_tx(
            &tx,
            InsertMessageParams {
                id: &msg_id,
                kind: MSG_KIND_HANDOFF,
                state: MSG_STATE_OPEN,
                from_task_id: from_task_id.as_deref(),
                from_actor: &from_actor,
                to_task_id: &to_task_id,
                reply_to_id: None,
                body: &summary,
                default_action: "",
                deadline_at: Some(deadline_at),
                lease_resource: "",
                lease_id: "",
                round_key: "",
                metadata: &metadata,
                now,
            },
        )
        .await?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_SENT,
            "message",
            &msg.id,
            &from_actor,
            &json!({
                "kind": MSG_KIND_HANDOFF,
                "from_task_id": from_task_id,
                "to_task_id": to_task_id,
                "deadline_at": format_system_time_rfc3339(deadline_at),
                "urgent": input.urgent,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_handoff transaction",
            source,
        })?;
        Ok(msg)
    }

    /// Explicitly claims ownership of a `handoff` record (`picked_up`).
    ///
    /// Accepts both `open` and `expired` (overdue unclaimed) handoffs so
    /// partial work is never lost once its deadline passes; refuses already
    /// `picked_up` or `withdrawn` handoffs.
    pub async fn pickup_handoff(&self, input: &PickupHandoffInput) -> Result<Message, StoreError> {
        let msg_id = require_message_id(&input.message_id)?;
        let task_id = require_task_id(&input.task_id, "claiming task id")?;
        let actor = input.actor.trim().to_string();
        if actor.is_empty() {
            return Err(DomainError::InvalidInput("pickup actor is required".to_string()).into());
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin pickup_handoff transaction",
                source,
            })?;

        verify_task_exists_tx(&tx, &task_id).await?;

        let row = tx
            .query_opt(
                "SELECT kind, state, picked_up_by_task, picked_up_by_actor \
                 FROM qm.messages \
                 WHERE id = $1 \
                 FOR UPDATE",
                &[&msg_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "lock handoff message for pickup",
                source,
            })?;
        let Some(row) = row else {
            tx.rollback().await.ok();
            return Err(StoreError::NotFound(format!("message {msg_id}")));
        };
        let kind: String = row.get(0);
        let state: String = row.get(1);
        let existing_by_task: Option<String> = row.get(2);
        let existing_by_actor: String = row.get(3);

        if kind != MSG_KIND_HANDOFF {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "message {msg_id} is {kind}, not a handoff"
            )));
        }
        if state == MSG_STATE_PICKED_UP {
            tx.rollback().await.ok();
            return Err(StoreError::Conflict(format!(
                "handoff {msg_id} was already picked up by {} ({})",
                existing_by_task.as_deref().unwrap_or("-"),
                existing_by_actor
            )));
        }
        if state != MSG_STATE_OPEN && state != MSG_STATE_EXPIRED {
            tx.rollback().await.ok();
            return Err(StoreError::InvalidTransition(format!(
                "handoff {msg_id} is {state} and cannot be picked up"
            )));
        }

        tx.execute(
            "UPDATE qm.messages \
             SET state = $2, picked_up_by_task = $3, picked_up_by_actor = $4, \
                 picked_up_at = $5, settled_at = $5, updated_at = $5 \
             WHERE id = $1",
            &[&msg_id, &MSG_STATE_PICKED_UP, &task_id, &actor, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "mark handoff picked_up",
            source,
        })?;

        append_event_tx(
            &tx,
            EVENT_MESSAGE_PICKED_UP,
            "message",
            &msg_id,
            &actor,
            &json!({
                "picked_up_by_task": task_id,
                "previous_state": state,
            }),
            now,
        )
        .await?;

        let updated = fetch_message_tx(&tx, &msg_id, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit pickup_handoff transaction",
            source,
        })?;
        Ok(updated)
    }

    /// Returns all non-closed task IDs in the subtree rooted at `plan_task_id`
    /// (including `plan_task_id` itself when non-closed), so broadcasts can arm
    /// inbox dirty flags for every active child worker.
    pub async fn active_descendant_task_ids(
        &self,
        plan_task_id: &str,
    ) -> Result<Vec<String>, StoreError> {
        let plan_task_id = require_task_id(plan_task_id, "plan task id")?;
        let client = self.get_conn().await?;
        let rows = client
            .query(
                "WITH RECURSIVE subtree(id, status, depth) AS ( \
                     SELECT id, status, 0 FROM qm.tasks WHERE id = $1 \
                     UNION ALL \
                     SELECT t.id, t.status, s.depth + 1 \
                     FROM subtree s \
                     JOIN qm.tasks t ON t.parent_id = s.id \
                     WHERE s.depth < 32 \
                 ) \
                 SELECT DISTINCT id FROM subtree WHERE status <> 'closed' ORDER BY id ASC",
                &[&plan_task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "load active descendant task ids for broadcast",
                source,
            })?;
        Ok(rows.into_iter().map(|r| r.get(0)).collect())
    }

    /// Atomically drains undelivered mid-turn hook messages (and question
    /// answers) for `task_id`, marking drained rows delivered per-task in
    /// `qm.messages.metadata` while keeping their lifecycle `state` intact.
    ///
    /// When `urgent_only` is true (`PreToolUse`), only urgent items are drained
    /// and `remaining_pending` indicates whether non-urgent items still await
    /// `PostToolUse` / `PreInvocation`.
    pub async fn drain_hook_messages(
        &self,
        task_id: &str,
        actor: Option<&str>,
        urgent_only: bool,
        client_name: &str,
        event_name: &str,
        now: Option<SystemTime>,
    ) -> Result<SteerDrainResult, StoreError> {
        self.drain_or_mark_hook_messages(
            task_id,
            actor,
            urgent_only,
            client_name,
            event_name,
            true,
            now,
        )
        .await
    }

    /// Marks currently pending messages for `task_id` as already delivered via
    /// the initial `dispatch` prime brief so the first tool call after launch
    /// does not echo messages the worker just read at startup.
    pub async fn mark_brief_messages_hook_delivered(
        &self,
        task_id: &str,
        actor: Option<&str>,
        now: Option<SystemTime>,
    ) -> Result<usize, StoreError> {
        let res = self
            .drain_or_mark_hook_messages(task_id, actor, false, "dispatch", "prime", false, now)
            .await?;
        Ok(res.items.len())
    }

    #[allow(clippy::too_many_arguments)]
    async fn drain_or_mark_hook_messages(
        &self,
        task_id: &str,
        actor: Option<&str>,
        urgent_only: bool,
        client_name: &str,
        event_name: &str,
        emit_event: bool,
        now: Option<SystemTime>,
    ) -> Result<SteerDrainResult, StoreError> {
        let task_id = require_task_id(task_id, "task id")?;
        let caller_actor = actor.map(str::trim).unwrap_or("").to_string();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin drain_hook_messages transaction",
                source,
            })?;

        // Serialize concurrent hook drains for the SAME task without locking
        // shared plan broadcast rows in `qm.messages` across sibling tasks.
        let deliver_lock = advisory_lock_id("msg_hook_deliver", &task_id);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&deliver_lock])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire per-task msg_hook_deliver advisory lock",
                source,
            })?;

        verify_task_exists_tx(&tx, &task_id).await?;
        let _ = settle_overdue_messages_tx(&tx, Some(&[task_id.as_str()]), now).await?;

        // Walk ancestor chain for plan broadcasts and handoffs.
        let ancestor_rows = tx
            .query(
                "WITH RECURSIVE ancestors(id, depth) AS ( \
                     SELECT id, 0 FROM qm.tasks WHERE id = $1 \
                     UNION ALL \
                     SELECT t.parent_id, a.depth + 1 \
                     FROM ancestors a \
                     JOIN qm.tasks t ON t.id = a.id \
                     WHERE t.parent_id IS NOT NULL AND a.depth < 32 \
                 ) \
                 SELECT id FROM ancestors ORDER BY depth ASC",
                &[&task_id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "walk ancestor chain for hook message drain",
                source,
            })?;
        let ancestor_ids: Vec<String> = ancestor_rows.into_iter().map(|r| r.get(0)).collect();

        struct DrainCandidate {
            item: SteerItem,
            channel: &'static str,
            delivery_key: String,
        }

        let mut candidates: Vec<DrainCandidate> = Vec::new();
        let mut seen_keys: HashSet<(String, &'static str)> = HashSet::new();

        // 1. Direct inbound open messages, ancestor broadcasts, and ancestor handoffs.
        let inbound_sql = format!(
            "SELECT {SELECT_MESSAGE_COLS} \
             FROM qm.messages m \
             JOIN qm.tasks t ON t.id = m.to_task_id \
             WHERE ( \
                 (m.to_task_id = $1 \
                  AND m.kind IN ('tell','question','review_question','interface_proposal','handoff') \
                  AND m.state = 'open') \
                 OR (m.kind = 'broadcast' AND m.state = 'open' AND m.to_task_id = ANY($2)) \
                 OR (m.kind = 'handoff' AND m.state IN ('open','expired') AND m.to_task_id = ANY($2)) \
             ) \
             AND NOT EXISTS ( \
                 SELECT 1 FROM qm.message_deliveries md \
                 WHERE md.message_id = m.id \
                   AND md.recipient_key = $1 \
                   AND md.channel = $3 \
             ) \
             ORDER BY m.created_at ASC, m.id ASC"
        );
        let inbound_rows = tx
            .query(
                &inbound_sql,
                &[&task_id, &ancestor_ids, &DELIVERY_CHANNEL_HOOK_INBOUND],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "query inbound undelivered hook messages",
                source,
            })?;

        for row in &inbound_rows {
            let msg = scan_message(row, now)?;
            if msg.kind == MSG_KIND_BROADCAST && msg.effective_state != MSG_STATE_OPEN {
                continue;
            }
            if msg.kind != MSG_KIND_HANDOFF && msg.effective_state != MSG_STATE_OPEN {
                continue;
            }
            // Do not echo a reviewer's own question back to the reviewer pane,
            // or a task's own message back to the same actor on the same task.
            if !caller_actor.is_empty()
                && msg.from_actor == caller_actor
                && (msg.kind == MSG_KIND_REVIEW_QUESTION
                    || msg.from_task_id.as_deref() == Some(task_id.as_str()))
            {
                continue;
            }
            if !seen_keys.insert((msg.id.clone(), DELIVERY_CHANNEL_HOOK_INBOUND)) {
                continue;
            }
            candidates.push(DrainCandidate {
                item: SteerItem {
                    message_id: msg.id.clone(),
                    kind: msg.kind,
                    is_answer: false,
                    urgent: msg.urgent,
                    from_label: message_sender_label(&msg),
                    to_task_id: msg.to_task_id.clone(),
                    body: msg.body.clone(),
                    default_action: msg.default_action.clone(),
                    deadline_at: msg.deadline_at.clone(),
                    created_at: msg.created_at.clone(),
                },
                channel: DELIVERY_CHANNEL_HOOK_INBOUND,
                delivery_key: task_id.clone(),
            });
        }

        // 2. Answers (and late answers) to questions/proposals asked by `task_id`
        //    or review questions authored by `caller_actor` on `task_id`.
        let review_delivery_key = if caller_actor.is_empty() {
            task_id.clone()
        } else {
            format!("{task_id}:{caller_actor}")
        };
        let answers_sql = format!(
            "SELECT {SELECT_MESSAGE_COLS} \
             FROM qm.messages m \
             JOIN qm.tasks t ON t.id = m.to_task_id \
             WHERE m.kind IN ('question','review_question','interface_proposal') \
               AND (m.state = 'answered' OR m.late_answered_at IS NOT NULL) \
               AND ( \
                   (m.from_task_id = $1 \
                    AND NOT EXISTS ( \
                        SELECT 1 FROM qm.message_deliveries md \
                        WHERE md.message_id = m.id \
                          AND md.recipient_key = $1 \
                          AND md.channel = $3 \
                    )) \
                   OR (m.to_task_id = $1 AND m.kind = 'review_question' \
                       AND $2::text <> '' AND m.from_actor = $2::text \
                       AND NOT EXISTS ( \
                           SELECT 1 FROM qm.message_deliveries md \
                           WHERE md.message_id = m.id \
                             AND md.recipient_key = $4::text \
                             AND md.channel = $3 \
                       )) \
               ) \
             ORDER BY COALESCE(m.late_answered_at, m.answered_at, m.updated_at) ASC, m.id ASC"
        );
        let answer_rows = tx
            .query(
                &answers_sql,
                &[
                    &task_id,
                    &caller_actor,
                    &DELIVERY_CHANNEL_HOOK_ANSWER,
                    &review_delivery_key,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "query undelivered hook message answers",
                source,
            })?;

        for row in &answer_rows {
            let msg = scan_message(row, now)?;
            let is_reviewer_delivery = msg.kind == MSG_KIND_REVIEW_QUESTION
                && msg.to_task_id == task_id
                && !caller_actor.is_empty()
                && msg.from_actor == caller_actor;
            let delivery_key = if is_reviewer_delivery {
                review_delivery_key.clone()
            } else {
                task_id.clone()
            };
            if !seen_keys.insert((msg.id.clone(), DELIVERY_CHANNEL_HOOK_ANSWER)) {
                continue;
            }
            let (answer_text, answerer) = if !msg.answer_body.is_empty() {
                (
                    format!(
                        "Re: {}\nAnswer: {}",
                        first_line_preview(&msg.body, 140),
                        msg.answer_body
                    ),
                    if msg.answered_by.is_empty() {
                        msg.to_task_id.clone()
                    } else {
                        msg.answered_by.clone()
                    },
                )
            } else {
                (
                    format!(
                        "Re: {}\nLate answer (after default): {}",
                        first_line_preview(&msg.body, 140),
                        msg.late_answer_body
                    ),
                    if msg.late_answered_by.is_empty() {
                        msg.to_task_id.clone()
                    } else {
                        msg.late_answered_by.clone()
                    },
                )
            };
            let answer_urgent = msg
                .metadata
                .get(MSG_META_ANSWER_URGENT)
                .and_then(Value::as_bool)
                .unwrap_or(false);
            candidates.push(DrainCandidate {
                item: SteerItem {
                    message_id: msg.id.clone(),
                    kind: msg.kind,
                    is_answer: true,
                    urgent: answer_urgent,
                    from_label: answerer,
                    to_task_id: task_id.clone(),
                    body: answer_text,
                    default_action: String::new(),
                    deadline_at: None,
                    created_at: msg
                        .late_answered_at
                        .or(msg.answered_at)
                        .unwrap_or(msg.updated_at),
                },
                channel: DELIVERY_CHANNEL_HOOK_ANSWER,
                delivery_key,
            });
        }

        // Order urgent items first, then oldest first.
        candidates.sort_by(|a, b| {
            b.item
                .urgent
                .cmp(&a.item.urgent)
                .then_with(|| a.item.created_at.cmp(&b.item.created_at))
                .then_with(|| a.item.message_id.cmp(&b.item.message_id))
        });

        let mut to_deliver = Vec::new();
        let mut remaining = Vec::new();
        for cand in candidates {
            if urgent_only && !cand.item.urgent {
                remaining.push(cand);
            } else {
                to_deliver.push(cand);
            }
        }

        let mut delivered_ids = Vec::with_capacity(to_deliver.len());
        let mut urgent_count = 0usize;
        for cand in &to_deliver {
            tx.execute(
                "INSERT INTO qm.message_deliveries ( \
                     message_id, recipient_key, channel, delivered_at \
                 ) VALUES ($1, $2, $3, $4) \
                 ON CONFLICT (message_id, recipient_key, channel) DO NOTHING",
                &[
                    &cand.item.message_id,
                    &cand.delivery_key,
                    &cand.channel,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "record message delivery in qm.message_deliveries",
                source,
            })?;
            delivered_ids.push(cand.item.message_id.clone());
            if cand.item.urgent {
                urgent_count += 1;
            }
        }

        if emit_event && !delivered_ids.is_empty() {
            append_event_tx(
                &tx,
                EVENT_MESSAGE_HOOK_DELIVERED,
                "task",
                &task_id,
                &caller_actor,
                &json!({
                    "message_ids": delivered_ids,
                    "urgent_count": urgent_count,
                    "client": client_name,
                    "event": event_name,
                }),
                now,
            )
            .await?;
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit drain_hook_messages transaction",
            source,
        })?;

        let items: Vec<SteerItem> = to_deliver.into_iter().map(|c| c.item).collect();
        let has_urgent = items.iter().any(|i| i.urgent);
        let remaining_pending = !remaining.is_empty();
        let remaining_has_urgent = remaining.iter().any(|c| c.item.urgent);

        Ok(SteerDrainResult {
            task_id,
            items,
            has_urgent,
            remaining_pending,
            remaining_has_urgent,
        })
    }
}

fn message_sender_label(msg: &Message) -> String {
    match (&msg.from_task_id, msg.from_actor.trim()) {
        (Some(tid), "") => tid.clone(),
        (Some(tid), actor) => format!("{tid} ({actor})"),
        (None, "") => "sibling".to_string(),
        (None, actor) => actor.to_string(),
    }
}

fn first_line_preview(body: &str, max_chars: usize) -> String {
    let first = body
        .lines()
        .map(str::trim)
        .find(|l| !l.is_empty())
        .unwrap_or("");
    let count = first.chars().count();
    if count > max_chars {
        let mut s: String = first.chars().take(max_chars).collect();
        s.push_str("...");
        s
    } else {
        first.to_string()
    }
}

// ---------------------------------------------------------------------------
// Internal helpers shared by messages, review, prime, and catchup
// ---------------------------------------------------------------------------

pub(crate) struct InsertMessageParams<'a> {
    pub id: &'a str,
    pub kind: &'a str,
    pub state: &'a str,
    pub from_task_id: Option<&'a str>,
    pub from_actor: &'a str,
    pub to_task_id: &'a str,
    pub reply_to_id: Option<&'a str>,
    pub body: &'a str,
    pub default_action: &'a str,
    pub deadline_at: Option<SystemTime>,
    pub lease_resource: &'a str,
    pub lease_id: &'a str,
    pub round_key: &'a str,
    pub metadata: &'a Value,
    pub now: SystemTime,
}

pub(crate) async fn insert_message_tx(
    tx: &Transaction<'_>,
    p: InsertMessageParams<'_>,
) -> Result<Message, StoreError> {
    let meta_text = serde_json::to_string(p.metadata)
        .map_err(|err| DomainError::InvalidInput(format!("serialize message metadata: {err}")))?;
    tx.execute(
        "INSERT INTO qm.messages ( \
             id, kind, state, from_task_id, from_actor, to_task_id, reply_to_id, \
             body, default_action, deadline_at, lease_resource, lease_id, round_key, \
             metadata, created_at, updated_at \
         ) VALUES ( \
             $1, $2, $3, $4, $5, $6, $7, \
             $8, $9, $10, $11, $12, $13, \
             $14::text::jsonb, $15, $15 \
         )",
        &[
            &p.id,
            &p.kind,
            &p.state,
            &p.from_task_id,
            &p.from_actor,
            &p.to_task_id,
            &p.reply_to_id,
            &p.body,
            &p.default_action,
            &p.deadline_at,
            &p.lease_resource,
            &p.lease_id,
            &p.round_key,
            &meta_text,
            &p.now,
        ],
    )
    .await
    .map_err(|source| StoreError::Query {
        context: "insert qm.messages",
        source,
    })?;
    fetch_message_tx(tx, p.id, p.now).await
}

/// Lazily settles overdue open messages touching any task in `task_ids` (or all
/// overdue open messages when `task_ids` is `None`), emitting canonical events.
pub(crate) async fn settle_overdue_messages_tx(
    tx: &Transaction<'_>,
    task_ids: Option<&[&str]>,
    now: SystemTime,
) -> Result<SettleMessagesReport, StoreError> {
    let rows = match task_ids {
        Some(ids) if !ids.is_empty() => {
            let owned: Vec<String> = ids.iter().map(|s| (*s).to_string()).collect();
            tx.query(
                "SELECT m.id, m.kind, m.from_task_id, m.to_task_id, m.deadline_at, \
                        (t.status = 'closed') AS to_task_closed \
                 FROM qm.messages m \
                 JOIN qm.tasks t ON t.id = m.to_task_id \
                 WHERE m.state = 'open' \
                   AND (m.to_task_id = ANY($1) OR m.from_task_id = ANY($1)) \
                   AND ( \
                       (m.kind IN ('question','review_question','interface_proposal') \
                           AND (m.deadline_at <= $2 OR t.status = 'closed')) \
                       OR (m.kind IN ('broadcast','handoff') AND m.deadline_at <= $2) \
                   ) \
                 ORDER BY m.id ASC \
                 FOR UPDATE OF m",
                &[&owned, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "select overdue messages for task(s)",
                source,
            })?
        }
        _ => tx
            .query(
                "SELECT m.id, m.kind, m.from_task_id, m.to_task_id, m.deadline_at, \
                        (t.status = 'closed') AS to_task_closed \
                 FROM qm.messages m \
                 JOIN qm.tasks t ON t.id = m.to_task_id \
                 WHERE m.state = 'open' \
                   AND ( \
                       (m.kind IN ('question','review_question','interface_proposal') \
                           AND (m.deadline_at <= $1 OR t.status = 'closed')) \
                       OR (m.kind IN ('broadcast','handoff') AND m.deadline_at <= $1) \
                   ) \
                 ORDER BY m.id ASC \
                 FOR UPDATE OF m",
                &[&now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "select all overdue messages",
                source,
            })?,
    };

    let mut report = SettleMessagesReport::default();
    for row in rows {
        let id: String = row.get(0);
        let kind: String = row.get(1);
        let from_task_id: Option<String> = row.get(2);
        let to_task_id: String = row.get(3);
        let deadline_at: Option<SystemTime> = row.get(4);
        let to_closed: bool = row.get(5);
        let settled = deadline_at.map(|d| d.min(now)).unwrap_or(now);

        match kind.as_str() {
            MSG_KIND_QUESTION | MSG_KIND_REVIEW_QUESTION | MSG_KIND_INTERFACE_PROPOSAL => {
                tx.execute(
                    "UPDATE qm.messages \
                     SET state = $2, settled_at = $3, updated_at = $4 \
                     WHERE id = $1",
                    &[&id, &MSG_STATE_DEFAULTED, &settled, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "lazily default overdue question",
                    source,
                })?;
                append_event_tx(
                    tx,
                    EVENT_MESSAGE_DEFAULTED,
                    "message",
                    &id,
                    "system",
                    &json!({
                        "kind": kind,
                        "from_task_id": from_task_id,
                        "to_task_id": to_task_id,
                        "reason": if to_closed { "recipient_closed" } else { "deadline_passed" },
                    }),
                    now,
                )
                .await?;
                report.defaulted_ids.push(id);
            }
            MSG_KIND_BROADCAST | MSG_KIND_HANDOFF => {
                tx.execute(
                    "UPDATE qm.messages \
                     SET state = $2, settled_at = $3, updated_at = $4 \
                     WHERE id = $1",
                    &[&id, &MSG_STATE_EXPIRED, &settled, &now],
                )
                .await
                .map_err(|source| StoreError::Query {
                    context: "lazily expire overdue broadcast or handoff",
                    source,
                })?;
                append_event_tx(
                    tx,
                    EVENT_MESSAGE_EXPIRED,
                    "message",
                    &id,
                    "system",
                    &json!({
                        "kind": kind,
                        "from_task_id": from_task_id,
                        "to_task_id": to_task_id,
                    }),
                    now,
                )
                .await?;
                report.expired_ids.push(id);
            }
            _ => {}
        }
    }

    Ok(report)
}

/// Settles all open direct messages addressed to a newly closed task inside
/// the closing transaction:
/// - Defaults open `question` / `review_question` / `interface_proposal` rows
///   (and expires any overdue broadcasts/handoffs) via `settle_overdue_messages_tx`.
/// - Withdraws any remaining open `tell` messages addressed to `task_id` with
///   `reason = "recipient_closed"`.
pub(crate) async fn settle_messages_on_task_close_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    now: SystemTime,
) -> Result<SettleMessagesReport, StoreError> {
    let report = settle_overdue_messages_tx(tx, Some(&[task_id]), now).await?;

    let tell_rows = tx
        .query(
            "UPDATE qm.messages \
             SET state = $3, settled_at = $4, updated_at = $4 \
             WHERE to_task_id = $1 AND kind = $2 AND state = $5 \
             RETURNING id, from_task_id",
            &[
                &task_id,
                &MSG_KIND_TELL,
                &MSG_STATE_WITHDRAWN,
                &now,
                &MSG_STATE_OPEN,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "withdraw open tell messages on task close",
            source,
        })?;

    for row in tell_rows {
        let msg_id: String = row.get(0);
        let from_task_id: Option<String> = row.get(1);
        append_event_tx(
            tx,
            EVENT_MESSAGE_WITHDRAWN,
            "message",
            &msg_id,
            actor,
            &json!({
                "kind": MSG_KIND_TELL,
                "from_task_id": from_task_id,
                "to_task_id": task_id,
                "reason": "recipient_closed",
            }),
            now,
        )
        .await?;
    }

    Ok(report)
}

pub(crate) async fn fetch_message_by_round_key_tx(
    tx: &Transaction<'_>,
    round_key: &str,
    now: SystemTime,
) -> Result<Option<Message>, StoreError> {
    if round_key.is_empty() {
        return Ok(None);
    }
    let sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.kind = $1 AND m.round_key = $2 \
         LIMIT 1"
    );
    let row = tx
        .query_opt(&sql, &[&MSG_KIND_REVIEW_QUESTION, &round_key])
        .await
        .map_err(|source| StoreError::Query {
            context: "load review_question by round_key",
            source,
        })?;
    match row {
        Some(r) => Ok(Some(scan_message(&r, now)?)),
        None => Ok(None),
    }
}

/// Loads all pending sibling messages, ancestor broadcasts, handoffs, active
/// file claims, and folded sibling activity for `task_id` inside an existing
/// `READ ONLY` `REPEATABLE READ` snapshot transaction (`prime`).
pub(crate) async fn load_prime_sibling_inbox_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    parent_id: Option<&str>,
    repo: Option<&str>,
    now: SystemTime,
) -> Result<PrimeSiblingInbox, StoreError> {
    // 1. Walk task + ancestor chain (plan tasks) for broadcasts & handoffs.
    let ancestor_rows = tx
        .query(
            "WITH RECURSIVE ancestors(id, depth) AS ( \
                 SELECT id, 0 FROM qm.tasks WHERE id = $1 \
                 UNION ALL \
                 SELECT t.parent_id, a.depth + 1 \
                 FROM ancestors a \
                 JOIN qm.tasks t ON t.id = a.id \
                 WHERE t.parent_id IS NOT NULL AND a.depth < 32 \
             ) \
             SELECT id FROM ancestors ORDER BY depth ASC",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "walk task ancestor chain for prime sibling inbox",
            source,
        })?;
    let ancestor_ids: Vec<String> = ancestor_rows.into_iter().map(|r| r.get(0)).collect();

    // 2. Direct pending tells & open questions addressed to `task_id`.
    let direct_sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.to_task_id = $1 \
           AND m.kind IN ('tell','question','review_question','interface_proposal') \
           AND m.state = 'open' \
         ORDER BY m.created_at ASC, m.id ASC \
         LIMIT $2"
    );
    let direct_rows = tx
        .query(&direct_sql, &[&task_id, &DEFAULT_PRIME_SIBLING_LIMIT])
        .await
        .map_err(|source| StoreError::Query {
            context: "read direct pending messages for prime",
            source,
        })?;

    let mut pending_tells = Vec::new();
    let mut open_questions = Vec::new();
    let mut question_outcomes = Vec::new();
    for row in &direct_rows {
        let msg = scan_message(row, now)?;
        if msg.kind == MSG_KIND_TELL {
            pending_tells.push(msg);
        } else if msg.effective_state == MSG_STATE_OPEN {
            open_questions.push(msg);
        } else {
            // Lazily settled default on an incoming question: surface under outcomes too.
            question_outcomes.push(msg);
        }
    }

    // 3. Questions / proposals asked BY `task_id` that have answered/defaulted
    //    (or lazily defaulted) so the asker sees answers/defaults on next prime.
    let asked_sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.from_task_id = $1 \
           AND m.kind IN ('question','review_question','interface_proposal') \
         ORDER BY m.updated_at DESC, m.id DESC \
         LIMIT $2"
    );
    let asked_rows = tx
        .query(&asked_sql, &[&task_id, &DEFAULT_PRIME_SIBLING_LIMIT])
        .await
        .map_err(|source| StoreError::Query {
            context: "read outgoing question outcomes for prime",
            source,
        })?;
    let mut seen_outcome_ids: HashSet<String> =
        question_outcomes.iter().map(|m| m.id.clone()).collect();
    for row in &asked_rows {
        let msg = scan_message(row, now)?;
        if msg.effective_state != MSG_STATE_OPEN && seen_outcome_ids.insert(msg.id.clone()) {
            question_outcomes.push(msg);
        }
    }

    // 4. Active plan broadcasts targeting `task_id` or any ancestor.
    let bc_sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.kind = 'broadcast' \
           AND m.state = 'open' \
           AND m.to_task_id = ANY($1) \
         ORDER BY m.created_at DESC, m.id DESC \
         LIMIT $2"
    );
    let bc_rows = tx
        .query(&bc_sql, &[&ancestor_ids, &DEFAULT_PRIME_SIBLING_LIMIT])
        .await
        .map_err(|source| StoreError::Query {
            context: "read active plan broadcasts for prime",
            source,
        })?;
    let mut active_broadcasts = Vec::new();
    for row in &bc_rows {
        let msg = scan_message(row, now)?;
        if msg.effective_state == MSG_STATE_OPEN {
            active_broadcasts.push(msg);
        }
    }

    // 5. Pending (open or overdue-unclaimed) handoffs targeting `task_id` or any ancestor.
    let ho_sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.kind = 'handoff' \
           AND m.state IN ('open','expired') \
           AND m.to_task_id = ANY($1) \
         ORDER BY m.created_at DESC, m.id DESC \
         LIMIT $2"
    );
    let ho_rows = tx
        .query(&ho_sql, &[&ancestor_ids, &DEFAULT_PRIME_SIBLING_LIMIT])
        .await
        .map_err(|source| StoreError::Query {
            context: "read pending handoffs for prime",
            source,
        })?;
    let mut pending_handoffs = Vec::with_capacity(ho_rows.len());
    for row in &ho_rows {
        pending_handoffs.push(scan_message(row, now)?);
    }

    // 6. Related task IDs (siblings under same parent, parent, deps, dependents).
    let related_ids = load_related_task_ids_tx(tx, task_id, parent_id).await?;

    // 7. Active file claims backed by live `qm.leases` (`file:%`) held by
    //    related tasks or tasks in the same repo (or this task itself).
    let claim_rows = tx
        .query(
            "SELECT l.resource, l.lease_id, l.holder_task_id, l.fencing, l.expires_at, \
                    l.purpose, \
                    COALESCE(m.id, '') AS msg_id, \
                    COALESCE(m.metadata->>'path', '') AS path, \
                    COALESCE(m.metadata->>'why', '') AS why \
             FROM qm.leases l \
             LEFT JOIN qm.tasks ht ON ht.id = l.holder_task_id \
             LEFT JOIN LATERAL ( \
                 SELECT id, metadata \
                 FROM qm.messages \
                 WHERE kind = 'file_claim' AND lease_id = l.lease_id \
                 ORDER BY created_at DESC, id DESC \
                 LIMIT 1 \
             ) m ON TRUE \
             WHERE l.resource LIKE 'file:%' \
               AND l.state = $1 \
               AND l.expires_at > $2 \
               AND ( \
                   l.holder_task_id = $3 \
                   OR l.holder_task_id = ANY($4) \
                   OR ($5::text IS NOT NULL AND ht.repo = $5) \
               ) \
             ORDER BY l.expires_at ASC, l.resource ASC \
             LIMIT $6",
            &[
                &LEASE_STATE_HELD,
                &now,
                &task_id,
                &related_ids,
                &repo,
                &DEFAULT_PRIME_SIBLING_LIMIT,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read active sibling file claims for prime",
            source,
        })?;
    let active_file_claims: Vec<ActiveFileClaim> = claim_rows
        .into_iter()
        .map(|r| {
            let expires_at: SystemTime = r.get(4);
            let purpose: String = r.get(5);
            let raw_path: String = r.get(7);
            let path = if !raw_path.is_empty() {
                raw_path
            } else {
                purpose
                    .strip_prefix("file:")
                    .unwrap_or(&purpose)
                    .split(" — ")
                    .next()
                    .unwrap_or(&purpose)
                    .to_string()
            };
            ActiveFileClaim {
                message_id: r.get(6),
                path,
                why: r.get(8),
                holder_task_id: r.get(2),
                lease_id: r.get(1),
                resource: r.get(0),
                fencing: r.get(3),
                expires_at: format_system_time_rfc3339(expires_at),
            }
        })
        .collect();

    // 8. Folded sibling activity digest (replaces pushed sibling digest).
    let sibling_activity = if related_ids.is_empty() {
        Vec::new()
    } else {
        load_sibling_activity_for_tasks_tx(tx, &related_ids, DEFAULT_PRIME_SIBLING_LIMIT).await?
    };

    Ok(PrimeSiblingInbox {
        pending_tells,
        open_questions,
        question_outcomes,
        active_broadcasts,
        pending_handoffs,
        active_file_claims,
        sibling_activity,
    })
}

/// Loads overdue unclaimed handoffs and recent notable sibling activity for `catchup`.
pub(crate) async fn load_catchup_sibling_data_tx(
    tx: &Transaction<'_>,
    now: SystemTime,
) -> Result<(Vec<Message>, Vec<SiblingActivityItem>), StoreError> {
    let ho_sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.kind = 'handoff' \
           AND (m.state = 'expired' OR (m.state = 'open' AND m.deadline_at <= $1)) \
         ORDER BY m.deadline_at ASC NULLS LAST, m.id ASC \
         LIMIT 10"
    );
    let ho_rows = tx
        .query(&ho_sql, &[&now])
        .await
        .map_err(|source| StoreError::Query {
            context: "read overdue handoffs for catchup",
            source,
        })?;
    let mut overdue_handoffs = Vec::with_capacity(ho_rows.len());
    for row in &ho_rows {
        overdue_handoffs.push(scan_message(row, now)?);
    }

    let activity_rows = tx
        .query(
            "SELECT e.seq, e.event_id, e.kind, e.entity_id, COALESCE(t.title, ''), \
                    e.actor, e.payload::text, e.created_at \
             FROM qm.events e \
             LEFT JOIN qm.tasks t ON t.id = e.entity_id \
             WHERE e.entity_type = 'task' \
               AND ( \
                   e.kind IN ('task.closed','task.verify_failed','task.dispatch_failed','review.verdict','review.escalated') \
                   OR (e.kind = 'task.status_changed' AND e.payload->>'to' IN ('blocked','needs_me')) \
               ) \
             ORDER BY e.seq DESC \
             LIMIT 10",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "read recent sibling activity for catchup",
            source,
        })?;

    let mut activity = Vec::with_capacity(activity_rows.len());
    for row in &activity_rows {
        activity.push(scan_activity_row(row));
    }

    Ok((overdue_handoffs, activity))
}

async fn load_related_task_ids_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    parent_id: Option<&str>,
) -> Result<Vec<String>, StoreError> {
    let rows = tx
        .query(
            "SELECT DISTINCT rel_id FROM ( \
                 SELECT id AS rel_id FROM qm.tasks \
                 WHERE $2::text IS NOT NULL AND parent_id = $2 AND id <> $1 \
                 UNION \
                 SELECT $2::text AS rel_id WHERE $2::text IS NOT NULL \
                 UNION \
                 SELECT depends_on_task_id AS rel_id FROM qm.task_dependencies \
                 WHERE task_id = $1 AND depends_on_task_id IS NOT NULL \
                 UNION \
                 SELECT task_id AS rel_id FROM qm.task_dependencies \
                 WHERE depends_on_task_id = $1 \
             ) sub \
             WHERE rel_id IS NOT NULL AND rel_id <> $1 \
             ORDER BY rel_id ASC",
            &[&task_id, &parent_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load related task ids for prime sibling activity",
            source,
        })?;
    Ok(rows.into_iter().map(|r| r.get(0)).collect())
}

async fn load_sibling_activity_for_tasks_tx(
    tx: &Transaction<'_>,
    task_ids: &[String],
    limit: i64,
) -> Result<Vec<SiblingActivityItem>, StoreError> {
    let rows = tx
        .query(
            "SELECT e.seq, e.event_id, e.kind, e.entity_id, COALESCE(t.title, ''), \
                    e.actor, e.payload::text, e.created_at \
             FROM qm.events e \
             LEFT JOIN qm.tasks t ON t.id = e.entity_id \
             WHERE e.entity_type = 'task' \
               AND e.entity_id = ANY($1) \
               AND ( \
                   e.kind IN ('task.closed','task.verify_failed','review.verdict','review.escalated') \
                   OR (e.kind = 'task.status_changed' AND e.payload->>'to' IN ('blocked','needs_me')) \
               ) \
             ORDER BY e.seq DESC \
             LIMIT $2",
            &[&task_ids, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load folded sibling activity events",
            source,
        })?;

    let mut out: Vec<SiblingActivityItem> = rows.iter().map(scan_activity_row).collect();

    // Also fold recent FINDING: / INTERFACE: notes from related tasks.
    let note_rows = tx
        .query(
            "SELECT n.id, n.task_id, COALESCE(t.title, ''), n.actor, n.body, n.created_at \
             FROM qm.task_notes n \
             LEFT JOIN qm.tasks t ON t.id = n.task_id \
             WHERE n.task_id = ANY($1) \
               AND (n.body LIKE 'FINDING:%' OR n.body LIKE 'INTERFACE:%') \
             ORDER BY n.created_at DESC, n.id DESC \
             LIMIT $2",
            &[&task_ids, &limit],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "load sibling FINDING/INTERFACE notes",
            source,
        })?;
    for r in note_rows {
        let note_id: i64 = r.get(0);
        let body: String = r.get(4);
        let first_line = body
            .lines()
            .map(str::trim)
            .find(|l| !l.is_empty())
            .unwrap_or("")
            .chars()
            .take(180)
            .collect::<String>();
        let created_at: SystemTime = r.get(5);
        out.push(SiblingActivityItem {
            seq: 0,
            event_id: format!("note-{note_id}"),
            kind: "task.note_signal".to_string(),
            task_id: r.get(1),
            task_title: r.get(2),
            actor: r.get(3),
            summary: first_line,
            created_at: format_system_time_rfc3339(created_at),
        });
    }

    out.sort_by(|a, b| {
        b.created_at
            .cmp(&a.created_at)
            .then_with(|| b.seq.cmp(&a.seq))
    });
    out.truncate(usize::try_from(limit).unwrap_or(12));
    Ok(out)
}

fn scan_activity_row(row: &Row) -> SiblingActivityItem {
    let kind: String = row.get(2);
    let raw_payload: String = row.get(6);
    let payload: Value = serde_json::from_str(&raw_payload).unwrap_or(Value::Null);
    let created_at: SystemTime = row.get(7);
    let summary = match kind.as_str() {
        "task.closed" => {
            let vkind = payload["kind"].as_str().unwrap_or("closed");
            let reason = payload["reason"].as_str().unwrap_or("");
            if reason.is_empty() {
                format!("closed ({vkind})")
            } else {
                format!("closed ({vkind}): {reason}")
            }
        }
        "task.status_changed" => {
            let from = payload["from"].as_str().unwrap_or("?");
            let to = payload["to"].as_str().unwrap_or("?");
            format!("status {from} -> {to}")
        }
        "task.verify_failed" => {
            let n = payload["failed_criteria"]
                .as_array()
                .map(Vec::len)
                .unwrap_or(0);
            format!("verification failed ({n} failed criterion(ia))")
        }
        "task.dispatch_failed" => {
            let err = payload["error"].as_str().unwrap_or("").trim();
            if err.is_empty() {
                "dispatch failed: prime was never delivered".to_string()
            } else {
                let short_err: String = err.chars().take(160).collect();
                let suffix = if err.chars().count() > 160 { "..." } else { "" };
                format!("dispatch failed: prime was never delivered ({short_err}{suffix})")
            }
        }
        "review.verdict" => {
            let outcome = payload["outcome"].as_str().unwrap_or("recorded");
            let route = payload["route_result"].as_str().unwrap_or("");
            if route.is_empty() {
                format!("review verdict: {outcome}")
            } else {
                format!("review verdict: {outcome} ({route})")
            }
        }
        "review.escalated" => {
            let why = payload["why"].as_str().unwrap_or("escalated");
            format!("review escalated: {why}")
        }
        other => other.to_string(),
    };
    SiblingActivityItem {
        seq: row.get(0),
        event_id: row.get(1),
        kind,
        task_id: row.get(3),
        task_title: row.get(4),
        actor: row.get(5),
        summary,
        created_at: format_system_time_rfc3339(created_at),
    }
}

async fn fetch_message(
    client: &mut deadpool_postgres::Object,
    msg_id: &str,
    now: SystemTime,
) -> Result<Message, StoreError> {
    let msg_id = require_message_id(msg_id)?;
    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin get_message transaction",
            source,
        })?;
    let msg = fetch_message_tx(&tx, &msg_id, now).await?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit get_message transaction",
        source,
    })?;
    Ok(msg)
}

pub(crate) async fn fetch_message_tx(
    tx: &Transaction<'_>,
    msg_id: &str,
    now: SystemTime,
) -> Result<Message, StoreError> {
    let sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id \
         WHERE m.id = $1"
    );
    let row = tx
        .query_opt(&sql, &[&msg_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "read message by id",
            source,
        })?;
    let Some(row) = row else {
        return Err(StoreError::NotFound(format!("message {msg_id}")));
    };
    scan_message(&row, now)
}

async fn fetch_messages(
    client: &mut deadpool_postgres::Object,
    task_id: Option<&str>,
    kind: Option<&str>,
    include_settled: bool,
    limit: i64,
    now: SystemTime,
) -> Result<Vec<Message>, StoreError> {
    if limit < 0 {
        return Err(DomainError::InvalidInput("limit must be non-negative".to_string()).into());
    }
    let task_filter = normalize_optional_task_id(task_id)?;
    let kind_filter = match kind.map(str::trim).filter(|s| !s.is_empty()) {
        Some(k) => {
            if !is_valid_message_kind(k) {
                return Err(
                    DomainError::InvalidInput(format!("invalid message kind {k:?}")).into(),
                );
            }
            Some(k.to_string())
        }
        None => None,
    };

    let tx = client
        .build_transaction()
        .isolation_level(IsolationLevel::RepeatableRead)
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin list_messages transaction",
            source,
        })?;

    let mut sql = format!(
        "SELECT {SELECT_MESSAGE_COLS} \
         FROM qm.messages m \
         JOIN qm.tasks t ON t.id = m.to_task_id"
    );
    let mut conds: Vec<String> = Vec::new();
    let mut params: Vec<&(dyn tokio_postgres::types::ToSql + Sync)> = Vec::new();
    let task_param;
    let kind_param;

    if let Some(ref tid) = task_filter {
        task_param = tid.as_str();
        params.push(&task_param);
        let idx = params.len();
        conds.push(format!(
            "(m.to_task_id = ${idx} OR m.from_task_id = ${idx})"
        ));
    }
    if let Some(ref k) = kind_filter {
        kind_param = k.as_str();
        params.push(&kind_param);
        conds.push(format!("m.kind = ${}", params.len()));
    }
    if !include_settled {
        conds.push(
            "(m.state IN ('open','granted') OR (m.kind = 'handoff' AND m.state = 'expired'))"
                .to_string(),
        );
    }

    if !conds.is_empty() {
        sql.push_str(" WHERE ");
        sql.push_str(&conds.join(" AND "));
    }
    sql.push_str(" ORDER BY m.created_at DESC, m.id DESC");
    let limit_param = limit;
    params.push(&limit_param);
    sql.push_str(&format!(" LIMIT ${}", params.len()));

    let rows = tx
        .query(&sql, &params)
        .await
        .map_err(|source| StoreError::Query {
            context: "list messages",
            source,
        })?;
    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit list_messages transaction",
        source,
    })?;

    let mut out = Vec::with_capacity(rows.len());
    for row in &rows {
        let msg = scan_message(row, now)?;
        if !include_settled
            && msg.kind == MSG_KIND_BROADCAST
            && msg.effective_state != MSG_STATE_OPEN
        {
            continue;
        }
        out.push(msg);
    }
    Ok(out)
}

pub(crate) fn scan_message(row: &Row, now: SystemTime) -> Result<Message, StoreError> {
    let kind_raw: String = row.get(1);
    let stored_state_raw: String = row.get(2);
    let kind = MessageKind::parse(&kind_raw)?;
    let stored_state = MessageState::parse(&stored_state_raw)?;
    let answered_at: Option<SystemTime> = row.get(11);
    let late_answered_at: Option<SystemTime> = row.get(14);
    let deadline_at: Option<SystemTime> = row.get(15);
    let settled_at: Option<SystemTime> = row.get(16);
    let picked_up_at: Option<SystemTime> = row.get(19);
    let raw_meta: String = row.get(23);
    let created_at: SystemTime = row.get(24);
    let updated_at: SystemTime = row.get(25);
    let to_task_closed: bool = row.get(26);

    let metadata: Value = serde_json::from_str(&raw_meta).map_err(|err| {
        DomainError::InvalidInput(format!("corrupt message metadata json: {err}"))
    })?;
    let urgent = metadata
        .get(MSG_META_URGENT)
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let (effective_state, lazily_settled) =
        project_effective_state(kind, stored_state, deadline_at, to_task_closed, now);

    Ok(Message {
        id: row.get(0),
        kind,
        state: stored_state,
        effective_state,
        lazily_settled,
        from_task_id: row.get(3),
        from_actor: row.get(4),
        to_task_id: row.get(5),
        reply_to_id: row.get(6),
        body: row.get(7),
        default_action: row.get(8),
        answer_body: row.get(9),
        answered_by: row.get(10),
        answered_at: answered_at.map(format_system_time_rfc3339),
        late_answer_body: row.get(12),
        late_answered_by: row.get(13),
        late_answered_at: late_answered_at.map(format_system_time_rfc3339),
        deadline_at: deadline_at.map(format_system_time_rfc3339),
        settled_at: settled_at.map(format_system_time_rfc3339),
        picked_up_by_task: row.get(17),
        picked_up_by_actor: row.get(18),
        picked_up_at: picked_up_at.map(format_system_time_rfc3339),
        lease_resource: row.get(20),
        lease_id: row.get(21),
        round_key: row.get(22),
        urgent,
        metadata,
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

async fn verify_task_exists_tx(tx: &Transaction<'_>, task_id: &str) -> Result<String, StoreError> {
    let row = tx
        .query_opt("SELECT status FROM qm.tasks WHERE id = $1", &[&task_id])
        .await
        .map_err(|source| StoreError::Query {
            context: "verify task exists for message",
            source,
        })?;
    let Some(row) = row else {
        return Err(StoreError::TaskNotFound(task_id.to_string()));
    };
    Ok(row.get(0))
}

async fn append_message_note_tx(
    tx: &Transaction<'_>,
    task_id: &str,
    actor: &str,
    body: &str,
    now: SystemTime,
) -> Result<i32, StoreError> {
    let next_seq: i32 = tx
        .query_one(
            "SELECT COALESCE(MAX(seq), 0) + 1 FROM qm.task_notes WHERE task_id = $1",
            &[&task_id],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "compute next note seq for broadcast",
            source,
        })?
        .get(0);

    let row = tx
        .query_one(
            "INSERT INTO qm.task_notes (task_id, seq, actor, body, created_at) \
             VALUES ($1, $2, $3, $4, $5) \
             RETURNING id, seq",
            &[&task_id, &next_seq, &actor, &body, &now],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "insert broadcast task note",
            source,
        })?;
    let note_id: i64 = row.get(0);
    let note_seq: i32 = row.get(1);
    append_event_tx(
        tx,
        "task.note_added",
        "task",
        task_id,
        actor,
        &json!({ "note_id": note_id, "seq": note_seq }),
        now,
    )
    .await?;
    Ok(note_seq)
}

fn normalize_optional_task_id(raw: Option<&str>) -> Result<Option<String>, StoreError> {
    match raw.map(str::trim).filter(|s| !s.is_empty()) {
        Some(id) => Ok(Some(require_task_id(id, "task id")?)),
        None => Ok(None),
    }
}

fn collect_task_refs<'a>(a: &'a str, b: Option<&'a str>) -> Vec<&'a str> {
    let mut out = vec![a];
    if let Some(other) = b {
        if other != a {
            out.push(other);
        }
    }
    out
}
