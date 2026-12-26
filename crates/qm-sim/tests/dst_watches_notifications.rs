//! Deterministic Simulation Testing (DST) for Sprint 3 watches, routines,
//! wake-storm circuit breaker, and coalesced quiet-hours notifications:
//! - 256+ proptest cases verifying Invariant I4 (wake-storm stops recursive trigger
//!   loops at depth 4 and max 5 wakes / 10m) and Invariant I6 (quiet-hours holding
//!   + resolution suppression), bounded retries, and active dedupe uniqueness
//! - Bit-identical seed replay verification
//! - Self-expiring watch test (`expires_at = now + 60s`, `max_triggers = 1`:
//!   atomic single trigger OR clean `Expired`, zero duplicate wakes)

use std::time::Duration;

use proptest::prelude::*;
use qm_core::{
    parse_rfc3339_utc, Clock, NotificationState, QuietHoursConfig, WatchState, MAX_CAUSAL_DEPTH,
};
use qm_sim::{SimWatchAction, SimWatchWorld};

fn arb_watch_action() -> impl Strategy<Value = SimWatchAction> {
    prop_oneof![
        4 => (30i32..300, prop::option::of(60u64..14_400), prop::option::of(1i32..4), any::<bool>(), 0u8..4, 0i32..6)
            .prop_map(|(interval_secs, ttl_secs, max_triggers, use_wake_window, root_idx, causal_depth)| {
                SimWatchAction::ArmWatch {
                    interval_secs,
                    ttl_secs,
                    max_triggers,
                    use_wake_window,
                    root_idx,
                    causal_depth,
                }
            }),
        6 => (0usize..16, 0u8..3).prop_map(|(watch_idx, outcome_idx)| {
            SimWatchAction::PollWatch { watch_idx, outcome_idx }
        }),
        2 => (0usize..16).prop_map(|watch_idx| SimWatchAction::StaleFencingAttempt { watch_idx }),
        3 => (0u8..3, 1u8..9).prop_map(|(root_idx, hops)| SimWatchAction::RecursiveWakeStorm { root_idx, hops }),
        3 => any::<bool>().prop_map(|linked_task_closed| SimWatchAction::WakeDueSnoozed { linked_task_closed }),
        2 => Just(SimWatchAction::ExpireDueWatches),
        1 => (0usize..16).prop_map(|watch_idx| SimWatchAction::PauseWatch { watch_idx }),
        1 => (0usize..16).prop_map(|watch_idx| SimWatchAction::ResumeWatch { watch_idx }),
        1 => (0usize..16).prop_map(|watch_idx| SimWatchAction::CancelWatch { watch_idx }),
        5 => (0u8..6, 0u8..3, 0u8..5).prop_map(|(dedupe_idx, urgency_idx, category_idx)| {
            SimWatchAction::DetectNotification {
                dedupe_idx,
                urgency_idx,
                category_idx,
            }
        }),
        4 => (0u8..6).prop_map(|dedupe_idx| SimWatchAction::ResolveNotificationEvent { dedupe_idx }),
        5 => (0u8..3).prop_map(|transport_outcome| SimWatchAction::FlushNotifications { transport_outcome }),
        3 => (0usize..24).prop_map(|ep_idx| SimWatchAction::AttemptIllegalNotificationDispatch { ep_idx }),
        4 => (15u64..28_800).prop_map(|secs| SimWatchAction::AdvanceClock { secs }),
    ]
}

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 256,
        max_shrink_iters: 2048,
        .. ProptestConfig::default()
    })]

    /// Fuzzes 256+ randomized interleaved sequences with quiet hours (`22:00-08:00`
    /// UTC or `America/Toronto`), asserting invariants I4 and I6 after EVERY step.
    #[test]
    fn proptest_dst_watches_and_notifications_preserve_i4_and_i6(
        seed in any::<u64>(),
        use_toronto_tz in any::<bool>(),
        actions in prop::collection::vec(arb_watch_action(), 1..80),
    ) {
        let tz = if use_toronto_tz { "America/Toronto" } else { "UTC" };
        let qh = QuietHoursConfig::new(tz, "22:00", "08:00").unwrap();
        let mut world = SimWatchWorld::new(seed, Some(qh));
        for (idx, action) in actions.into_iter().enumerate() {
            if let Err(err) = world.step(action.clone()) {
                panic!(
                    "DST watch/notify invariant violation on seed={seed} tz={tz} step={idx} action={action:?}: {err}"
                );
            }
        }
    }
}

/// Verifies bit-identical seed replay, I4 wake-storm termination at depth 4,
/// and I6 quiet-hours holding + resolution suppression.
#[test]
fn dst_watches_notifications_seed_replay_and_i4_i6_proof() {
    let qh = QuietHoursConfig::new("UTC", "22:00", "08:00").unwrap();
    let script = vec![
        // 1. Recursive wake storm of 9 hops MUST stop at causal_depth == 4 and trip breaker.
        SimWatchAction::RecursiveWakeStorm {
            root_idx: 0,
            hops: 9,
        },
        // 2. Detect two notifications during quiet hours (world starts at 22:xx UTC).
        SimWatchAction::DetectNotification {
            dedupe_idx: 1,
            urgency_idx: 2, // Critical
            category_idx: 0,
        },
        SimWatchAction::DetectNotification {
            dedupe_idx: 2,
            urgency_idx: 1, // Normal
            category_idx: 3,
        },
        // Attempting flush during quiet hours must deliver ZERO notifications.
        SimWatchAction::FlushNotifications {
            transport_outcome: 0,
        },
        // Resolve dedupe_idx=1 during quiet hours -> must NEVER fire when quiet hours end!
        SimWatchAction::ResolveNotificationEvent { dedupe_idx: 1 },
        // Advance 11 hours past 08:00 UTC quiet-hours end.
        SimWatchAction::AdvanceClock { secs: 11 * 3600 },
        // Flush -> only dedupe_idx=2 fires; dedupe_idx=1 stays Canceled!
        SimWatchAction::FlushNotifications {
            transport_outcome: 0,
        },
    ];

    let run = |seed: u64| {
        let mut w = SimWatchWorld::new(seed, Some(qh.clone()));
        // Align clock explicitly to 23:00 UTC (inside 22:00-08:00 quiet hours).
        let night = parse_rfc3339_utc("2026-12-26T23:00:00Z").unwrap();
        let cur = w.clock.now();
        if night > cur {
            w.clock.advance(night.duration_since(cur).unwrap());
        }
        for a in &script {
            w.step(a.clone()).expect("script step succeeds");
        }
        (
            w.emitted_wakes,
            w.wake_storm_trips,
            w.delivered_notifications,
            w.notifications
                .into_iter()
                .map(|n| (n.dedupe_key, n.state))
                .collect::<Vec<_>>(),
        )
    };

    let r1 = run(0x5EED_3333_0000_0001);
    let r2 = run(0x5EED_3333_0000_0001);
    assert_eq!(r1, r2, "watch/notify DST replay must be bit-identical");

    // I4: exactly MAX_CAUSAL_DEPTH (4) wakes allowed, then breaker tripped on hop 5.
    assert_eq!(r1.0.len(), MAX_CAUSAL_DEPTH as usize);
    assert_eq!(r1.0.last().unwrap().causal_depth, MAX_CAUSAL_DEPTH);
    assert_eq!(r1.1, 1, "wake-storm breaker must trip at depth 4");

    // I6: exactly 1 notification batch delivered after quiet hours ended, containing ONLY ev:2.
    assert_eq!(r1.2.len(), 1);
    assert_eq!(r1.2[0].dedupe_keys, vec!["ev:2".to_string()]);
    assert!(r1
        .3
        .iter()
        .any(|(k, s)| k == "ev:1" && *s == NotificationState::Canceled));
    assert!(r1
        .3
        .iter()
        .any(|(k, s)| k == "ev:2" && *s == NotificationState::Submitted));
}

/// Self-expiring watch test (Sprint 3 acceptance requirement):
/// Arm watch with `expires_at = now + 60s` and `max_triggers = 1`; advance `SimClock`:
/// - Case A (condition matches before TTL): atomic single `Triggered`, zero duplicate wakes on subsequent polls.
/// - Case B (condition never matches before TTL): clean `Expired` transition at `now + 60s`, zero wakes.
#[test]
fn self_expiring_watch_triggers_at_most_once_or_expires_cleanly() {
    // Case A: triggers at t+20s (< 60s TTL), then subsequent polls and clock advances produce ZERO duplicate wakes.
    let mut w_trig = SimWatchWorld::new(0xA11CE, None);
    w_trig
        .step(SimWatchAction::ArmWatch {
            interval_secs: 30,
            ttl_secs: Some(60),
            max_triggers: Some(1),
            use_wake_window: false,
            root_idx: 0,
            causal_depth: 0,
        })
        .unwrap();
    assert_eq!(w_trig.watches.len(), 1);
    w_trig
        .step(SimWatchAction::AdvanceClock { secs: 20 })
        .unwrap();
    w_trig
        .step(SimWatchAction::PollWatch {
            watch_idx: 0,
            outcome_idx: 1, // ConditionMet
        })
        .unwrap();
    assert_eq!(w_trig.watches[0].state, WatchState::Triggered);
    assert_eq!(w_trig.watches[0].trigger_count, 1);
    assert_eq!(w_trig.emitted_wakes.len(), 1);

    // Polling again before and after TTL must produce ZERO duplicate wakes.
    w_trig
        .step(SimWatchAction::AdvanceClock { secs: 30 })
        .unwrap();
    w_trig
        .step(SimWatchAction::PollWatch {
            watch_idx: 0,
            outcome_idx: 1,
        })
        .unwrap();
    w_trig
        .step(SimWatchAction::AdvanceClock { secs: 60 })
        .unwrap();
    w_trig.step(SimWatchAction::ExpireDueWatches).unwrap();
    assert_eq!(w_trig.watches[0].state, WatchState::Triggered);
    assert_eq!(w_trig.emitted_wakes.len(), 1);

    // Case B: condition never met; at t+60s TTL elapses cleanly to `Expired` with zero wakes.
    let mut w_exp = SimWatchWorld::new(0xB0B, None);
    w_exp
        .step(SimWatchAction::ArmWatch {
            interval_secs: 30,
            ttl_secs: Some(60),
            max_triggers: Some(1),
            use_wake_window: false,
            root_idx: 1,
            causal_depth: 0,
        })
        .unwrap();
    w_exp
        .step(SimWatchAction::PollWatch {
            watch_idx: 0,
            outcome_idx: 0, // NotMet
        })
        .unwrap();
    assert_eq!(w_exp.watches[0].state, WatchState::Armed);
    w_exp.clock.advance(Duration::from_secs(60));
    w_exp
        .step(SimWatchAction::PollWatch {
            watch_idx: 0,
            outcome_idx: 1, // Even if a poll fires right at expiry, TTL wins -> Expired!
        })
        .unwrap();
    assert_eq!(w_exp.watches[0].state, WatchState::Expired);
    assert_eq!(w_exp.watches[0].trigger_count, 0);
    assert!(w_exp.emitted_wakes.is_empty());
}
