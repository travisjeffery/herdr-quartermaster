//! Deterministic Simulation Testing (DST) for Sprint 2 draft-before-send
//! approval boundaries, policy engine, passkey binding, and `SendUncertain`:
//! - 256+ proptest cases fuzzing draft creation (including `admitter` and secret
//!   path attacks), edits, stale-digest/stale-revision/non-operator/no-passkey
//!   approval attempts, mid-send crashes, supervisor restarts, illegal auto-retry
//!   attempts, and read-only reconciliation
//! - Hard invariants I1 (cannot reach sending/sent without `approved_digest ==
//!   payload_sha256` and human operator + passkey policy) and I2 (`send_uncertain`
//!   never auto-resends) asserted after EVERY single step
//! - Bit-identical seed replay verification

use proptest::prelude::*;
use qm_core::{DraftState, PasskeyPolicy, PasskeyPolicyConfig};
use qm_sim::{SimDraftAction, SimDraftWorld};

fn arb_draft_action() -> impl Strategy<Value = SimDraftAction> {
    prop_oneof![
        6 => (0u8..7, 0u8..4, 0u8..6).prop_map(|(connector_idx, tool_idx, text_idx)| {
            SimDraftAction::ProposeToolCall {
                connector_idx,
                tool_idx,
                text_idx,
            }
        }),
        4 => (0usize..10, 0u8..6).prop_map(|(draft_idx, text_idx)| {
            SimDraftAction::EditDraft {
                draft_idx,
                text_idx,
            }
        }),
        2 => Just(SimDraftAction::EnrollPasskey),
        4 => (0usize..10).prop_map(|draft_idx| SimDraftAction::MintAssertionChallenge { draft_idx }),
        3 => (0usize..10).prop_map(|draft_idx| SimDraftAction::ApproveStaleDigest { draft_idx }),
        2 => (0usize..10).prop_map(|draft_idx| SimDraftAction::ApproveStaleRevision { draft_idx }),
        3 => (0usize..10, any::<bool>()).prop_map(|(draft_idx, worker_role)| {
            SimDraftAction::ApproveAsNonOperator {
                draft_idx,
                worker_role,
            }
        }),
        3 => (0usize..10).prop_map(|draft_idx| SimDraftAction::ApproveWithoutPasskey { draft_idx }),
        6 => (0usize..10).prop_map(|draft_idx| SimDraftAction::ApproveValid { draft_idx }),
        6 => (0usize..10, 0u8..9).prop_map(|(draft_idx, fault_idx)| {
            SimDraftAction::ExecuteApproved {
                draft_idx,
                fault_idx,
            }
        }),
        3 => Just(SimDraftAction::RestartSupervisor),
        4 => (0usize..10).prop_map(|draft_idx| SimDraftAction::AttemptIllegalAutoRetry { draft_idx }),
        4 => (0usize..10).prop_map(|draft_idx| SimDraftAction::ReconcileUncertain { draft_idx }),
        2 => (0usize..10).prop_map(|draft_idx| SimDraftAction::RejectDraft { draft_idx }),
        1 => (0usize..10).prop_map(|draft_idx| SimDraftAction::CancelDraft { draft_idx }),
        2 => Just(SimDraftAction::ExpireDueDrafts),
        2 => (1u64..100_000).prop_map(|secs| SimDraftAction::AdvanceClock { secs }),
    ]
}

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 256,
        max_shrink_iters: 2048,
        .. ProptestConfig::default()
    })]

    /// Fuzzes 256+ randomized interleaved sequences under both `high_risk` and
    /// `every_send` passkey policies, asserting invariants I1 and I2 after EVERY step.
    #[test]
    fn proptest_dst_draft_approvals_preserve_i1_and_i2(
        seed in any::<u64>(),
        every_send in any::<bool>(),
        actions in prop::collection::vec(arb_draft_action(), 1..80),
    ) {
        let policy = if every_send {
            PasskeyPolicyConfig::new(PasskeyPolicy::EverySend, 7)
        } else {
            PasskeyPolicyConfig::new(PasskeyPolicy::HighRisk, 7)
        };
        let mut world = SimDraftWorld::new(seed, policy);
        for (idx, action) in actions.into_iter().enumerate() {
            if let Err(err) = world.step(action.clone()) {
                panic!(
                    "DST draft invariant violation on seed={seed} every_send={every_send} step={idx} action={action:?}: {err}"
                );
            }
        }
    }
}

#[test]
fn dst_draft_approvals_seed_replay_is_bit_identical() {
    let script = vec![
        SimDraftAction::ProposeToolCall {
            connector_idx: 5, // admitter -> denied
            tool_idx: 0,
            text_idx: 0,
        },
        SimDraftAction::ProposeToolCall {
            connector_idx: 4, // gmail send_email (class 7)
            tool_idx: 0,
            text_idx: 1,
        },
        SimDraftAction::ApproveWithoutPasskey { draft_idx: 0 },
        SimDraftAction::EnrollPasskey,
        SimDraftAction::MintAssertionChallenge { draft_idx: 0 },
        SimDraftAction::EditDraft {
            draft_idx: 0,
            text_idx: 2,
        },
        SimDraftAction::ApproveStaleDigest { draft_idx: 0 },
        SimDraftAction::ApproveAsNonOperator {
            draft_idx: 0,
            worker_role: false,
        },
        SimDraftAction::MintAssertionChallenge { draft_idx: 0 },
        SimDraftAction::ApproveValid { draft_idx: 0 },
        SimDraftAction::ExecuteApproved {
            draft_idx: 0,
            fault_idx: 7, // crash mid-send (landed externally)
        },
        SimDraftAction::RestartSupervisor,
        SimDraftAction::AttemptIllegalAutoRetry { draft_idx: 0 },
        SimDraftAction::ReconcileUncertain { draft_idx: 0 },
    ];

    let run = |seed: u64| {
        let mut w = SimDraftWorld::new(seed, PasskeyPolicyConfig::default());
        for a in &script {
            w.step(a.clone()).expect("script step succeeds");
        }
        (
            w.drafts,
            w.external_deliveries,
            w.send_attempts_per_rev,
            w.receipts,
            w.denied_admitter_attempts,
        )
    };

    let r1 = run(0x5EED_D2AF_7000_0001);
    let r2 = run(0x5EED_D2AF_7000_0001);
    assert_eq!(r1, r2, "draft DST replay must be bit-identical");
    assert_eq!(r1.4, 1, "admitter attempt must be denied");
    assert_eq!(r1.1.len(), 1, "exactly one external delivery");
    assert_eq!(
        r1.3.len(),
        1,
        "reconciled sent draft must have cryptographic receipt"
    );
}

#[test]
fn dst_send_uncertain_never_auto_retries_and_reconciles_cleanly() {
    let mut world = SimDraftWorld::new(0xCAFE_BABE_0002, PasskeyPolicyConfig::default());
    world
        .step(SimDraftAction::ProposeToolCall {
            connector_idx: 0,
            tool_idx: 0, // Slack DM (class 5)
            text_idx: 0,
        })
        .unwrap();
    let draft_id = world.draft_order[0].clone();

    world
        .step(SimDraftAction::ApproveValid { draft_idx: 0 })
        .unwrap();
    world
        .step(SimDraftAction::ExecuteApproved {
            draft_idx: 0,
            fault_idx: 6, // ambiguous failure, did NOT land externally
        })
        .unwrap();
    assert_eq!(world.drafts[&draft_id].state, DraftState::SendUncertain);
    assert_eq!(world.send_attempts_per_rev[&(draft_id.clone(), 1)], 1);

    // Crash/restart and illegal auto-retry MUST leave attempt count at 1.
    world.step(SimDraftAction::RestartSupervisor).unwrap();
    world
        .step(SimDraftAction::AttemptIllegalAutoRetry { draft_idx: 0 })
        .unwrap();
    assert_eq!(world.drafts[&draft_id].state, DraftState::SendUncertain);
    assert_eq!(world.send_attempts_per_rev[&(draft_id.clone(), 1)], 1);

    // Read-only reconcile confirms absent -> returns to PendingReview at rev 2.
    world
        .step(SimDraftAction::ReconcileUncertain { draft_idx: 0 })
        .unwrap();
    assert_eq!(world.drafts[&draft_id].state, DraftState::PendingReview);
    assert_eq!(world.drafts[&draft_id].revision, 2);
    assert!(world.drafts[&draft_id].approved_at.is_none());

    // Fresh approval on rev 2 -> executes once -> Sent with cryptographic receipt.
    world
        .step(SimDraftAction::ApproveValid { draft_idx: 0 })
        .unwrap();
    world
        .step(SimDraftAction::ExecuteApproved {
            draft_idx: 0,
            fault_idx: 0,
        })
        .unwrap();
    assert_eq!(world.drafts[&draft_id].state, DraftState::Sent);
    assert_eq!(world.send_attempts_per_rev[&(draft_id.clone(), 2)], 1);
    assert!(world.drafts[&draft_id].delivery_artifact_id.is_some());
}
