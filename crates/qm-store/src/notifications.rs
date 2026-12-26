//! Postgres persistence for Sprint 3 coalesced notification episodes
//! (`qm.notification_episodes`) and W3C Web Push subscriptions (`qm.push_subscriptions`).

use std::time::SystemTime;

use qm_core::{
    detect_notification, format_system_time_rfc3339, mint_protocol_id, require_episode_id,
    require_push_sub_id, transition_notification, truncate_to_micros, DetectNotificationCommand,
    DomainError, NotificationAggregate, NotificationCategory, NotificationCommand,
    NotificationEpisode, NotificationState, NotificationUrgency, PushSubscriptionRecord,
    QuietHoursConfig, MAX_NOTIFY_RETRIES,
};
use serde_json::json;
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
    payload: &serde_json::Value,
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

const SELECT_EPISODE_COLS: &str = "\
    episode_id, dedupe_key, category, urgency, state, title, body, click_path, \
    attempts, next_retry_at, source_event_id, created_at, updated_at";

const SELECT_PUSH_SUB_COLS: &str = "\
    sub_id, device_name, endpoint, p256dh, auth_secret, created_at, last_success_at";

/// Input for detecting/enqueuing a notification episode (with supersession by `dedupe_key`).
#[derive(Debug, Clone)]
pub struct EnqueueNotificationInput {
    pub dedupe_key: String,
    pub category: NotificationCategory,
    pub urgency: NotificationUrgency,
    pub title: String,
    pub body: String,
    pub click_path: String,
    pub source_event_id: Option<String>,
    pub quiet_hours: Option<QuietHoursConfig>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Result of [`WriteStore::enqueue_notification`].
#[derive(Debug, Clone)]
pub struct EnqueueNotificationResult {
    pub episode: NotificationEpisode,
    pub superseded_episode_id: Option<String>,
}

/// Input for registering or updating a W3C Web Push subscription.
#[derive(Debug, Clone)]
pub struct UpsertPushSubscriptionInput {
    pub device_name: String,
    pub endpoint: String,
    pub p256dh: String,
    pub auth_secret: String,
    pub now: Option<SystemTime>,
}

fn scan_episode(row: &Row) -> Result<(NotificationEpisode, NotificationAggregate), StoreError> {
    let category_str: String = row.get(2);
    let category = NotificationCategory::parse(&category_str)?;
    let urgency_str: String = row.get(3);
    let urgency = NotificationUrgency::parse(&urgency_str)?;
    let state_str: String = row.get(4);
    let state = NotificationState::parse(&state_str)?;
    let next_retry_at: Option<SystemTime> = row.get(9);
    let created_at: SystemTime = row.get(11);
    let updated_at: SystemTime = row.get(12);

    let ep = NotificationEpisode {
        episode_id: row.get(0),
        dedupe_key: row.get(1),
        category,
        urgency,
        state,
        title: row.get(5),
        body: row.get(6),
        click_path: row.get(7),
        attempts: row.get(8),
        next_retry_at: next_retry_at.map(format_system_time_rfc3339),
        source_event_id: row.get(10),
        created_at: format_system_time_rfc3339(created_at),
        updated_at: format_system_time_rfc3339(updated_at),
    };
    let agg = NotificationAggregate {
        episode_id: ep.episode_id.clone(),
        dedupe_key: ep.dedupe_key.clone(),
        category,
        urgency,
        state,
        title: ep.title.clone(),
        body: ep.body.clone(),
        click_path: ep.click_path.clone(),
        attempts: ep.attempts,
        next_retry_at: next_retry_at.map(truncate_to_micros),
        source_event_id: ep.source_event_id.clone(),
        created_at: truncate_to_micros(created_at),
    };
    Ok((ep, agg))
}

fn scan_push_sub(row: &Row) -> PushSubscriptionRecord {
    let created_at: SystemTime = row.get(5);
    let last_success_at: Option<SystemTime> = row.get(6);
    PushSubscriptionRecord {
        sub_id: row.get(0),
        device_name: row.get(1),
        endpoint: row.get(2),
        p256dh: row.get(3),
        auth_secret: row.get(4),
        created_at: format_system_time_rfc3339(created_at),
        last_success_at: last_success_at.map(format_system_time_rfc3339),
    }
}

async fn update_episode_tx(
    tx: &Transaction<'_>,
    agg: &NotificationAggregate,
    now: SystemTime,
) -> Result<NotificationEpisode, StoreError> {
    let sql = format!(
        "UPDATE qm.notification_episodes \
         SET state = $2, attempts = $3, next_retry_at = $4, updated_at = $5 \
         WHERE episode_id = $1 \
         RETURNING {SELECT_EPISODE_COLS}"
    );
    let row = tx
        .query_one(
            &sql,
            &[
                &agg.episode_id,
                &agg.state.as_str(),
                &agg.attempts,
                &agg.next_retry_at,
                &now,
            ],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "update notification episode",
            source,
        })?;
    Ok(scan_episode(&row)?.0)
}

async fn list_notifications_tx(
    tx: &Transaction<'_>,
    state: Option<NotificationState>,
    limit: i64,
) -> Result<Vec<NotificationEpisode>, StoreError> {
    let lim = limit.clamp(1, 500);
    let state_param = state.map(|s| s.as_str().to_string());
    let sql = format!(
        "SELECT {SELECT_EPISODE_COLS} \
         FROM qm.notification_episodes \
         WHERE ($1::text IS NULL OR state = $1) \
         ORDER BY created_at DESC, episode_id DESC \
         LIMIT $2"
    );
    let rows = tx
        .query(&sql, &[&state_param, &lim])
        .await
        .map_err(|source| StoreError::Query {
            context: "list notification episodes",
            source,
        })?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        out.push(scan_episode(&row)?.0);
    }
    Ok(out)
}

async fn list_push_subs_tx(
    tx: &Transaction<'_>,
) -> Result<Vec<PushSubscriptionRecord>, StoreError> {
    let sql = format!(
        "SELECT {SELECT_PUSH_SUB_COLS} FROM qm.push_subscriptions ORDER BY created_at DESC"
    );
    let rows = tx
        .query(&sql, &[])
        .await
        .map_err(|source| StoreError::Query {
            context: "list push subscriptions",
            source,
        })?;
    Ok(rows.iter().map(scan_push_sub).collect())
}

impl Store {
    pub async fn list_notifications(
        &self,
        state: Option<NotificationState>,
        limit: i64,
    ) -> Result<Vec<NotificationEpisode>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_notifications tx",
                source,
            })?;
        let list = list_notifications_tx(&tx, state, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_notifications tx",
            source,
        })?;
        Ok(list)
    }

    pub async fn list_push_subscriptions(&self) -> Result<Vec<PushSubscriptionRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_push_subscriptions tx",
                source,
            })?;
        let list = list_push_subs_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_push_subscriptions tx",
            source,
        })?;
        Ok(list)
    }
}

impl WriteStore {
    pub async fn list_notifications(
        &self,
        state: Option<NotificationState>,
        limit: i64,
    ) -> Result<Vec<NotificationEpisode>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_notifications tx",
                source,
            })?;
        let list = list_notifications_tx(&tx, state, limit).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_notifications tx",
            source,
        })?;
        Ok(list)
    }

    pub async fn list_push_subscriptions(&self) -> Result<Vec<PushSubscriptionRecord>, StoreError> {
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin list_push_subscriptions tx",
                source,
            })?;
        let list = list_push_subs_tx(&tx).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit list_push_subscriptions tx",
            source,
        })?;
        Ok(list)
    }

    /// Detects and persists a notification episode. If an active episode with
    /// the same `dedupe_key` already exists (in `detected`, `held_quiet`, or
    /// `failed`), atomically supersedes it before inserting the new episode
    /// so the partial unique index `idx_qm_notification_active_dedupe` holds.
    /// If an active episode is currently `attempting`, updates its text/urgency
    /// in place and returns it to avoid violating the active unique index.
    pub async fn enqueue_notification(
        &self,
        input: &EnqueueNotificationInput,
    ) -> Result<EnqueueNotificationResult, StoreError> {
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let episode_id = mint_protocol_id("ntf")?;
        let tr = detect_notification(
            DetectNotificationCommand {
                episode_id,
                dedupe_key: input.dedupe_key.clone(),
                category: input.category,
                urgency: input.urgency,
                title: input.title.clone(),
                body: input.body.clone(),
                click_path: input.click_path.clone(),
                source_event_id: input.source_event_id.clone(),
                quiet_hours: input.quiet_hours.clone(),
            },
            now,
        )?;
        let ep = &tr.episode;

        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin enqueue_notification tx",
                source,
            })?;

        // Advisory xact lock on dedupe_key prevents concurrent inserts from racing the partial unique index.
        let lock_id = qm_core::advisory_lock_id("notify_dedupe", &ep.dedupe_key);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "lock notification dedupe_key",
                source,
            })?;

        let existing_sql = format!(
            "SELECT {SELECT_EPISODE_COLS} \
             FROM qm.notification_episodes \
             WHERE dedupe_key = $1 \
               AND state IN ('detected','held_quiet','attempting','failed') \
             FOR UPDATE"
        );
        let mut superseded_episode_id = None;
        if let Some(row) = tx
            .query_opt(&existing_sql, &[&ep.dedupe_key])
            .await
            .map_err(|source| StoreError::Query {
                context: "select active dedupe notification",
                source,
            })?
        {
            let (existing_ep, existing_agg) = scan_episode(&row)?;
            if existing_agg.state == NotificationState::Attempting {
                // Already mid-delivery; do not duplicate or violate partial unique index.
                tx.commit().await.map_err(|source| StoreError::Query {
                    context: "commit enqueue_notification (existing attempting)",
                    source,
                })?;
                return Ok(EnqueueNotificationResult {
                    episode: existing_ep,
                    superseded_episode_id: None,
                });
            }
            let sup_tr =
                transition_notification(&existing_agg, NotificationCommand::Supersede, now)?;
            let _ = update_episode_tx(&tx, &sup_tr.episode, now).await?;
            if let Some(ev_kind) = sup_tr.event_kind {
                let _ = append_minted_event_tx(
                    &tx,
                    ev_kind,
                    "notification",
                    &existing_agg.episode_id,
                    &input.actor,
                    &json!({
                        "episode_id": existing_agg.episode_id,
                        "superseded_by": ep.episode_id,
                        "dedupe_key": ep.dedupe_key,
                    }),
                    now,
                )
                .await?;
            }
            superseded_episode_id = Some(existing_agg.episode_id);
        }

        let insert_sql = format!(
            "INSERT INTO qm.notification_episodes ( \
                 episode_id, dedupe_key, category, urgency, state, title, body, \
                 click_path, attempts, next_retry_at, source_event_id, created_at, updated_at \
             ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12) \
             RETURNING {SELECT_EPISODE_COLS}"
        );
        let row = tx
            .query_one(
                &insert_sql,
                &[
                    &ep.episode_id,
                    &ep.dedupe_key,
                    &ep.category.as_str(),
                    &ep.urgency.as_str(),
                    &ep.state.as_str(),
                    &ep.title,
                    &ep.body,
                    &ep.click_path,
                    &ep.attempts,
                    &ep.next_retry_at,
                    &ep.source_event_id,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert qm.notification_episodes",
                source,
            })?;

        if let Some(ev_kind) = tr.event_kind {
            let _ = append_minted_event_tx(
                &tx,
                ev_kind,
                "notification",
                &ep.episode_id,
                &input.actor,
                &json!({
                    "episode_id": ep.episode_id,
                    "dedupe_key": ep.dedupe_key,
                    "category": ep.category.as_str(),
                    "urgency": ep.urgency.as_str(),
                    "state": ep.state.as_str(),
                }),
                now,
            )
            .await?;
        }

        let (inserted, _) = scan_episode(&row)?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit enqueue_notification tx",
            source,
        })?;
        Ok(EnqueueNotificationResult {
            episode: inserted,
            superseded_episode_id,
        })
    }

    /// Cancels any active/held_quiet notification episode matching `dedupe_key`
    /// (for example when a draft is approved/rejected or decision answered during quiet hours).
    pub async fn cancel_notification_by_dedupe_key(
        &self,
        dedupe_key: &str,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<Option<NotificationEpisode>, StoreError> {
        let key = dedupe_key.trim();
        if key.is_empty() {
            return Ok(None);
        }
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin cancel_notification_by_dedupe_key tx",
                source,
            })?;

        let sql = format!(
            "SELECT {SELECT_EPISODE_COLS} \
             FROM qm.notification_episodes \
             WHERE dedupe_key = $1 AND state IN ('detected','held_quiet','failed') \
             FOR UPDATE"
        );
        let Some(row) = tx
            .query_opt(&sql, &[&key])
            .await
            .map_err(|source| StoreError::Query {
                context: "select active notification by dedupe_key",
                source,
            })?
        else {
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit empty cancel_notification_by_dedupe_key tx",
                source,
            })?;
            return Ok(None);
        };

        let (_, agg) = scan_episode(&row)?;
        let tr = transition_notification(&agg, NotificationCommand::Cancel, now)?;
        let updated = update_episode_tx(&tx, &tr.episode, now).await?;
        if let Some(ev_kind) = tr.event_kind {
            let _ = append_minted_event_tx(
                &tx,
                ev_kind,
                "notification",
                &agg.episode_id,
                actor,
                &json!({ "episode_id": agg.episode_id, "dedupe_key": key }),
                now,
            )
            .await?;
        }
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit cancel_notification_by_dedupe_key tx",
            source,
        })?;
        Ok(Some(updated))
    }

    /// Releases `held_quiet` episodes whose quiet hours ended (`next_retry_at <= now`)
    /// back into `detected` so the dispatcher can batch and deliver them.
    pub async fn release_due_quiet_notifications(
        &self,
        now: SystemTime,
    ) -> Result<Vec<NotificationEpisode>, StoreError> {
        let now = truncate_to_micros(now);
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin release_due_quiet_notifications tx",
                source,
            })?;
        let sql = format!(
            "SELECT {SELECT_EPISODE_COLS} \
             FROM qm.notification_episodes \
             WHERE state = 'held_quiet' AND (next_retry_at IS NULL OR next_retry_at <= $1) \
             ORDER BY created_at ASC \
             FOR UPDATE"
        );
        let rows = tx
            .query(&sql, &[&now])
            .await
            .map_err(|source| StoreError::Query {
                context: "select due held_quiet notifications",
                source,
            })?;
        let mut released = Vec::with_capacity(rows.len());
        for row in rows {
            let (_, agg) = scan_episode(&row)?;
            let tr = transition_notification(&agg, NotificationCommand::ReleaseQuietHours, now)?;
            released.push(update_episode_tx(&tx, &tr.episode, now).await?);
        }
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit release_due_quiet_notifications tx",
            source,
        })?;
        Ok(released)
    }

    /// Lists episodes ready to attempt (`detected` or `failed` with `attempts < MAX_NOTIFY_RETRIES`
    /// and `next_retry_at <= now`).
    pub async fn list_due_notifications(
        &self,
        now: SystemTime,
        limit: i64,
    ) -> Result<Vec<NotificationEpisode>, StoreError> {
        let client = self.get_conn().await?;
        let sql = format!(
            "SELECT {SELECT_EPISODE_COLS} \
             FROM qm.notification_episodes \
             WHERE state IN ('detected','failed') \
               AND attempts < $1 \
               AND (next_retry_at IS NULL OR next_retry_at <= $2) \
             ORDER BY \
               CASE urgency WHEN 'critical' THEN 0 WHEN 'normal' THEN 1 ELSE 2 END ASC, \
               created_at ASC \
             LIMIT $3"
        );
        let rows = client
            .query(
                &sql,
                &[
                    &MAX_NOTIFY_RETRIES,
                    &truncate_to_micros(now),
                    &limit.clamp(1, 200),
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "list due notifications",
                source,
            })?;
        rows.iter()
            .map(scan_episode)
            .map(|r| r.map(|(e, _)| e))
            .collect()
    }

    /// Transitions a batch of due episodes to `attempting` (or `held_quiet` if inside quiet hours).
    pub async fn begin_notification_attempts(
        &self,
        episode_ids: &[String],
        quiet_hours: Option<&QuietHoursConfig>,
        now: SystemTime,
    ) -> Result<Vec<NotificationEpisode>, StoreError> {
        let now = truncate_to_micros(now);
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin begin_notification_attempts tx",
                source,
            })?;

        let mut attempting = Vec::new();
        for raw_id in episode_ids {
            let id = require_episode_id(raw_id)?;
            let sql = format!(
                "SELECT {SELECT_EPISODE_COLS} FROM qm.notification_episodes \
                 WHERE episode_id = $1 FOR UPDATE"
            );
            let Some(row) =
                tx.query_opt(&sql, &[&id])
                    .await
                    .map_err(|source| StoreError::Query {
                        context: "lock notification episode for attempt",
                        source,
                    })?
            else {
                continue;
            };
            let (_, agg) = scan_episode(&row)?;
            if !matches!(
                agg.state,
                NotificationState::Detected | NotificationState::Failed
            ) || agg.attempts >= MAX_NOTIFY_RETRIES
            {
                continue;
            }
            if let Some(qh) = quiet_hours {
                if qh.contains(now) {
                    let hold = transition_notification(
                        &agg,
                        NotificationCommand::HoldQuiet {
                            until: truncate_to_micros(qh.next_window_end(now)),
                        },
                        now,
                    )?;
                    let _ = update_episode_tx(&tx, &hold.episode, now).await?;
                    continue;
                }
            }
            let tr = transition_notification(
                &agg,
                NotificationCommand::BeginAttempt {
                    quiet_hours: quiet_hours.cloned(),
                },
                now,
            )?;
            attempting.push(update_episode_tx(&tx, &tr.episode, now).await?);
        }

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit begin_notification_attempts tx",
            source,
        })?;
        Ok(attempting)
    }

    /// Completes an in-flight notification attempt (`attempting -> submitted | failed | unknown`).
    pub async fn complete_notification_attempt(
        &self,
        episode_id: &str,
        command: NotificationCommand,
        actor: &str,
        now: Option<SystemTime>,
    ) -> Result<NotificationEpisode, StoreError> {
        let id = require_episode_id(episode_id)?;
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::ReadCommitted)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin complete_notification_attempt tx",
                source,
            })?;
        let sql = format!(
            "SELECT {SELECT_EPISODE_COLS} FROM qm.notification_episodes \
             WHERE episode_id = $1 FOR UPDATE"
        );
        let row = tx
            .query_one(&sql, &[&id])
            .await
            .map_err(|source| StoreError::Query {
                context: "select attempting notification",
                source,
            })?;
        let (_, agg) = scan_episode(&row)?;
        let tr = transition_notification(&agg, command, now)?;
        let updated = update_episode_tx(&tx, &tr.episode, now).await?;
        if let Some(ev_kind) = tr.event_kind {
            let _ = append_minted_event_tx(
                &tx,
                ev_kind,
                "notification",
                &id,
                actor,
                &json!({
                    "episode_id": id,
                    "state": tr.episode.state.as_str(),
                    "attempts": tr.episode.attempts,
                }),
                now,
            )
            .await?;
        }
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit complete_notification_attempt tx",
            source,
        })?;
        Ok(updated)
    }

    /// Defers due non-critical notification episodes (`detected` or retryable `failed`)
    /// whose `next_retry_at` is earlier than `until` so cooldown holds never leave a
    /// past deadline that would spin the scheduler loop.
    pub async fn defer_notifications_for_cooldown(
        &self,
        until: SystemTime,
        now: SystemTime,
    ) -> Result<u64, StoreError> {
        let until = truncate_to_micros(until);
        let now = truncate_to_micros(now);
        let client = self.get_conn().await?;
        let n = client
            .execute(
                "UPDATE qm.notification_episodes \
                 SET next_retry_at = $1, updated_at = $2 \
                 WHERE state IN ('detected','failed') \
                   AND urgency <> 'critical' \
                   AND attempts < $3 \
                   AND (next_retry_at IS NULL OR next_retry_at < $1)",
                &[&until, &now, &MAX_NOTIFY_RETRIES],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "defer notifications for cooldown",
                source,
            })?;
        Ok(n)
    }

    /// Moves any due `detected`/`failed` episodes into `held_quiet` until quiet hours end
    /// so no past `next_retry_at` remains during quiet hours.
    pub async fn hold_due_notifications_for_quiet_hours(
        &self,
        until: SystemTime,
        now: SystemTime,
    ) -> Result<u64, StoreError> {
        let until = truncate_to_micros(until);
        let now = truncate_to_micros(now);
        let client = self.get_conn().await?;
        let n = client
            .execute(
                "UPDATE qm.notification_episodes \
                 SET state = 'held_quiet', next_retry_at = $1, updated_at = $2 \
                 WHERE state IN ('detected','failed') \
                   AND attempts < $3 \
                   AND (next_retry_at IS NULL OR next_retry_at <= $2)",
                &[&until, &now, &MAX_NOTIFY_RETRIES],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "hold due notifications for quiet hours",
                source,
            })?;
        Ok(n)
    }

    /// Crash-recovery helper: marks any orphaned `attempting` episodes as `unknown`
    /// (never blindly retrying ambiguous outcomes after a supervisor restart).
    pub async fn recover_attempting_notifications(
        &self,
        now: SystemTime,
    ) -> Result<u64, StoreError> {
        let client = self.get_conn().await?;
        let n = client
            .execute(
                "UPDATE qm.notification_episodes \
                 SET state = 'unknown', next_retry_at = NULL, updated_at = $1 \
                 WHERE state = 'attempting'",
                &[&truncate_to_micros(now)],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "recover attempting notifications",
                source,
            })?;
        Ok(n)
    }

    /// Registers or updates a W3C Web Push subscription (deduplicated by `endpoint`).
    pub async fn upsert_push_subscription(
        &self,
        input: &UpsertPushSubscriptionInput,
    ) -> Result<PushSubscriptionRecord, StoreError> {
        let device_name = input.device_name.trim();
        let endpoint = input.endpoint.trim();
        let p256dh = input.p256dh.trim();
        let auth_secret = input.auth_secret.trim();
        if device_name.is_empty() || device_name.len() > 128 {
            return Err(StoreError::Domain(DomainError::InvalidInput(
                "device_name must be 1..=128 bytes".into(),
            )));
        }
        if endpoint.is_empty() || !endpoint.starts_with("https://") {
            return Err(StoreError::Domain(DomainError::InvalidInput(
                "push subscription endpoint must be an https URL".into(),
            )));
        }
        if p256dh.is_empty() || auth_secret.is_empty() {
            return Err(StoreError::Domain(DomainError::InvalidInput(
                "push subscription requires non-empty p256dh and auth_secret".into(),
            )));
        }

        let sub_id = mint_protocol_id("psb")?;
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let client = self.get_conn().await?;
        let sql = format!(
            "INSERT INTO qm.push_subscriptions (sub_id, device_name, endpoint, p256dh, auth_secret, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6) \
             ON CONFLICT (endpoint) DO UPDATE \
             SET device_name = EXCLUDED.device_name, \
                 p256dh = EXCLUDED.p256dh, \
                 auth_secret = EXCLUDED.auth_secret \
             RETURNING {SELECT_PUSH_SUB_COLS}"
        );
        let row = client
            .query_one(
                &sql,
                &[
                    &sub_id,
                    &device_name,
                    &endpoint,
                    &p256dh,
                    &auth_secret,
                    &now,
                ],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "upsert push subscription",
                source,
            })?;
        Ok(scan_push_sub(&row))
    }

    pub async fn delete_push_subscription(&self, sub_id: &str) -> Result<bool, StoreError> {
        let id = require_push_sub_id(sub_id)?;
        let client = self.get_conn().await?;
        let n = client
            .execute(
                "DELETE FROM qm.push_subscriptions WHERE sub_id = $1",
                &[&id],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "delete push subscription",
                source,
            })?;
        Ok(n > 0)
    }

    pub async fn mark_push_subscription_success(
        &self,
        sub_id: &str,
        now: SystemTime,
    ) -> Result<(), StoreError> {
        let id = require_push_sub_id(sub_id)?;
        let client = self.get_conn().await?;
        let _ = client
            .execute(
                "UPDATE qm.push_subscriptions SET last_success_at = $2 WHERE sub_id = $1",
                &[&id, &truncate_to_micros(now)],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "update push subscription last_success_at",
                source,
            })?;
        Ok(())
    }
}
