//! PostgreSQL `LISTEN qm_events` event stream, reconcile engine advisory lock,
//! and upcoming deadline queries for `ReconcileEngine` (`--once` / `--watch`).

use std::time::{Duration, SystemTime};

use futures_util::future::poll_fn;
use qm_core::{advisory_lock_id, truncate_to_micros};
use serde::{Deserialize, Serialize};
use tokio::sync::mpsc;
use tokio_postgres::{AsyncMessage, Client, Config as PgConfig, NoTls};

use crate::error::StoreError;
use crate::store::{ConnectConfig, Store};
use crate::write::WriteStore;

/// Postgres `NOTIFY` channel fired by `qm.trg_qm_events_notify` on every
/// `qm.events` INSERT (`0001_initial.sql`).
pub const QM_EVENTS_CHANNEL: &str = "qm_events";

/// Parsed notification payload emitted by `qm.notify_event_insert()`
/// (`<seq>:<kind>:<entity_id>`).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct QmEventNotification {
    pub seq: i64,
    pub kind: String,
    pub entity_id: String,
    pub raw: String,
}

impl QmEventNotification {
    /// Parses `<seq>:<kind>:<entity_id>` emitted by `qm.notify_event_insert()`.
    pub fn parse(raw: &str) -> Self {
        let mut parts = raw.splitn(3, ':');
        let seq = parts
            .next()
            .and_then(|s| s.parse::<i64>().ok())
            .unwrap_or(0);
        let kind = parts.next().unwrap_or("").to_string();
        let entity_id = parts.next().unwrap_or("").to_string();
        Self {
            seq,
            kind,
            entity_id,
            raw: raw.to_string(),
        }
    }
}

/// Active `LISTEN qm_events` connection forwarding Postgres notifications over
/// an async channel until dropped.
pub struct EventListener {
    _client: Client,
    rx: mpsc::Receiver<QmEventNotification>,
    driver_handle: tokio::task::JoinHandle<()>,
}

impl EventListener {
    /// Connects a dedicated Postgres session, runs `LISTEN qm_events`, and
    /// begins forwarding notifications to [`Self::recv`].
    pub async fn connect(config: &ConnectConfig) -> Result<Self, StoreError> {
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&config.host);
        pg_cfg.dbname(&config.dbname);
        pg_cfg.user(&config.user);
        pg_cfg.options("-c default_transaction_read_only=on");

        let (client, mut connection) =
            pg_cfg
                .connect(NoTls)
                .await
                .map_err(|err| StoreError::CannotConnect {
                    host: config.host.clone(),
                    dbname: config.dbname.clone(),
                    user: config.user.clone(),
                    detail: err.to_string(),
                })?;

        let (tx, rx) = mpsc::channel::<QmEventNotification>(256);

        let driver_handle = tokio::spawn(async move {
            loop {
                match poll_fn(|cx| connection.poll_message(cx)).await {
                    Some(Ok(AsyncMessage::Notification(notif))) => {
                        if notif.channel() == QM_EVENTS_CHANNEL {
                            let parsed = QmEventNotification::parse(notif.payload());
                            if tx.try_send(parsed).is_err() {
                                // Channel full or closed; coalesce if full, stop if closed.
                                if tx.is_closed() {
                                    break;
                                }
                            }
                        }
                    }
                    Some(Ok(_)) => {}
                    Some(Err(_)) | None => break,
                }
            }
        });

        client
            .batch_execute(&format!("LISTEN {QM_EVENTS_CHANNEL}"))
            .await
            .map_err(|source| StoreError::Query {
                context: "LISTEN qm_events",
                source,
            })?;

        Ok(Self {
            _client: client,
            rx,
            driver_handle,
        })
    }

    /// Awaits the next `qm_events` notification, or returns `None` if the
    /// Postgres connection closed.
    pub async fn recv(&mut self) -> Option<QmEventNotification> {
        self.rx.recv().await
    }

    /// Non-blocking drain of any additional queued notifications (used for
    /// coalescing burst writes during debounce).
    pub fn try_recv(&mut self) -> Option<QmEventNotification> {
        self.rx.try_recv().ok()
    }
}

impl Drop for EventListener {
    fn drop(&mut self) {
        self.driver_handle.abort();
    }
}

/// Dedicated session-level PostgreSQL advisory lock held across a live
/// `ReconcileEngine` pass so overlapping timers, watch loops, or manual
/// runs never double-start reviews or race Herdr/git teardown.
pub struct ReconcileEngineLock {
    client: Option<Client>,
    lock_id: i64,
    conn_handle: Option<tokio::task::JoinHandle<()>>,
}

impl ReconcileEngineLock {
    /// Explicitly unlocks the advisory lock and closes the dedicated session.
    pub async fn release(mut self) {
        if let Some(client) = self.client.take() {
            let _ = client
                .execute("SELECT pg_advisory_unlock($1)", &[&self.lock_id])
                .await;
            drop(client);
        }
        if let Some(handle) = self.conn_handle.take() {
            let _ = handle.await;
        }
    }
}

impl Drop for ReconcileEngineLock {
    fn drop(&mut self) {
        drop(self.client.take());
        if let Some(handle) = self.conn_handle.take() {
            handle.abort();
        }
    }
}

/// Kind of upcoming deadline tracked in `ReconcileEngine`'s and `WatchEngine`'s
/// unified min-heap scheduler.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DeadlineKind {
    MessageDeadline,
    LeaseExpiry,
    CleanupIdleGrace,
    HoldExpiry,
    ClaimExpiry,
    WatchPoll,
    WatchExpiry,
    RoutineDue,
    DraftExpiry,
    NotificationRetry,
    QuietHoursEnd,
    WakeWindowOpen,
}

/// One scheduled future (or overdue) deadline observed in Postgres for
/// zero-polling wakeup calculation in `--watch` mode.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
pub struct ScheduledDeadline {
    pub due_at: SystemTime,
    pub kind: DeadlineKind,
    pub entity_id: String,
}

impl Store {
    /// Opens a read-only `LISTEN qm_events` listener on this store's connection config.
    pub async fn listen_events(&self) -> Result<EventListener, StoreError> {
        EventListener::connect(self.config()).await
    }

    /// Queries the earliest known upcoming deadlines across open messages,
    /// active leases, pending `skipped_live_worker` cleanups (`closed_at + idle_grace`),
    /// active task holds, and timed claims.
    pub async fn upcoming_reconcile_deadlines(
        &self,
        idle_grace: Duration,
    ) -> Result<Vec<ScheduledDeadline>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_upcoming_deadlines(&mut client, idle_grace).await
    }
}

impl WriteStore {
    /// Opens a `LISTEN qm_events` listener on this store's connection config.
    pub async fn listen_events(&self) -> Result<EventListener, StoreError> {
        EventListener::connect(self.config()).await
    }

    /// Queries the earliest known upcoming deadlines across open messages,
    /// active leases, pending `skipped_live_worker` cleanups (`closed_at + idle_grace`),
    /// active task holds, and timed claims.
    pub async fn upcoming_reconcile_deadlines(
        &self,
        idle_grace: Duration,
    ) -> Result<Vec<ScheduledDeadline>, StoreError> {
        let mut client = self.get_conn().await?;
        fetch_upcoming_deadlines(&mut client, idle_grace).await
    }

    /// Attempts to acquire the non-blocking global session advisory lock for a
    /// unified `ReconcileEngine` pass. Returns `Ok(None)` when another pass is
    /// already active.
    pub async fn try_acquire_reconcile_engine_lock(
        &self,
    ) -> Result<Option<ReconcileEngineLock>, StoreError> {
        self.try_acquire_named_engine_lock("reconcile_engine", "global")
            .await
    }

    /// Attempts to acquire the non-blocking global session advisory lock for the
    /// unified `WatchEngine` control loop so slow external probes never contend
    /// with local task/cleanup reconciliation.
    pub async fn try_acquire_watch_engine_lock(
        &self,
    ) -> Result<Option<ReconcileEngineLock>, StoreError> {
        self.try_acquire_named_engine_lock("watch_engine", "global")
            .await
    }

    async fn try_acquire_named_engine_lock(
        &self,
        namespace: &str,
        key: &str,
    ) -> Result<Option<ReconcileEngineLock>, StoreError> {
        let cfg = self.config();
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&cfg.host);
        pg_cfg.dbname(&cfg.dbname);
        pg_cfg.user(&cfg.user);

        let (client, connection) =
            pg_cfg
                .connect(NoTls)
                .await
                .map_err(|err| StoreError::CannotConnect {
                    host: cfg.host.clone(),
                    dbname: cfg.dbname.clone(),
                    user: cfg.user.clone(),
                    detail: err.to_string(),
                })?;

        let conn_handle = tokio::spawn(async move {
            let _ = connection.await;
        });

        let lock_id = advisory_lock_id(namespace, key);
        let row = client
            .query_one("SELECT pg_try_advisory_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire engine advisory lock",
                source,
            })?;
        let acquired: bool = row.get(0);
        if !acquired {
            drop(client);
            let _ = conn_handle.await;
            return Ok(None);
        }

        Ok(Some(ReconcileEngineLock {
            client: Some(client),
            lock_id,
            conn_handle: Some(conn_handle),
        }))
    }
}

async fn fetch_upcoming_deadlines(
    client: &mut deadpool_postgres::Object,
    idle_grace: Duration,
) -> Result<Vec<ScheduledDeadline>, StoreError> {
    let tx = client
        .build_transaction()
        .read_only(true)
        .start()
        .await
        .map_err(|source| StoreError::Query {
            context: "begin upcoming_reconcile_deadlines transaction",
            source,
        })?;

    let mut out = Vec::new();

    // 1. Earliest open message deadline.
    if let Some(row) = tx
        .query_opt(
            "SELECT id, deadline_at \
             FROM qm.messages \
             WHERE state = 'open' AND deadline_at IS NOT NULL \
             ORDER BY deadline_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next message deadline",
            source,
        })?
    {
        let id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::MessageDeadline,
            entity_id: id,
        });
    }

    // 2. Earliest held lease expiry.
    if let Some(row) = tx
        .query_opt(
            "SELECT lease_id, expires_at \
             FROM qm.leases \
             WHERE state = 'held' \
             ORDER BY expires_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next lease expiry",
            source,
        })?
    {
        let lease_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::LeaseExpiry,
            entity_id: lease_id,
        });
    }

    // 3. Earliest pending cleanup idle-grace expiry (closed_at + idle_grace).
    if let Some(row) = tx
        .query_opt(
            "SELECT t.id, t.closed_at \
             FROM qm.task_cleanup_state cs \
             JOIN qm.tasks t ON t.id = cs.task_id \
             WHERE t.status = 'closed' \
               AND t.closed_at IS NOT NULL \
               AND cs.outcome IN ('skipped_live_worker', 'partial', 'failed') \
             ORDER BY t.closed_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next cleanup idle grace deadline",
            source,
        })?
    {
        let task_id: String = row.get(0);
        let closed_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(closed_at + idle_grace),
            kind: DeadlineKind::CleanupIdleGrace,
            entity_id: task_id,
        });
    }

    // 4. Earliest active timed hold expiry.
    if let Some(row) = tx
        .query_opt(
            "SELECT id, hold_until \
             FROM qm.tasks \
             WHERE status <> 'closed' AND held_at IS NOT NULL AND hold_until IS NOT NULL \
             ORDER BY hold_until ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next hold expiry",
            source,
        })?
    {
        let task_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::HoldExpiry,
            entity_id: task_id,
        });
    }

    // 5. Earliest active timed claim expiry.
    if let Some(row) = tx
        .query_opt(
            "SELECT id, claim_expires_at \
             FROM qm.tasks \
             WHERE status <> 'closed' AND claimed_by <> '' AND claim_expires_at IS NOT NULL \
             ORDER BY claim_expires_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next claim expiry",
            source,
        })?
    {
        let task_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::ClaimExpiry,
            entity_id: task_id,
        });
    }

    // 6. Earliest pending draft action expiry.
    if let Some(row) = tx
        .query_opt(
            "SELECT draft_id, expires_at \
             FROM qm.draft_actions \
             WHERE state = 'pending_review' \
             ORDER BY expires_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next draft expiry",
            source,
        })?
    {
        let draft_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::DraftExpiry,
            entity_id: draft_id,
        });
    }

    // 7. Earliest due watch poll or cron routine check.
    if let Some(row) = tx
        .query_opt(
            "SELECT watch_id, probe_kind, next_check_at \
             FROM qm.watches \
             WHERE state IN ('armed', 'cooling_down', 'failed_backoff') \
             ORDER BY next_check_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next watch poll deadline",
            source,
        })?
    {
        let watch_id: String = row.get(0);
        let probe_kind: String = row.get(1);
        let due_at: SystemTime = row.get(2);
        let kind = if probe_kind == "cron_routine" {
            DeadlineKind::RoutineDue
        } else {
            DeadlineKind::WatchPoll
        };
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind,
            entity_id: watch_id,
        });
    }

    // 8. Earliest snoozed watch wake-window open.
    if let Some(row) = tx
        .query_opt(
            "SELECT watch_id, snoozed_until \
             FROM qm.watches \
             WHERE state = 'snoozed' AND snoozed_until IS NOT NULL \
             ORDER BY snoozed_until ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next snoozed watch wakeup",
            source,
        })?
    {
        let watch_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::WakeWindowOpen,
            entity_id: watch_id,
        });
    }

    // 9. Earliest active watch TTL expiry.
    if let Some(row) = tx
        .query_opt(
            "SELECT watch_id, expires_at \
             FROM qm.watches \
             WHERE expires_at IS NOT NULL \
               AND state IN ('armed', 'cooling_down', 'snoozed', 'failed_backoff', 'paused') \
             ORDER BY expires_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next watch expiry",
            source,
        })?
    {
        let watch_id: String = row.get(0);
        let due_at: SystemTime = row.get(1);
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind: DeadlineKind::WatchExpiry,
            entity_id: watch_id,
        });
    }

    // 10. Earliest notification retry or quiet-hours wake deadline.
    if let Some(row) = tx
        .query_opt(
            "SELECT episode_id, state, next_retry_at \
             FROM qm.notification_episodes \
             WHERE state IN ('detected', 'held_quiet', 'failed') \
               AND next_retry_at IS NOT NULL \
             ORDER BY next_retry_at ASC \
             LIMIT 1",
            &[],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "query next notification deadline",
            source,
        })?
    {
        let episode_id: String = row.get(0);
        let state: String = row.get(1);
        let due_at: SystemTime = row.get(2);
        let kind = if state == "held_quiet" {
            DeadlineKind::QuietHoursEnd
        } else {
            DeadlineKind::NotificationRetry
        };
        out.push(ScheduledDeadline {
            due_at: truncate_to_micros(due_at),
            kind,
            entity_id: episode_id,
        });
    }

    tx.commit().await.map_err(|source| StoreError::Query {
        context: "commit upcoming_reconcile_deadlines transaction",
        source,
    })?;
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_qm_events_notification_payload() {
        let parsed = QmEventNotification::parse("42:task.closed:t-abc123");
        assert_eq!(parsed.seq, 42);
        assert_eq!(parsed.kind, "task.closed");
        assert_eq!(parsed.entity_id, "t-abc123");

        let weird = QmEventNotification::parse("bad");
        assert_eq!(weird.seq, 0);
        assert_eq!(weird.kind, "");
        assert_eq!(weird.entity_id, "");
    }
}
