//! Deterministic Simulation Testing (DST) for Sprint 1 assistant turns:
//! - 256+ proptest cases fuzzing admission, dedupe/conflict, steering,
//!   parallel lanes, disposable rotation, and mid-turn runner crashes
//! - Hard invariants I3 (never auto-resend `Uncertain`) and I5 (monotonic
//!   contiguous stream cursor / stream order) asserted after EVERY step
//! - Bit-identical seed replay verification
//! - Mock-runner mid-turn crash & restart zero-resend test

use proptest::prelude::*;
use qm_core::InputState;
use qm_sim::{SimAssistantAction, SimAssistantWorld};

fn arb_assistant_action() -> impl Strategy<Value = SimAssistantAction> {
    prop_oneof![
        5 => (0u8..6, any::<bool>(), 0u8..8).prop_map(|(mode_idx, source_automated, text_idx)| {
            SimAssistantAction::AdmitInput {
                mode_idx,
                source_automated,
                text_idx,
            }
        }),
        2 => (0usize..12).prop_map(|input_idx| SimAssistantAction::SubmitDuplicate { input_idx }),
        2 => (0usize..12).prop_map(|input_idx| SimAssistantAction::SubmitConflicting { input_idx }),
        5 => Just(SimAssistantAction::StartNextMainTurn),
        3 => Just(SimAssistantAction::EmitTextDelta),
        3 => Just(SimAssistantAction::ToggleToolWait),
        4 => Just(SimAssistantAction::CompleteMainTurn),
        3 => Just(SimAssistantAction::SpawnOrCompleteParallel),
        2 => (0usize..4).prop_map(|slot_idx| SimAssistantAction::CrashParallel { slot_idx }),
        2 => Just(SimAssistantAction::RotateSession),
        2 => any::<bool>().prop_map(|use_pi| SimAssistantAction::SwitchRunnerKind { use_pi }),
        3 => Just(SimAssistantAction::CrashRunnerMidTurn),
        2 => Just(SimAssistantAction::RestartDaemon),
        3 => (0usize..8, any::<bool>()).prop_map(|(input_idx, retry_new_id)| {
            SimAssistantAction::ReconcileUncertain {
                input_idx,
                retry_new_id,
            }
        }),
        3 => (0usize..8)
            .prop_map(|input_idx| SimAssistantAction::AttemptIllegalAutoResend { input_idx }),
        2 => (1u64..300).prop_map(|secs| SimAssistantAction::AdvanceClock { secs }),
    ]
}

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 256,
        max_shrink_iters: 2048,
        .. ProptestConfig::default()
    })]

    /// Fuzzes 256+ randomized sequences of admission, dedupe/conflict, steering,
    /// parallel lanes, disposable rotation, runner crashes, daemon restarts,
    /// and reconciliation, asserting I3 (no auto-resend of Uncertain) and
    /// I5 (monotonic stream cursor) after EVERY single step.
    #[test]
    fn proptest_dst_assistant_turns_preserve_i3_and_i5(
        seed in any::<u64>(),
        actions in prop::collection::vec(arb_assistant_action(), 1..80),
    ) {
        let mut world = SimAssistantWorld::new(seed);
        for (idx, action) in actions.into_iter().enumerate() {
            if let Err(err) = world.step(action.clone()) {
                panic!(
                    "DST assistant invariant violation on seed={seed} step={idx} action={action:?}: {err}"
                );
            }
        }
    }
}

#[test]
fn dst_assistant_seed_replay_is_bit_identical() {
    let script = vec![
        SimAssistantAction::AdmitInput {
            mode_idx: 0,
            source_automated: false,
            text_idx: 0,
        },
        SimAssistantAction::SubmitDuplicate { input_idx: 0 },
        SimAssistantAction::SubmitConflicting { input_idx: 0 },
        SimAssistantAction::StartNextMainTurn,
        SimAssistantAction::EmitTextDelta,
        SimAssistantAction::ToggleToolWait,
        SimAssistantAction::ToggleToolWait,
        SimAssistantAction::AdmitInput {
            mode_idx: 2,
            source_automated: false,
            text_idx: 6,
        },
        SimAssistantAction::SpawnOrCompleteParallel,
        SimAssistantAction::CompleteMainTurn,
        SimAssistantAction::SwitchRunnerKind { use_pi: true },
        SimAssistantAction::AdmitInput {
            mode_idx: 0,
            source_automated: false,
            text_idx: 1,
        },
        SimAssistantAction::StartNextMainTurn,
        SimAssistantAction::AdmitInput {
            mode_idx: 0,
            source_automated: false,
            text_idx: 5,
        },
        SimAssistantAction::CrashRunnerMidTurn,
        SimAssistantAction::RestartDaemon,
        SimAssistantAction::AttemptIllegalAutoResend { input_idx: 0 },
        SimAssistantAction::ReconcileUncertain {
            input_idx: 0,
            retry_new_id: true,
        },
        SimAssistantAction::StartNextMainTurn,
        SimAssistantAction::CompleteMainTurn,
    ];

    let run = |seed: u64| {
        let mut w = SimAssistantWorld::new(seed);
        for a in &script {
            w.step(a.clone()).expect("script step succeeds");
        }
        (w.stream_log, w.runner_deliveries, w.carry, w.inputs)
    };

    let (log1, del1, carry1, inp1) = run(0xDEAD_BEEF_1234_5678);
    let (log2, del2, carry2, inp2) = run(0xDEAD_BEEF_1234_5678);

    assert_eq!(
        log1, log2,
        "stream logs must be bit-identical on seed replay"
    );
    assert_eq!(del1, del2);
    assert_eq!(carry1, carry2);
    assert_eq!(inp1, inp2);
    assert!(log1.len() >= 10);
}

#[test]
fn dst_mock_runner_crash_leaves_input_uncertain_with_zero_auto_resend() {
    let mut world = SimAssistantWorld::new(0xC0FF_EE01);
    world
        .step(SimAssistantAction::AdmitInput {
            mode_idx: 0,
            source_automated: false,
            text_idx: 2,
        })
        .unwrap();
    let crashed_id = world.input_order[0].clone();

    world.step(SimAssistantAction::StartNextMainTurn).unwrap();
    world.step(SimAssistantAction::EmitTextDelta).unwrap();
    assert_eq!(world.runner_deliveries[&crashed_id], 1);

    // Mid-turn runner crash followed by daemon restart.
    world.step(SimAssistantAction::CrashRunnerMidTurn).unwrap();
    world.step(SimAssistantAction::RestartDaemon).unwrap();
    world.step(SimAssistantAction::StartNextMainTurn).unwrap();

    // Input MUST be Uncertain and MUST have zero re-deliveries!
    assert_eq!(world.inputs[&crashed_id].state, InputState::Uncertain);
    assert_eq!(world.runner_deliveries[&crashed_id], 1);

    // Illegal auto-resend is refused.
    world
        .step(SimAssistantAction::AttemptIllegalAutoResend { input_idx: 0 })
        .unwrap();
    assert_eq!(world.inputs[&crashed_id].state, InputState::Uncertain);

    // Explicit reconcile with retry_new_id creates a distinct input_id.
    world
        .step(SimAssistantAction::ReconcileUncertain {
            input_idx: 0,
            retry_new_id: true,
        })
        .unwrap();
    assert_eq!(world.inputs[&crashed_id].state, InputState::Reconciled);
    assert_eq!(world.input_order.len(), 2);
    let retry_id = world.input_order[1].clone();
    assert_ne!(retry_id, crashed_id);

    world.step(SimAssistantAction::StartNextMainTurn).unwrap();
    world.step(SimAssistantAction::CompleteMainTurn).unwrap();
    assert_eq!(world.inputs[&retry_id].state, InputState::Completed);
    assert_eq!(world.runner_deliveries[&crashed_id], 1);
    assert_eq!(world.runner_deliveries[&retry_id], 1);
}
