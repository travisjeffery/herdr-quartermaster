use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::{Duration, Instant};

use proptest::prelude::*;
use qm_core::Clock;
use qm_herdr::{
    start_and_deliver_prompt_with_clock, HerdrBackend, OpenPaneRequest, ReadinessPolicy,
    StartAgentRequest,
};
use qm_sim::{FaultInjectingHerdr, InjectedHerdrFault, SimAction, SimClock, SimWorld};

fn arb_sim_action() -> impl Strategy<Value = SimAction> {
    prop_oneof![
        3 => any::<bool>().prop_map(|claimed| SimAction::CreateTask { claimed }),
        3 => (0usize..8, 0usize..8).prop_map(|(from_idx, to_idx)| SimAction::AddDep { from_idx, to_idx }),
        3 => (0usize..8, 0u8..4, prop::option::of(60u64..7200)).prop_map(|(task_idx, actor_idx, ttl_secs)| SimAction::Claim { task_idx, actor_idx, ttl_secs }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::Unclaim { task_idx }),
        2 => (0usize..8, prop::option::of(60u64..7200)).prop_map(|(task_idx, until_secs)| SimAction::SetHold { task_idx, until_secs }),
        3 => (0usize..8, any::<bool>()).prop_map(|(task_idx, with_ran_evidence)| SimAction::AddEngineeringNote { task_idx, with_ran_evidence }),
        4 => (0usize..8, 0u8..4).prop_map(|(task_idx, actor_idx)| SimAction::DispatchWork { task_idx, actor_idx }),
        3 => (0usize..8, any::<bool>(), any::<bool>()).prop_map(|(task_idx, dirty, merged)| SimAction::MarkWorktreeState { task_idx, dirty, merged }),
        3 => (0usize..8).prop_map(|task_idx| SimAction::CommitAndSubmit { task_idx }),
        4 => (0usize..8, any::<bool>()).prop_map(|(task_idx, gate_passes)| SimAction::StartReview { task_idx, gate_passes }),
        4 => (0usize..8, 0u8..3).prop_map(|(task_idx, outcome)| SimAction::ReviewVerdict { task_idx, outcome }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::AttestClose { task_idx }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::OperatorClose { task_idx }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::SendAndDrainHook { task_idx }),
        3 => (0usize..8).prop_map(|task_idx| SimAction::Cleanup { task_idx }),
        3 => (1u64..7200).prop_map(|secs| SimAction::AdvanceClock { secs }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::CrashWorkerPane { task_idx }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::AttemptSpoofedWorkerAttest { task_idx }),
        2 => (0usize..8).prop_map(|task_idx| SimAction::AttemptSpoofedSelfReview { task_idx }),
    ]
}

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 256,
        max_shrink_iters: 2048,
        .. ProptestConfig::default()
    })]

    /// Fuzzes arbitrary interleaved task lifecycle, DAG, dispatch, submission,
    /// deterministic pre-review gate, review loop, attestation, cleanup, crash,
    /// clock-jump, and spoofed session-token attack sequences. Asserts ALL 10
    /// global Quartermaster invariants after EVERY single step.
    #[test]
    fn proptest_dst_preserves_all_global_invariants(
        seed in any::<u64>(),
        actions in prop::collection::vec(arb_sim_action(), 1..80),
    ) {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async move {
            let mut world = SimWorld::new(seed);
            for (idx, action) in actions.into_iter().enumerate() {
                if let Err(err) = world.step(action.clone()).await {
                    panic!("DST invariant violation on seed={seed} step={idx} action={action:?}: {err}");
                }
            }
        });
    }
}

#[tokio::test]
async fn dst_retry_budget_with_sim_clock_and_jitter_is_zero_wall_clock_and_deterministic() {
    let wall_start = Instant::now();
    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_secs(1),
        max_backoff: Duration::from_secs(4),
        timeout: Duration::from_secs(30),
    };

    let run_once = |seed: u64| async move {
        let clock = Arc::new(SimClock::new(seed));
        let herdr = FaultInjectingHerdr::new();
        let opened = herdr
            .open_or_reuse_pane(&OpenPaneRequest {
                worktree_path: "/sim/wt/t-1".to_string(),
                agent_name: "t-1".to_string(),
                tab_label: "t-1".to_string(),
                env: BTreeMap::new(),
                focus: false,
            })
            .await
            .unwrap();
        // Inject transient agent_pane_busy -> agent_not_ready -> readiness not ready -> prompt not ready.
        herdr.inject_start_fault(InjectedHerdrFault::AgentPaneBusy);
        herdr.inject_start_fault(InjectedHerdrFault::AgentNotReady);
        herdr.inject_readiness_fault(InjectedHerdrFault::ReadinessNotReady("booting".to_string()));
        herdr.inject_prompt_fault(InjectedHerdrFault::PromptNotReady);

        let start_req = StartAgentRequest {
            agent_name: "t-1".to_string(),
            kind: "claude".to_string(),
            pane_id: opened.pane_id.clone(),
            args: Vec::new(),
            timeout_ms: 5_000,
        };
        let outcome = start_and_deliver_prompt_with_clock(
            &herdr,
            &start_req,
            "prime brief",
            policy,
            clock.clone(),
        )
        .await
        .expect("retries should succeed under simulated clock");
        (
            outcome,
            clock.total_slept(),
            clock.sleep_calls(),
            clock.now(),
        )
    };

    let (o1, slept1, calls1, end1) = run_once(0x5eed_cafe_1234).await;
    let (o2, slept2, calls2, end2) = run_once(0x5eed_cafe_1234).await;

    // Bit-identical deterministic replay!
    assert_eq!(o1, o2);
    assert_eq!(slept1, slept2);
    assert_eq!(calls1, calls2);
    assert_eq!(end1, end2);
    assert!(o1.retries.count >= 3);
    assert!(slept1 >= Duration::from_secs(3));
    // Virtual multi-second sleeps completed in milliseconds of wall-clock time.
    assert!(
        wall_start.elapsed() < Duration::from_secs(2),
        "SimClock must not wait in real wall-clock time"
    );
}

#[tokio::test]
async fn dst_seed_replay_produces_bit_identical_event_log() {
    let script = vec![
        SimAction::CreateTask { claimed: false },
        SimAction::CreateTask { claimed: true },
        SimAction::AddDep {
            from_idx: 0,
            to_idx: 1,
        },
        SimAction::AddDep {
            from_idx: 1,
            to_idx: 0,
        }, // cycle refused!
        SimAction::DispatchWork {
            task_idx: 0,
            actor_idx: 0,
        },
        SimAction::AddEngineeringNote {
            task_idx: 0,
            with_ran_evidence: true,
        },
        SimAction::CommitAndSubmit { task_idx: 0 },
        SimAction::StartReview {
            task_idx: 0,
            gate_passes: false,
        }, // gate bounce!
        SimAction::StartReview {
            task_idx: 0,
            gate_passes: true,
        },
        SimAction::AttemptSpoofedSelfReview { task_idx: 0 },
        SimAction::ReviewVerdict {
            task_idx: 0,
            outcome: 2, // unverifiable
        },
        SimAction::AttemptSpoofedWorkerAttest { task_idx: 0 },
        SimAction::AttestClose { task_idx: 0 },
        SimAction::AdvanceClock { secs: 3601 },
        SimAction::MarkWorktreeState {
            task_idx: 0,
            dirty: false,
            merged: true,
        },
        SimAction::Cleanup { task_idx: 0 },
    ];

    let mut w1 = SimWorld::new(42);
    let mut w2 = SimWorld::new(42);
    for act in &script {
        w1.step(act.clone()).await.unwrap();
        w2.step(act.clone()).await.unwrap();
    }

    assert_eq!(w1.task_ids, w2.task_ids);
    assert_eq!(w1.store.events, w2.store.events);
    assert_eq!(w1.store.dispatches, w2.store.dispatches);
    assert_eq!(w1.store.submissions, w2.store.submissions);
    assert_eq!(w1.store.evidence_artifacts, w2.store.evidence_artifacts);
    assert_eq!(w1.store.cleanup_state, w2.store.cleanup_state);
    // Gate failure bounced without launching a reviewer, then passing gate succeeded.
    assert_eq!(w1.store.evidence_artifacts.len(), 2);
    assert!(!w1.store.evidence_artifacts[0].passed);
    assert!(w1.store.evidence_artifacts[1].passed);
}

#[tokio::test]
async fn dst_cleanup_never_removes_dirty_or_unmerged_worker_worktree() {
    let mut world = SimWorld::new(777);
    world
        .step(SimAction::CreateTask { claimed: false })
        .await
        .unwrap();
    world
        .step(SimAction::DispatchWork {
            task_idx: 0,
            actor_idx: 0,
        })
        .await
        .unwrap();
    world
        .step(SimAction::MarkWorktreeState {
            task_idx: 0,
            dirty: true,
            merged: false,
        })
        .await
        .unwrap();
    world
        .step(SimAction::OperatorClose { task_idx: 0 })
        .await
        .unwrap();
    world
        .step(SimAction::CrashWorkerPane { task_idx: 0 })
        .await
        .unwrap();
    world
        .step(SimAction::Cleanup { task_idx: 0 })
        .await
        .unwrap();

    let tid = &world.task_ids[0];
    let wt_path = world.worker_worktrees.get(tid).unwrap();
    let wt = world.git.worktree(wt_path).unwrap();
    assert!(!wt.removed, "dirty/unmerged worktree MUST be preserved");
    assert_eq!(
        world.store.cleanup_state.get(tid).unwrap().outcome,
        qm_core::CleanupOverallOutcome::Preserved
    );
}
