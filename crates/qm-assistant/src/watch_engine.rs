//! Unified Watch, Routine & Ingress Control Loop (`WatchEngine`, Loop 2).
//!
//! Runs inside `qm-desk` under the `watch_engine` PostgreSQL advisory lock:
//! - Wakes reactively on `LISTEN qm_events` (debounced 150ms) and on the exact
//!   earliest min-heap deadline (`BinaryHeap<Reverse<ScheduledDeadline>>`) from
//!   `upcoming_reconcile_deadlines` (`WatchPoll`, `WatchExpiry`, `RoutineDue`,
//!   `WakeWindowOpen`, `NotificationRetry`, `QuietHoursEnd`, `DraftExpiry`) —
//!   zero busy polling!
//! - Executes read-only probes with bounded concurrency (`buffer_unordered`)
//!   and strict per-probe `tokio::time::timeout`.
//! - Writes cryptographic `watch_probe` receipts (`art-<12 hex>`).
//! - Enforces Invariant I4 (causal wake-storm circuit breaker: `MAX_CAUSAL_DEPTH = 4`,
//!   `MAX_WAKES_PER_ROOT = 5 / 10m`) and prompt-injection hygiene
//!   (`[external-untrusted source=... id=...]`).
//! - External ingress can NEVER approve drafts or satisfy approval policies.

use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use futures_util::stream::{self, StreamExt};
use qm_core::{
    evaluate_wake_storm, format_ingress_envelopes, Clock, CreateTaskInput, ExternalIngressEnvelope,
    InputMode, InputSource, NotificationCategory, NotificationUrgency, SystemClock,
    WakeStormDecision, WatchCommand, WatchOnTrigger, WatchProbeKind, WatchRecord,
    DEFAULT_WATCH_CONCURRENCY, DEFAULT_WATCH_PROBE_TIMEOUT_SECS, MAX_WATCH_CONCURRENCY,
    MAX_WATCH_PROBE_TIMEOUT_SECS,
};
use qm_orchestrator::{compute_next_wakeup, DEFAULT_WATCH_DEBOUNCE, DEFAULT_WATCH_POLL_INTERVAL};
use qm_store::{
    CompleteWatchEvalInput, CompleteWatchEvalResult, EventListener, QmEventNotification,
    StoreError, WatchProbeReceiptInput, WriteStore,
};
use serde_json::{json, Value};
use tokio::sync::{mpsc, oneshot, watch};

use crate::notify::NotificationDispatcher;
use crate::probes::{ProbeRegistry, ProbeResult};
use crate::runner::redact_secrets;
use crate::turn_loop::{AdmitMessageRequest, TurnCoordinator};

/// Configuration for [`WatchEngine`].
#[derive(Debug, Clone)]
pub struct WatchEngineConfig {
    pub concurrency: usize,
    pub probe_timeout: Duration,
    pub fallback_poll_interval: Duration,
    pub debounce: Duration,
    pub idle_grace: Duration,
}

impl Default for WatchEngineConfig {
    fn default() -> Self {
        Self {
            concurrency: DEFAULT_WATCH_CONCURRENCY,
            probe_timeout: Duration::from_secs(DEFAULT_WATCH_PROBE_TIMEOUT_SECS),
            fallback_poll_interval: DEFAULT_WATCH_POLL_INTERVAL,
            debounce: DEFAULT_WATCH_DEBOUNCE,
            idle_grace: Duration::from_secs(qm_core::DEFAULT_CLEANUP_IDLE_GRACE_SECS),
        }
    }
}

impl WatchEngineConfig {
    pub fn effective_concurrency(&self) -> usize {
        self.concurrency.clamp(1, MAX_WATCH_CONCURRENCY)
    }

    pub fn effective_probe_timeout(&self) -> Duration {
        self.probe_timeout.clamp(
            Duration::from_secs(1),
            Duration::from_secs(MAX_WATCH_PROBE_TIMEOUT_SECS),
        )
    }
}

/// Out-of-band control hints delivered to the running [`WatchEngine`] loop.
pub enum WatchControlHint {
    WakeNow,
    ForceCheck {
        watch_id: String,
        reply: oneshot::Sender<Result<CompleteWatchEvalResult, String>>,
    },
}

/// Handle cloned into HTTP routes to wake or force-check watches immediately.
#[derive(Clone)]
pub struct WatchControlHandle {
    tx: mpsc::Sender<WatchControlHint>,
}

impl WatchControlHandle {
    pub fn wake_now(&self) {
        let _ = self.tx.try_send(WatchControlHint::WakeNow);
    }

    pub async fn force_check(&self, watch_id: String) -> Result<CompleteWatchEvalResult, String> {
        let (reply_tx, reply_rx) = oneshot::channel();
        self.tx
            .send(WatchControlHint::ForceCheck {
                watch_id,
                reply: reply_tx,
            })
            .await
            .map_err(|_| "watch engine loop is not running".to_string())?;
        reply_rx
            .await
            .map_err(|_| "watch engine dropped force-check response".to_string())?
    }
}

/// Summary of one [`WatchEngine::run_once`] pass.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct WatchPassReport {
    pub expired_watches: usize,
    pub woken_snoozed: usize,
    pub evaluated_watches: usize,
    pub triggers_emitted: usize,
    pub wake_storms_blocked: usize,
    pub notifications_submitted: usize,
}

/// Unified watch, routine, ingress, and notification control engine.
pub struct WatchEngine {
    store: WriteStore,
    probes: Arc<ProbeRegistry>,
    notifier: Arc<NotificationDispatcher>,
    coordinator: Arc<TurnCoordinator>,
    config: WatchEngineConfig,
    clock: Arc<dyn Clock>,
}

impl WatchEngine {
    pub fn new(
        store: WriteStore,
        probes: Arc<ProbeRegistry>,
        notifier: Arc<NotificationDispatcher>,
        coordinator: Arc<TurnCoordinator>,
        config: WatchEngineConfig,
    ) -> Self {
        Self::with_clock(
            store,
            probes,
            notifier,
            coordinator,
            config,
            Arc::new(SystemClock),
        )
    }

    pub fn with_clock(
        store: WriteStore,
        probes: Arc<ProbeRegistry>,
        notifier: Arc<NotificationDispatcher>,
        coordinator: Arc<TurnCoordinator>,
        config: WatchEngineConfig,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            store,
            probes,
            notifier,
            coordinator,
            config,
            clock,
        }
    }

    /// Creates a `(WatchControlHandle, mpsc::Receiver<WatchControlHint>)` pair.
    pub fn control_channel() -> (WatchControlHandle, mpsc::Receiver<WatchControlHint>) {
        let (tx, rx) = mpsc::channel(64);
        (WatchControlHandle { tx }, rx)
    }

    /// Recovers crashed in-flight `evaluating` watches and `attempting` notifications.
    pub async fn recover_on_startup(&self) -> Result<(), StoreError> {
        let now = self.clock.now();
        let _ = self.store.recover_evaluating_watches(now).await?;
        let _ = self.notifier.recover_on_startup().await?;
        Ok(())
    }

    /// Executes one forced read-only probe check for `watch_id`, recording its
    /// `watch_probe` receipt and handling any trigger side effects.
    pub async fn force_check_watch(
        &self,
        watch_id: &str,
    ) -> Result<CompleteWatchEvalResult, String> {
        let now = self.clock.now();
        let leased = self
            .store
            .begin_watch_evaluation(watch_id, true, Some(now))
            .await
            .map_err(|e| e.to_string())?;
        let (res, envelopes, summary) = self.evaluate_leased_watch(leased, now).await?;
        if res.emit_trigger {
            let _ = self
                .dispatch_trigger(
                    &res.watch,
                    res.trigger_event_id.as_deref(),
                    &summary,
                    &envelopes,
                    now,
                )
                .await;
        }
        if res.alert_operator_failures {
            let _ = self
                .notifier
                .enqueue(
                    format!("watch_fail:{}", res.watch.watch_id),
                    NotificationCategory::Problem,
                    NotificationUrgency::Normal,
                    format!("Watch failing repeatedly: {}", res.watch.label),
                    format!(
                        "{} consecutive errors: {}",
                        res.watch.consecutive_failures, res.watch.last_error
                    ),
                    "/desk",
                    res.trigger_event_id.clone(),
                )
                .await;
        }
        let _ = self.notifier.flush_due(now).await;
        Ok(res)
    }

    /// Runs one deterministic pass of TTL expiry, snoozed wakeups, bounded
    /// concurrent due-watch evaluation, and coalesced notification flushing.
    pub async fn run_once(&self) -> Result<WatchPassReport, StoreError> {
        let now = self.clock.now();
        let mut report = WatchPassReport::default();

        // 1. Expire due TTL watches.
        let expiring = self.store.list_expiring_watches(now, 100).await?;
        for w in expiring {
            if self
                .store
                .expire_watch(&w.watch_id, "watch_engine", Some(now))
                .await
                .is_ok()
            {
                report.expired_watches += 1;
            }
        }

        // 2. Wake snoozed watches whose wake window opened.
        let snoozed = self.store.list_due_snoozed_watches(now, 100).await?;
        for w in snoozed {
            if let Ok(woken) = self
                .store
                .wake_snoozed_watch(&w.watch_id, None, "watch_engine", Some(now))
                .await
            {
                report.woken_snoozed += 1;
                if woken.emit_trigger {
                    report.triggers_emitted += 1;
                    let summary = woken
                        .snoozed_payload
                        .as_ref()
                        .and_then(|v| v.get("summary").and_then(Value::as_str))
                        .unwrap_or(&woken.watch.label)
                        .to_string();
                    let envelopes: Vec<ExternalIngressEnvelope> = woken
                        .snoozed_payload
                        .as_ref()
                        .and_then(|v| v.get("envelopes"))
                        .and_then(|v| serde_json::from_value(v.clone()).ok())
                        .unwrap_or_default();
                    if self
                        .dispatch_trigger(
                            &woken.watch,
                            woken.trigger_event_id.as_deref(),
                            &summary,
                            &envelopes,
                            now,
                        )
                        .await
                    {
                        report.wake_storms_blocked += 1;
                    }
                }
            }
        }

        // 3. Lease due watches and execute probes concurrently with bounded concurrency + per-probe timeout.
        let due = self.store.list_due_watches(now, 64).await?;
        let mut leased = Vec::new();
        for w in due {
            if let Ok(lw) = self
                .store
                .begin_watch_evaluation(&w.watch_id, false, Some(now))
                .await
            {
                leased.push(lw);
            }
        }

        let concurrency = self.config.effective_concurrency();
        let results: Vec<_> = stream::iter(
            leased
                .into_iter()
                .map(|lw| async move { self.evaluate_leased_watch(lw, now).await }),
        )
        .buffer_unordered(concurrency)
        .collect()
        .await;

        for (res, envelopes, summary) in results.into_iter().flatten() {
            report.evaluated_watches += 1;
            if res.emit_trigger {
                report.triggers_emitted += 1;
                if self
                    .dispatch_trigger(
                        &res.watch,
                        res.trigger_event_id.as_deref(),
                        &summary,
                        &envelopes,
                        now,
                    )
                    .await
                {
                    report.wake_storms_blocked += 1;
                }
            }
            if res.alert_operator_failures {
                let _ = self
                    .notifier
                    .enqueue(
                        format!("watch_fail:{}", res.watch.watch_id),
                        NotificationCategory::Problem,
                        NotificationUrgency::Normal,
                        format!("Watch failing repeatedly: {}", res.watch.label),
                        format!(
                            "{} consecutive errors: {}",
                            res.watch.consecutive_failures, res.watch.last_error
                        ),
                        "/desk",
                        res.trigger_event_id.clone(),
                    )
                    .await;
            }
        }

        // 4. Flush coalesced notifications (respecting quiet hours & cooldown).
        let flush = self.notifier.flush_due(now).await?;
        report.notifications_submitted = flush.submitted;
        Ok(report)
    }

    /// Reacts to a PostgreSQL `LISTEN qm_events` notification:
    /// - auto-cancels watches linked to a closed task
    /// - enqueues attention notifications for pending drafts / open decisions / thrashing
    /// - cancels held/active notifications when drafts/decisions/tasks resolve!
    pub async fn handle_db_event(&self, notif: &QmEventNotification) {
        let now = self.clock.now();
        match notif.kind.as_str() {
            "task.closed" if !notif.entity_id.is_empty() => {
                let _ = self
                    .store
                    .cancel_watches_for_task(
                        &notif.entity_id,
                        "linked task closed",
                        "watch_engine",
                        Some(now),
                    )
                    .await;
                let _ = self
                    .notifier
                    .cancel_resolved(&format!("task:{}", notif.entity_id))
                    .await;
                let _ = self
                    .notifier
                    .cancel_resolved(&format!("thrash:{}", notif.entity_id))
                    .await;
            }
            "draft.pending_review" if !notif.entity_id.is_empty() => {
                let _ = self
                    .notifier
                    .enqueue(
                        format!("draft:{}", notif.entity_id),
                        NotificationCategory::Approval,
                        NotificationUrgency::Critical,
                        format!("Draft approval needed ({})", notif.entity_id),
                        "Review and approve or reject in Quartermaster Desk".to_string(),
                        "/desk",
                        None,
                    )
                    .await;
            }
            "draft.sent" | "draft.rejected" | "draft.canceled" | "draft.expired"
                if !notif.entity_id.is_empty() =>
            {
                let _ = self
                    .notifier
                    .cancel_resolved(&format!("draft:{}", notif.entity_id))
                    .await;
            }
            "decision.opened" if !notif.entity_id.is_empty() => {
                let _ = self
                    .notifier
                    .enqueue(
                        format!("decision:{}", notif.entity_id),
                        NotificationCategory::NeedsYou,
                        NotificationUrgency::Critical,
                        format!("Decision requested ({})", notif.entity_id),
                        "Operator input needed in Quartermaster Desk".to_string(),
                        "/desk",
                        None,
                    )
                    .await;
            }
            "decision.answered" | "decision.withdrawn" if !notif.entity_id.is_empty() => {
                let _ = self
                    .notifier
                    .cancel_resolved(&format!("decision:{}", notif.entity_id))
                    .await;
            }
            "task.thrashing" if !notif.entity_id.is_empty() => {
                let _ = self
                    .notifier
                    .enqueue(
                        format!("thrash:{}", notif.entity_id),
                        NotificationCategory::Problem,
                        NotificationUrgency::Normal,
                        format!("Task thrashing detected ({})", notif.entity_id),
                        "Worker loop guard triggered".to_string(),
                        "/desk",
                        None,
                    )
                    .await;
            }
            _ => {}
        }
    }

    /// Runs the resident unified `LISTEN qm_events` + min-heap deadline control loop
    /// until `shutdown` signals termination.
    pub async fn run_loop(
        self: Arc<Self>,
        mut control_rx: mpsc::Receiver<WatchControlHint>,
        mut shutdown_rx: watch::Receiver<bool>,
    ) {
        let _lock = match self.store.try_acquire_watch_engine_lock().await {
            Ok(Some(lock)) => Some(lock),
            Ok(None) => {
                eprintln!("watch_engine: another process holds watch_engine advisory lock");
                return;
            }
            Err(e) => {
                eprintln!("watch_engine: failed to acquire advisory lock: {e}");
                return;
            }
        };

        if let Err(e) = self.recover_on_startup().await {
            eprintln!("watch_engine: startup recovery warning: {e}");
        }

        let mut listener: Option<EventListener> = self.store.listen_events().await.ok();
        let _ = self.run_once().await;

        loop {
            if *shutdown_rx.borrow() {
                break;
            }

            let now = self.clock.now();
            let deadlines = self
                .store
                .upcoming_reconcile_deadlines(self.config.idle_grace)
                .await
                .unwrap_or_default();
            let (wait_dur, _next_deadline) =
                compute_next_wakeup(&deadlines, now, self.config.fallback_poll_interval);
            let sleep_fut = tokio::time::sleep(wait_dur);
            tokio::pin!(sleep_fut);

            tokio::select! {
                _ = shutdown_rx.changed() => {
                    if *shutdown_rx.borrow() {
                        break;
                    }
                }
                hint = control_rx.recv() => {
                    match hint {
                        Some(WatchControlHint::WakeNow) => {
                            let _ = self.run_once().await;
                        }
                        Some(WatchControlHint::ForceCheck { watch_id, reply }) => {
                            let res = self.force_check_watch(&watch_id).await;
                            let _ = reply.send(res);
                        }
                        None => break,
                    }
                }
                notif = recv_listener(&mut listener) => {
                    match notif {
                        Some(ev) => {
                            self.handle_db_event(&ev).await;
                            // Coalesce burst notifications for 150ms before running one pass.
                            tokio::time::sleep(self.config.debounce).await;
                            if let Some(ref mut l) = listener {
                                while let Some(more) = l.try_recv() {
                                    self.handle_db_event(&more).await;
                                }
                            }
                            let _ = self.run_once().await;
                        }
                        None => {
                            // Reconnect listener on drop.
                            listener = self.store.listen_events().await.ok();
                            tokio::time::sleep(Duration::from_secs(1)).await;
                        }
                    }
                }
                _ = &mut sleep_fut => {
                    let _ = self.run_once().await;
                }
            }
        }

        if let Some(lock) = _lock {
            lock.release().await;
        }
    }

    async fn evaluate_leased_watch(
        &self,
        watch: WatchRecord,
        now: SystemTime,
    ) -> Result<
        (
            CompleteWatchEvalResult,
            Vec<ExternalIngressEnvelope>,
            String,
        ),
        String,
    > {
        let start = Instant::now();
        let probe_timeout = self.config.effective_probe_timeout();

        let probe_res = match self.probes.get(watch.probe_kind) {
            Some(probe) => {
                match tokio::time::timeout(probe_timeout, probe.probe(&watch, now)).await {
                    Ok(r) => r,
                    Err(_) => ProbeResult::Error {
                        message: format!(
                            "{} probe timed out after {}s",
                            watch.probe_kind,
                            probe_timeout.as_secs()
                        ),
                    },
                }
            }
            None => ProbeResult::Error {
                message: format!("no probe registered for kind {}", watch.probe_kind),
            },
        };

        let duration_ms = start.elapsed().as_millis().min(i32::MAX as u128) as i32;

        let (cmd, evidence_json, envelopes, summary, passed) = match probe_res {
            ProbeResult::NotMet {
                next_cursor,
                summary,
                evidence_json,
                next_check_override_secs,
            } => {
                let next_override = next_check_override_secs
                    .filter(|&s| s > 0)
                    .map(|s| now + Duration::from_secs(s as u64));
                (
                    WatchCommand::ConditionNotMet {
                        eval_fencing: watch.eval_fencing,
                        next_cursor,
                        next_check_override: next_override,
                    },
                    evidence_json,
                    Vec::new(),
                    summary,
                    true,
                )
            }
            ProbeResult::Triggered {
                next_cursor,
                summary,
                evidence_json,
                ingress_envelopes,
                next_check_override_secs,
            } => {
                let next_override = next_check_override_secs
                    .filter(|&s| s > 0)
                    .map(|s| now + Duration::from_secs(s as u64));
                let snooze_payload = json!({
                    "summary": summary,
                    "envelopes": ingress_envelopes,
                });
                (
                    WatchCommand::ConditionMet {
                        eval_fencing: watch.eval_fencing,
                        next_cursor,
                        snooze_payload: Some(snooze_payload),
                        next_check_override: next_override,
                    },
                    evidence_json,
                    ingress_envelopes,
                    summary,
                    true,
                )
            }
            ProbeResult::Error { message } => {
                let safe = redact_secrets(&message);
                (
                    WatchCommand::ProbeError {
                        eval_fencing: watch.eval_fencing,
                        error: safe.clone(),
                    },
                    json!({ "error": safe }),
                    Vec::new(),
                    safe,
                    false,
                )
            }
        };

        let receipt = WatchProbeReceiptInput {
            watch_id: watch.watch_id.clone(),
            probe_kind: watch.probe_kind,
            target_summary: watch.label.clone(),
            passed,
            output_snippet: redact_secrets(&summary),
            raw_evidence: evidence_json.clone(),
            duration_ms: i64::from(duration_ms),
            actor: "watch_engine".into(),
        };

        let eval_res = self
            .store
            .complete_watch_evaluation(&CompleteWatchEvalInput {
                watch_id: watch.watch_id.clone(),
                eval_fencing: watch.eval_fencing,
                command: cmd,
                evidence_json,
                receipt: Some(receipt),
                duration_ms,
                actor: "watch_engine".into(),
                now: Some(now),
            })
            .await
            .map_err(|e| e.to_string())?;

        Ok((eval_res, envelopes, summary))
    }

    /// Dispatches trigger side effects for a watch, enforcing Invariant I4
    /// (causal wake-storm breaker) and untrusted ingress wrapping.
    /// Returns `true` if the wake-storm circuit breaker tripped.
    async fn dispatch_trigger(
        &self,
        watch: &WatchRecord,
        trigger_event_id: Option<&str>,
        summary: &str,
        envelopes: &[ExternalIngressEnvelope],
        now: SystemTime,
    ) -> bool {
        let dedupe_key = format!("watch:{}", watch.watch_id);
        let root_corr = if watch.root_correlation_id.trim().is_empty() {
            watch.watch_id.clone()
        } else {
            watch.root_correlation_id.trim().to_string()
        };

        match watch.on_trigger {
            WatchOnTrigger::NotifyOnly => {
                let _ = self
                    .notifier
                    .enqueue(
                        dedupe_key,
                        NotificationCategory::Watch,
                        NotificationUrgency::Normal,
                        format!("Watch triggered: {}", watch.label),
                        summary.to_string(),
                        "/desk",
                        trigger_event_id.map(ToString::to_string),
                    )
                    .await;
                false
            }
            WatchOnTrigger::WakeAssistant => {
                // Invariant I4: check persisted causal depth and per-root wake rate (fail closed on DB errors).
                let parent_depth = watch.causal_depth;
                let recent_wakes = match self
                    .store
                    .count_recent_wakes_for_root(&root_corr, now)
                    .await
                {
                    Ok(count) => count,
                    Err(e) => {
                        let reason = format!(
                            "wake-storm rate lookup failed (failing closed): {}",
                            redact_secrets(&e.to_string())
                        );
                        eprintln!(
                            "watch_engine: blocking automated wake for {} (root={}): {}",
                            watch.watch_id, root_corr, reason
                        );
                        if let Err(err) = self
                            .store
                            .record_wake_storm_trip(
                                &watch.watch_id,
                                &root_corr,
                                &reason,
                                "watch_engine",
                                Some(now),
                            )
                            .await
                        {
                            eprintln!(
                                "watch_engine: failed to record wake-storm trip for {}: {err}",
                                watch.watch_id
                            );
                        }
                        let _ = self
                            .notifier
                            .enqueue(
                                format!("wake_storm:{}", watch.watch_id),
                                NotificationCategory::Problem,
                                NotificationUrgency::Critical,
                                format!("Wake-storm halted: {}", watch.label),
                                reason,
                                "/desk",
                                trigger_event_id.map(ToString::to_string),
                            )
                            .await;
                        return true;
                    }
                };

                match evaluate_wake_storm(parent_depth, recent_wakes) {
                    WakeStormDecision::Tripped { reason, .. } => {
                        if let Err(err) = self
                            .store
                            .record_wake_storm_trip(
                                &watch.watch_id,
                                &root_corr,
                                &reason,
                                "watch_engine",
                                Some(now),
                            )
                            .await
                        {
                            eprintln!(
                                "watch_engine: failed to record wake-storm trip for {}: {err}",
                                watch.watch_id
                            );
                        }
                        let _ = self
                            .notifier
                            .enqueue(
                                format!("wake_storm:{}", watch.watch_id),
                                NotificationCategory::Problem,
                                NotificationUrgency::Critical,
                                format!("Wake-storm halted: {}", watch.label),
                                reason,
                                "/desk",
                                trigger_event_id.map(ToString::to_string),
                            )
                            .await;
                        true
                    }
                    WakeStormDecision::Allow { next_depth } => {
                        let ev_id =
                            trigger_event_id
                                .map(ToString::to_string)
                                .unwrap_or_else(|| {
                                    format!("{}-{}", watch.watch_id, watch.trigger_count)
                                });
                        let input_id = format!("wake-{ev_id}");
                        let framed_ingress = format_ingress_envelopes(envelopes);
                        let wake_text = format!(
                            "Watch {} ({}, kind={}) triggered: {}\n\n{}",
                            watch.watch_id, watch.label, watch.probe_kind, summary, framed_ingress
                        );
                        let _ = self
                            .coordinator
                            .admit_message(AdmitMessageRequest {
                                input_id,
                                client_id: "watch_engine".into(),
                                source: InputSource::Automated,
                                mode: InputMode::Queue, // never steers into a live human turn
                                text: wake_text,
                                reply_to: None,
                                attachment_ids: Vec::new(),
                                causation_event_id: trigger_event_id.map(ToString::to_string),
                                root_correlation_id: root_corr,
                                causal_depth: next_depth,
                            })
                            .await;
                        let _ = self
                            .notifier
                            .enqueue(
                                dedupe_key,
                                NotificationCategory::Watch,
                                NotificationUrgency::Normal,
                                format!("Watch triggered: {}", watch.label),
                                summary.to_string(),
                                "/desk",
                                trigger_event_id.map(ToString::to_string),
                            )
                            .await;
                        false
                    }
                }
            }
            WatchOnTrigger::WakeWorker => {
                // `wake_worker` is rejected at arm time; if a legacy row is ever encountered,
                // report it explicitly as an unsupported configuration rather than silently acting as a no-op.
                eprintln!(
                    "watch_engine: watch {} triggered with unsupported on_trigger=wake_worker",
                    watch.watch_id
                );
                let _ = self
                    .notifier
                    .enqueue(
                        dedupe_key,
                        NotificationCategory::Problem,
                        NotificationUrgency::Normal,
                        format!("Unsupported wake_worker watch: {}", watch.label),
                        format!(
                            "Watch {} uses unimplemented on_trigger=wake_worker: {}",
                            watch.watch_id, summary
                        ),
                        "/desk",
                        trigger_event_id.map(ToString::to_string),
                    )
                    .await;
                false
            }
            WatchOnTrigger::DispatchRoutine => {
                // Unify cron routines with Quartermaster's schedule active-task dedupe!
                if watch.probe_kind == WatchProbeKind::CronRoutine {
                    if let Some(sched_name) = watch
                        .probe_spec_json
                        .get("schedule_name")
                        .and_then(Value::as_str)
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                    {
                        let title = watch
                            .probe_spec_json
                            .get("title")
                            .and_then(Value::as_str)
                            .unwrap_or(&watch.label)
                            .to_string();
                        let desc = watch
                            .probe_spec_json
                            .get("prompt")
                            .and_then(Value::as_str)
                            .unwrap_or(summary)
                            .to_string();
                        let repo = watch
                            .probe_spec_json
                            .get("repo")
                            .and_then(Value::as_str)
                            .map(ToString::to_string);
                        let _ = self
                            .store
                            .create_schedule_task_if_none_active(
                                sched_name,
                                &CreateTaskInput {
                                    title,
                                    description: desc,
                                    repo,
                                    labels: vec![format!("schedule:{sched_name}")],
                                    actor: format!("routine:{}", watch.watch_id),
                                    ..Default::default()
                                },
                                Some(now),
                            )
                            .await;
                    }
                }
                let _ = self
                    .notifier
                    .enqueue(
                        dedupe_key,
                        NotificationCategory::Watch,
                        NotificationUrgency::Normal,
                        format!("Routine due: {}", watch.label),
                        summary.to_string(),
                        "/desk",
                        trigger_event_id.map(ToString::to_string),
                    )
                    .await;
                false
            }
        }
    }
}

async fn recv_listener(listener: &mut Option<EventListener>) -> Option<QmEventNotification> {
    match listener {
        Some(l) => l.recv().await,
        None => std::future::pending().await,
    }
}
