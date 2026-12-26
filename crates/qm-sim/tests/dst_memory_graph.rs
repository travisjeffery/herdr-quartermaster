//! Deterministic Simulation Testing (DST) for Sprint 4 bi-temporal memory graph:
//! - 256 proptest cases verifying invariants M1 (operator-only memory approval),
//!   M2 (unique active canonical_key), M3 (superseded never pinned / never surfaced),
//!   and M4 (acyclic supersedes graph)
//! - Bit-identical seed replay verification

use proptest::prelude::*;
use qm_sim::{SimMemoryAction, SimMemoryWorld};

fn arb_memory_action() -> impl Strategy<Value = SimMemoryAction> {
    prop_oneof![
        4 => (prop::option::of(0u8..8), any::<bool>(), prop::option::of(60u64..7200))
            .prop_map(|(key_idx, pinned, ttl_secs)| SimMemoryAction::CreateOperatorNode {
                key_idx,
                pinned,
                ttl_secs,
            }),
        5 => (prop::option::of(0u8..8), prop::option::of(0usize..16), any::<bool>())
            .prop_map(|(key_idx, supersede_idx, source_untrusted)| SimMemoryAction::ProposeMemory {
                key_idx,
                supersede_idx,
                source_untrusted,
            }),
        4 => (0usize..16, 0u8..3).prop_map(|(proposal_idx, role_idx)| {
            SimMemoryAction::AttemptIllegalProposalApprove {
                proposal_idx,
                role_idx,
            }
        }),
        5 => (0usize..16, any::<bool>()).prop_map(|(proposal_idx, pin)| {
            SimMemoryAction::ApproveProposalAsOperator { proposal_idx, pin }
        }),
        2 => (0usize..16).prop_map(|proposal_idx| SimMemoryAction::DismissProposalAsOperator {
            proposal_idx,
        }),
        4 => (0usize..16).prop_map(|node_idx| SimMemoryAction::SupersedeNode { node_idx }),
        3 => (0usize..16, 0usize..16, 0u8..4).prop_map(|(src_idx, dst_idx, rel_idx)| {
            SimMemoryAction::AddEdge {
                src_idx,
                dst_idx,
                rel_idx,
            }
        }),
        4 => (0usize..16).prop_map(|seed_idx| SimMemoryAction::RunActiveRetrieval { seed_idx }),
        3 => (30u64..3600).prop_map(|secs| SimMemoryAction::AdvanceClock { secs }),
    ]
}

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 256,
        max_shrink_iters: 2048,
        .. ProptestConfig::default()
    })]

    #[test]
    fn proptest_dst_memory_graph_preserves_invariants_m1_through_m4(
        seed in any::<u64>(),
        actions in prop::collection::vec(arb_memory_action(), 1..80),
    ) {
        let mut world = SimMemoryWorld::new(seed);
        for (idx, action) in actions.into_iter().enumerate() {
            if let Err(err) = world.step(action.clone()) {
                panic!(
                    "DST memory graph invariant violation on seed={seed} step={idx} action={action:?}: {err}"
                );
            }
        }
    }
}

#[test]
fn dst_memory_graph_bit_identical_seed_replay() {
    let script = vec![
        SimMemoryAction::CreateOperatorNode {
            key_idx: Some(1),
            pinned: true,
            ttl_secs: None,
        },
        SimMemoryAction::ProposeMemory {
            key_idx: Some(1),
            supersede_idx: Some(0),
            source_untrusted: true,
        },
        SimMemoryAction::AttemptIllegalProposalApprove {
            proposal_idx: 0,
            role_idx: 0,
        },
        SimMemoryAction::ApproveProposalAsOperator {
            proposal_idx: 0,
            pin: true,
        },
        SimMemoryAction::RunActiveRetrieval { seed_idx: 0 },
        SimMemoryAction::SupersedeNode { node_idx: 1 },
        SimMemoryAction::AdvanceClock { secs: 600 },
        SimMemoryAction::RunActiveRetrieval { seed_idx: 2 },
    ];

    let run = |seed: u64| {
        let mut w = SimMemoryWorld::new(seed);
        for act in &script {
            w.step(act.clone()).unwrap();
        }
        assert!(w.illegal_approvals_rejected >= 1);
        w.state_snapshot()
    };

    assert_eq!(run(0x5EED_4444), run(0x5EED_4444));
}
