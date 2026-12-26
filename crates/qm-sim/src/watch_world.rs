//! Deterministic Simulation Testing (DST) world for Sprint 3:
//! - Watch & Routine FSM (TTL self-expiry, `max_triggers`, wake windows, backoff, fencing)
//! - Causal wake-storm circuit breaker (Invariant I4: `MAX_CAUSAL_DEPTH = 4`, `MAX_WAKES_PER_ROOT = 5 / 10m`)
//! - Coalesced notification episodes & quiet-hours fidelity (Invariant I6: zero fires during quiet hours,
//!   episodes resolved during quiet hours never fire at quiet-hours end, max 3 safe retries, `Unknown` never blindly retried).

use std::collections::{BTreeMap, BTreeSet};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_core::{
    arm_watch, coalesce_notification_batch, detect_notification, evaluate_wake_storm,
    format_system_time_rfc3339, transition_notification, transition_watch, ArmWatchCommand, Clock,
    DetectNotificationCommand, IdSource, NotificationAggregate, NotificationCategory,
    NotificationCommand, NotificationEpisode, NotificationState, NotificationUrgency,
    QuietHoursConfig, WakeStormDecision, WakeWindow, WatchAggregate, WatchCommand, WatchOnTrigger,
    WatchProbeKind, WatchState, MAX_CAUSAL_DEPTH, MAX_COALESCED_NOTIFY_ITEMS, MAX_NOTIFY_RETRIES,
    MAX_WAKES_PER_ROOT, WAKE_STORM_WINDOW_SECS,
};
use serde_json::json;

use crate::clock::SimClock;
use crate::ids::SimIdSource;

/// Actions fuzzed by `dst_watches_notifications.rs`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SimWatchAction {
    /// Arm a watch with optional TTL, `max_triggers`, and wake window.
    ArmWatch {
        interval_secs: i32,
        ttl_secs: Option<u64>,
        max_triggers: Option<i32>,
        use_wake_window: bool,
        root_idx: u8,
        causal_depth: i32,
    },
    /// Poll a due watch with outcome: 0=NotMet, 1=ConditionMet, 2=ProbeError.
    PollWatch {
        watch_idx: usize,
        outcome_idx: u8,
    },
    /// Attempt an out-of-order stale fencing completion on an evaluating watch.
    StaleFencingAttempt {
        watch_idx: usize,
    },
    /// Trigger recursive wake-storm amplification from a watch root.
    RecursiveWakeStorm {
        root_idx: u8,
        hops: u8,
    },
    /// Wake snoozed watches whose wake window opened.
    WakeDueSnoozed {
        linked_task_closed: bool,
    },
    /// Expire watches whose TTL elapsed.
    ExpireDueWatches,
    /// Pause, resume, or cancel a watch.
    PauseWatch {
        watch_idx: usize,
    },
    ResumeWatch {
        watch_idx: usize,
    },
    CancelWatch {
        watch_idx: usize,
    },
    /// Detect a new notification episode (possibly superseding an existing dedupe key).
    DetectNotification {
        dedupe_idx: u8,
        urgency_idx: u8,
        category_idx: u8,
    },
    /// Resolve/cancel an underlying event (e.g., draft approved or decision answered during quiet hours).
    ResolveNotificationEvent {
        dedupe_idx: u8,
    },
    /// Attempt to flush/deliver due notifications with transport fault: 0=Submitted, 1=Failed, 2=Unknown.
    FlushNotifications {
        transport_outcome: u8,
    },
    /// Attempt illegal blind retry of an `Unknown` or quiet-hours notification.
    AttemptIllegalNotificationDispatch {
        ep_idx: usize,
    },
    /// Advance virtual clock by `secs`.
    AdvanceClock {
        secs: u64,
    },
}

/// Recorded automated wake emitted by the watch engine.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimAutomatedWake {
    pub root_correlation_id: String,
    pub watch_id: String,
    pub causal_depth: i32,
    pub emitted_at_secs: u64,
}

/// Recorded notification batch actually delivered to desktop/Web Push.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimDeliveredNotification {
    pub delivered_at_secs: u64,
    pub episode_ids: Vec<String>,
    pub dedupe_keys: Vec<String>,
}

/// Pure deterministic simulation world for Sprint 3 watches & notifications.
pub struct SimWatchWorld {
    pub clock: SimClock,
    pub ids: SimIdSource,
    pub quiet_hours: Option<QuietHoursConfig>,
    pub cooldown_secs: u64,
    pub last_notify_dispatch_at: Option<SystemTime>,
    pub watches: Vec<WatchAggregate>,
    pub watch_causal_depths: BTreeMap<String, i32>,
    pub emitted_wakes: Vec<SimAutomatedWake>,
    pub wake_storm_trips: usize,
    pub operator_storm_alerts: usize,
    pub notifications: Vec<NotificationAggregate>,
    pub delivered_notifications: Vec<SimDeliveredNotification>,
    /// Episode IDs explicitly canceled/resolved before delivery (must NEVER appear in `delivered_notifications`).
    pub resolved_episode_ids: BTreeSet<String>,
    /// Total wake triggers recorded per watch_id (to double-check against `max_triggers`).
    pub trigger_events_per_watch: BTreeMap<String, i32>,
}

impl SimWatchWorld {
    pub fn new(seed: u64, quiet_hours: Option<QuietHoursConfig>) -> Self {
        Self {
            clock: SimClock::at(UNIX_EPOCH + Duration::from_secs(1_766_700_000), seed),
            ids: SimIdSource::new(seed),
            quiet_hours,
            cooldown_secs: 60,
            last_notify_dispatch_at: None,
            watches: Vec::new(),
            watch_causal_depths: BTreeMap::new(),
            emitted_wakes: Vec::new(),
            wake_storm_trips: 0,
            operator_storm_alerts: 0,
            notifications: Vec::new(),
            delivered_notifications: Vec::new(),
            resolved_episode_ids: BTreeSet::new(),
            trigger_events_per_watch: BTreeMap::new(),
        }
    }

    fn now_secs(&self) -> u64 {
        self.clock
            .now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs()
    }

    /// Executes one simulation step and verifies ALL invariants (I4, I6, watch FSM bounds) immediately.
    pub fn step(&mut self, action: SimWatchAction) -> Result<(), String> {
        let now = self.clock.now();
        match action {
            SimWatchAction::ArmWatch {
                interval_secs,
                ttl_secs,
                max_triggers,
                use_wake_window,
                root_idx,
                causal_depth,
            } => {
                if self.watches.len() < 16 {
                    let wid = self
                        .ids
                        .next_protocol_id("wtc")
                        .map_err(|e| e.to_string())?;
                    let interval = interval_secs.clamp(30, 600);
                    let expires_at = ttl_secs.map(|s| now + Duration::from_secs(s.max(30)));
                    let wake_window = if use_wake_window {
                        Some(WakeWindow::new("UTC", "08:00", "22:00").map_err(|e| e.to_string())?)
                    } else {
                        None
                    };
                    let root = format!("root-{}", root_idx % 4);
                    let depth = causal_depth.clamp(0, 6);
                    if let Ok(tr) = arm_watch(
                        ArmWatchCommand {
                            watch_id: wid.clone(),
                            label: format!("sim-watch-{wid}"),
                            probe_kind: WatchProbeKind::GhPr,
                            probe_spec_json: json!({ "repo": "o/r", "pr": 1 }),
                            on_trigger: WatchOnTrigger::WakeAssistant,
                            interval_secs: interval,
                            max_triggers: max_triggers.map(|m| m.clamp(1, 3)),
                            wake_window,
                            initial_cursor: None,
                            task_id: None,
                            source_turn_id: None,
                            root_correlation_id: root,
                            causal_depth: depth,
                            next_check_at: Some(now),
                            expires_at,
                        },
                        now,
                    ) {
                        self.watch_causal_depths.insert(wid, depth);
                        self.watches.push(tr.watch);
                    }
                }
            }
            SimWatchAction::PollWatch {
                watch_idx,
                outcome_idx,
            } => {
                if !self.watches.is_empty() {
                    let idx = watch_idx % self.watches.len();
                    // Check TTL first (like WatchEngine::run_once does).
                    if self.watches[idx].expires_at.is_some_and(|exp| now >= exp)
                        && !self.watches[idx].state.is_terminal()
                    {
                        if let Ok(tr) =
                            transition_watch(&self.watches[idx], WatchCommand::TtlElapsed, now)
                        {
                            self.watches[idx] = tr.watch;
                        }
                    } else if let Ok(leased) =
                        transition_watch(&self.watches[idx], WatchCommand::PollDue, now)
                    {
                        let eval_fencing = leased.watch.eval_fencing;
                        let cmd = match outcome_idx % 3 {
                            0 => WatchCommand::ConditionNotMet {
                                eval_fencing,
                                next_cursor: json!({ "poll": eval_fencing }),
                                next_check_override: None,
                            },
                            1 => WatchCommand::ConditionMet {
                                eval_fencing,
                                next_cursor: json!({ "match": eval_fencing }),
                                snooze_payload: Some(json!({ "summary": "matched" })),
                                next_check_override: None,
                            },
                            _ => WatchCommand::ProbeError {
                                eval_fencing,
                                error: "simulated 503".into(),
                            },
                        };
                        let done = transition_watch(&leased.watch, cmd, now)
                            .map_err(|e| format!("fenced eval failed: {e}"))?;
                        let watch_id = done.watch.watch_id.clone();
                        let root_corr = done.watch.root_correlation_id.clone();
                        let emit = done.emit_trigger;
                        self.watches[idx] = done.watch;
                        if emit {
                            self.record_watch_trigger(&watch_id, &root_corr, now)?;
                        }
                    }
                }
            }
            SimWatchAction::StaleFencingAttempt { watch_idx } => {
                if !self.watches.is_empty() {
                    let idx = watch_idx % self.watches.len();
                    if let Ok(leased) =
                        transition_watch(&self.watches[idx], WatchCommand::PollDue, now)
                    {
                        let stale_fencing = leased.watch.eval_fencing + 7;
                        let res = transition_watch(
                            &leased.watch,
                            WatchCommand::ConditionMet {
                                eval_fencing: stale_fencing,
                                next_cursor: json!({}),
                                snooze_payload: None,
                                next_check_override: None,
                            },
                            now,
                        );
                        if res.is_ok() {
                            return Err("stale eval_fencing unexpectedly succeeded".into());
                        }
                    }
                }
            }
            SimWatchAction::RecursiveWakeStorm { root_idx, hops } => {
                let root = format!("storm-{}", root_idx % 3);
                let total_hops = (hops % 10).max(1);
                let mut current_depth = 0i32;
                for h in 0..total_hops {
                    let recent = self.count_recent_wakes(&root, self.now_secs());
                    match evaluate_wake_storm(current_depth, recent) {
                        WakeStormDecision::Allow { next_depth } => {
                            self.emitted_wakes.push(SimAutomatedWake {
                                root_correlation_id: root.clone(),
                                watch_id: format!("wtc-storm{h:06x}"),
                                causal_depth: next_depth,
                                emitted_at_secs: self.now_secs(),
                            });
                            current_depth = next_depth;
                        }
                        WakeStormDecision::Tripped { .. } => {
                            self.wake_storm_trips += 1;
                            self.operator_storm_alerts += 1;
                            break;
                        }
                    }
                }
            }
            SimWatchAction::WakeDueSnoozed { linked_task_closed } => {
                for idx in 0..self.watches.len() {
                    if self.watches[idx].state == WatchState::Snoozed
                        && self.watches[idx]
                            .snoozed_until
                            .is_some_and(|until| now >= until)
                    {
                        if let Ok(tr) = transition_watch(
                            &self.watches[idx],
                            WatchCommand::WakeWindowOpened {
                                linked_task_closed,
                                next_check_override: None,
                            },
                            now,
                        ) {
                            let wid = tr.watch.watch_id.clone();
                            let root = tr.watch.root_correlation_id.clone();
                            let emit = tr.emit_trigger;
                            self.watches[idx] = tr.watch;
                            if emit {
                                self.record_watch_trigger(&wid, &root, now)?;
                            }
                        }
                    }
                }
            }
            SimWatchAction::ExpireDueWatches => {
                for idx in 0..self.watches.len() {
                    if !self.watches[idx].state.is_terminal()
                        && self.watches[idx].expires_at.is_some_and(|exp| now >= exp)
                    {
                        if let Ok(tr) =
                            transition_watch(&self.watches[idx], WatchCommand::TtlElapsed, now)
                        {
                            self.watches[idx] = tr.watch;
                        }
                    }
                }
            }
            SimWatchAction::PauseWatch { watch_idx } => {
                if !self.watches.is_empty() {
                    let idx = watch_idx % self.watches.len();
                    if let Ok(tr) = transition_watch(&self.watches[idx], WatchCommand::Pause, now) {
                        self.watches[idx] = tr.watch;
                    }
                }
            }
            SimWatchAction::ResumeWatch { watch_idx } => {
                if !self.watches.is_empty() {
                    let idx = watch_idx % self.watches.len();
                    if let Ok(tr) = transition_watch(
                        &self.watches[idx],
                        WatchCommand::Resume {
                            next_check_at: Some(now),
                        },
                        now,
                    ) {
                        self.watches[idx] = tr.watch;
                    }
                }
            }
            SimWatchAction::CancelWatch { watch_idx } => {
                if !self.watches.is_empty() {
                    let idx = watch_idx % self.watches.len();
                    if let Ok(tr) = transition_watch(
                        &self.watches[idx],
                        WatchCommand::Cancel {
                            reason: "sim cancel".into(),
                        },
                        now,
                    ) {
                        self.watches[idx] = tr.watch;
                    }
                }
            }
            SimWatchAction::DetectNotification {
                dedupe_idx,
                urgency_idx,
                category_idx,
            } => {
                let dedupe_key = format!("ev:{}", dedupe_idx % 6);
                let urgency = match urgency_idx % 3 {
                    0 => NotificationUrgency::Low,
                    1 => NotificationUrgency::Normal,
                    _ => NotificationUrgency::Critical,
                };
                let category = match category_idx % 5 {
                    0 => NotificationCategory::Approval,
                    1 => NotificationCategory::NeedsYou,
                    2 => NotificationCategory::Problem,
                    3 => NotificationCategory::Watch,
                    _ => NotificationCategory::Done,
                };
                self.enqueue_notification_sim(dedupe_key, category, urgency, now)?;
            }
            SimWatchAction::ResolveNotificationEvent { dedupe_idx } => {
                let key = format!("ev:{}", dedupe_idx % 6);
                for ep in &mut self.notifications {
                    if ep.dedupe_key == key
                        && matches!(
                            ep.state,
                            NotificationState::Detected
                                | NotificationState::HeldQuiet
                                | NotificationState::Failed
                        )
                    {
                        let tr = transition_notification(ep, NotificationCommand::Cancel, now)
                            .map_err(|e| e.to_string())?;
                        self.resolved_episode_ids
                            .insert(tr.episode.episode_id.clone());
                        *ep = tr.episode;
                    }
                }
            }
            SimWatchAction::FlushNotifications { transport_outcome } => {
                self.flush_notifications_sim(transport_outcome, now)?;
            }
            SimWatchAction::AttemptIllegalNotificationDispatch { ep_idx } => {
                if !self.notifications.is_empty() {
                    let idx = ep_idx % self.notifications.len();
                    let ep = &self.notifications[idx];
                    // If quiet hours are active, or ep is Unknown/Canceled/Superseded/Submitted,
                    // BeginAttempt MUST be refused by FSM!
                    let must_reject = ep.state == NotificationState::Unknown
                        || ep.state == NotificationState::Canceled
                        || ep.state == NotificationState::Superseded
                        || ep.state == NotificationState::Submitted
                        || ep.state == NotificationState::HeldQuiet
                        || ep.attempts >= MAX_NOTIFY_RETRIES
                        || self.quiet_hours.as_ref().is_some_and(|qh| qh.contains(now));
                    if must_reject
                        && transition_notification(
                            ep,
                            NotificationCommand::BeginAttempt {
                                quiet_hours: self.quiet_hours.clone(),
                            },
                            now,
                        )
                        .is_ok()
                    {
                        return Err(format!(
                            "FSM illegally allowed BeginAttempt on episode {} (state={}, attempts={})",
                            ep.episode_id, ep.state, ep.attempts
                        ));
                    }
                }
            }
            SimWatchAction::AdvanceClock { secs } => {
                self.clock
                    .advance(Duration::from_secs(secs.clamp(1, 43_200)));
            }
        }

        self.assert_invariants()
    }

    fn record_watch_trigger(
        &mut self,
        watch_id: &str,
        root_corr: &str,
        now: SystemTime,
    ) -> Result<(), String> {
        *self
            .trigger_events_per_watch
            .entry(watch_id.to_string())
            .or_insert(0) += 1;

        let parent_depth = *self.watch_causal_depths.get(watch_id).unwrap_or(&0);
        let recent = self.count_recent_wakes(root_corr, self.now_secs());
        match evaluate_wake_storm(parent_depth, recent) {
            WakeStormDecision::Allow { next_depth } => {
                self.emitted_wakes.push(SimAutomatedWake {
                    root_correlation_id: root_corr.to_string(),
                    watch_id: watch_id.to_string(),
                    causal_depth: next_depth,
                    emitted_at_secs: self.now_secs(),
                });
                self.enqueue_notification_sim(
                    format!("watch:{watch_id}"),
                    NotificationCategory::Watch,
                    NotificationUrgency::Normal,
                    now,
                )?;
            }
            WakeStormDecision::Tripped { .. } => {
                self.wake_storm_trips += 1;
                self.operator_storm_alerts += 1;
            }
        }
        Ok(())
    }

    fn enqueue_notification_sim(
        &mut self,
        dedupe_key: String,
        category: NotificationCategory,
        urgency: NotificationUrgency,
        now: SystemTime,
    ) -> Result<(), String> {
        // Supersede any existing active episode with the same dedupe_key.
        for ep in &mut self.notifications {
            if ep.dedupe_key == dedupe_key && ep.state.is_active_dedupe() {
                if ep.state == NotificationState::Attempting {
                    return Ok(());
                }
                let tr = transition_notification(ep, NotificationCommand::Supersede, now)
                    .map_err(|e| e.to_string())?;
                *ep = tr.episode;
            }
        }
        let ep_id = self
            .ids
            .next_protocol_id("ntf")
            .map_err(|e| e.to_string())?;
        let tr = detect_notification(
            DetectNotificationCommand {
                episode_id: ep_id,
                dedupe_key,
                category,
                urgency,
                title: "Sim alert".into(),
                body: "details".into(),
                click_path: "/desk".into(),
                source_event_id: None,
                quiet_hours: self.quiet_hours.clone(),
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        self.notifications.push(tr.episode);
        Ok(())
    }

    fn flush_notifications_sim(
        &mut self,
        transport_outcome: u8,
        now: SystemTime,
    ) -> Result<(), String> {
        // Invariant I6: never fire during quiet hours.
        if self.quiet_hours.as_ref().is_some_and(|qh| qh.contains(now)) {
            return Ok(());
        }

        // Release due `held_quiet` episodes (canceled ones stay canceled and are NOT released!).
        for ep in &mut self.notifications {
            if ep.state == NotificationState::HeldQuiet && ep.next_retry_at.is_none_or(|t| t <= now)
            {
                let tr = transition_notification(ep, NotificationCommand::ReleaseQuietHours, now)
                    .map_err(|e| e.to_string())?;
                *ep = tr.episode;
            }
        }

        let due_indices: Vec<usize> = self
            .notifications
            .iter()
            .enumerate()
            .filter(|(_, ep)| {
                matches!(
                    ep.state,
                    NotificationState::Detected | NotificationState::Failed
                ) && ep.attempts < MAX_NOTIFY_RETRIES
                    && ep.next_retry_at.is_none_or(|t| t <= now)
            })
            .map(|(i, _)| i)
            .collect();

        if due_indices.is_empty() {
            return Ok(());
        }

        let has_critical = due_indices
            .iter()
            .any(|&i| self.notifications[i].urgency == NotificationUrgency::Critical);
        if !has_critical {
            if let Some(prev) = self.last_notify_dispatch_at {
                if now.duration_since(prev).unwrap_or_default()
                    < Duration::from_secs(self.cooldown_secs)
                {
                    return Ok(());
                }
            }
        }

        let mut attempting_eps = Vec::new();
        for &idx in &due_indices {
            let tr = transition_notification(
                &self.notifications[idx],
                NotificationCommand::BeginAttempt {
                    quiet_hours: self.quiet_hours.clone(),
                },
                now,
            )
            .map_err(|e| e.to_string())?;
            self.notifications[idx] = tr.episode;
            attempting_eps.push(to_episode_view(&self.notifications[idx]));
        }

        let batch = coalesce_notification_batch(&attempting_eps, MAX_COALESCED_NOTIFY_ITEMS)
            .ok_or_else(|| "empty coalesced batch".to_string())?;

        match transport_outcome % 3 {
            0 => {
                // Submitted!
                self.last_notify_dispatch_at = Some(now);
                self.delivered_notifications.push(SimDeliveredNotification {
                    delivered_at_secs: self.now_secs(),
                    episode_ids: batch.episode_ids,
                    dedupe_keys: due_indices
                        .iter()
                        .map(|&i| self.notifications[i].dedupe_key.clone())
                        .collect(),
                });
                for &idx in &due_indices {
                    let tr = transition_notification(
                        &self.notifications[idx],
                        NotificationCommand::MarkSubmitted,
                        now,
                    )
                    .map_err(|e| e.to_string())?;
                    self.notifications[idx] = tr.episode;
                }
            }
            1 => {
                for &idx in &due_indices {
                    let tr = transition_notification(
                        &self.notifications[idx],
                        NotificationCommand::MarkFailed {
                            retry_delay_secs: 30,
                        },
                        now,
                    )
                    .map_err(|e| e.to_string())?;
                    self.notifications[idx] = tr.episode;
                }
            }
            _ => {
                for &idx in &due_indices {
                    let tr = transition_notification(
                        &self.notifications[idx],
                        NotificationCommand::MarkUnknown,
                        now,
                    )
                    .map_err(|e| e.to_string())?;
                    self.notifications[idx] = tr.episode;
                }
            }
        }
        Ok(())
    }

    fn count_recent_wakes(&self, root: &str, now_secs: u64) -> usize {
        let cutoff = now_secs.saturating_sub(WAKE_STORM_WINDOW_SECS);
        self.emitted_wakes
            .iter()
            .filter(|w| w.root_correlation_id == root && w.emitted_at_secs >= cutoff)
            .count()
    }

    /// Asserts ALL global Sprint 3 invariants after every single step:
    /// - I4: Causal depth never exceeds `MAX_CAUSAL_DEPTH` (4) and per-root wakes never exceed `MAX_WAKES_PER_ROOT` (5) per 10m window.
    /// - I6: Zero notifications fire during quiet hours, and episodes resolved/canceled during quiet hours never fire at quiet-hours end.
    /// - Watch `max_triggers` is never exceeded and matches recorded triggers.
    /// - Notification retry cap (`attempts <= 3`) and active-dedupe uniqueness hold.
    pub fn assert_invariants(&self) -> Result<(), String> {
        // I4(a): No automated wake ever exceeds MAX_CAUSAL_DEPTH.
        for w in &self.emitted_wakes {
            if w.causal_depth > MAX_CAUSAL_DEPTH {
                return Err(format!(
                    "I4 violated: wake for root {} reached causal_depth {} > {MAX_CAUSAL_DEPTH}",
                    w.root_correlation_id, w.causal_depth
                ));
            }
        }
        // I4(b): Sliding 10m window per root_correlation_id never exceeds MAX_WAKES_PER_ROOT.
        let mut by_root: BTreeMap<&str, Vec<u64>> = BTreeMap::new();
        for w in &self.emitted_wakes {
            by_root
                .entry(w.root_correlation_id.as_str())
                .or_default()
                .push(w.emitted_at_secs);
        }
        for (root, times) in by_root {
            for (i, &t) in times.iter().enumerate() {
                let cutoff = t.saturating_sub(WAKE_STORM_WINDOW_SECS);
                let in_window = times[..=i].iter().filter(|&&x| x >= cutoff).count();
                if in_window > MAX_WAKES_PER_ROOT {
                    return Err(format!(
                        "I4 violated: root {root} had {in_window} wakes within {WAKE_STORM_WINDOW_SECS}s (> {MAX_WAKES_PER_ROOT})"
                    ));
                }
            }
        }

        // Watch max_triggers invariant.
        for w in &self.watches {
            if let Some(max_t) = w.max_triggers {
                if w.trigger_count > max_t {
                    return Err(format!(
                        "watch {} trigger_count {} exceeded max_triggers {max_t}",
                        w.watch_id, w.trigger_count
                    ));
                }
            }
            let recorded = *self.trigger_events_per_watch.get(&w.watch_id).unwrap_or(&0);
            if recorded != w.trigger_count {
                return Err(format!(
                    "watch {} recorded triggers ({recorded}) != trigger_count ({})",
                    w.watch_id, w.trigger_count
                ));
            }
        }

        // I6(a): Zero notifications delivered during quiet hours.
        if let Some(ref qh) = self.quiet_hours {
            for deliv in &self.delivered_notifications {
                let ts = UNIX_EPOCH + Duration::from_secs(deliv.delivered_at_secs);
                if qh.contains(ts) {
                    return Err(format!(
                        "I6 violated: notification delivered at {} during quiet hours ({}..{} {})",
                        format_system_time_rfc3339(ts),
                        qh.start,
                        qh.end,
                        qh.tz
                    ));
                }
            }
        }

        // I6(b): Resolved/canceled episodes NEVER appear in delivered_notifications.
        for deliv in &self.delivered_notifications {
            for eid in &deliv.episode_ids {
                if self.resolved_episode_ids.contains(eid) {
                    return Err(format!(
                        "I6 violated: resolved/canceled episode {eid} fired after resolution"
                    ));
                }
            }
        }

        // Notification retry cap + active dedupe uniqueness.
        let mut active_keys = BTreeSet::new();
        for ep in &self.notifications {
            if ep.attempts > MAX_NOTIFY_RETRIES {
                return Err(format!(
                    "notification {} attempts {} exceeded MAX_NOTIFY_RETRIES ({MAX_NOTIFY_RETRIES})",
                    ep.episode_id, ep.attempts
                ));
            }
            if ep.state.is_active_dedupe() && !active_keys.insert(ep.dedupe_key.clone()) {
                return Err(format!(
                    "duplicate active notification episode for dedupe_key {:?}",
                    ep.dedupe_key
                ));
            }
        }

        Ok(())
    }
}

fn to_episode_view(agg: &NotificationAggregate) -> NotificationEpisode {
    NotificationEpisode {
        episode_id: agg.episode_id.clone(),
        dedupe_key: agg.dedupe_key.clone(),
        category: agg.category,
        urgency: agg.urgency,
        state: agg.state,
        title: agg.title.clone(),
        body: agg.body.clone(),
        click_path: agg.click_path.clone(),
        attempts: agg.attempts,
        next_retry_at: agg.next_retry_at.map(format_system_time_rfc3339),
        source_event_id: agg.source_event_id.clone(),
        created_at: format_system_time_rfc3339(agg.created_at),
        updated_at: format_system_time_rfc3339(agg.created_at),
    }
}
