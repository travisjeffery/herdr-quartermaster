//! Structured failure taxonomy and bounded remediation policies.
//!
//! Classifies raw dispatch, reconciliation, review, and hook-telemetry failure
//! signals into an exhaustive [`FailureClass`] enum paired with an explicit
//! [`RemediationPolicy`] so callers can route retries, handoffs, and operator
//! escalations consistently.

use serde::{Deserialize, Serialize};

/// Exhaustive operational failure taxonomy across dispatch, review, cleanup,
/// and runtime hook telemetry.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum FailureClass {
    TransientHerdr,
    PaneStuckAtPrompt,
    WorktreeConflict,
    AuthOrQuota,
    DeterministicGateFailed,
    CriteriaFailed,
    CriteriaWeak,
    CriteriaUnverifiable,
    WorkerExitedPrematurely,
    ThrashLoopDetected,
}

impl FailureClass {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::TransientHerdr => "transient_herdr",
            Self::PaneStuckAtPrompt => "pane_stuck_at_prompt",
            Self::WorktreeConflict => "worktree_conflict",
            Self::AuthOrQuota => "auth_or_quota",
            Self::DeterministicGateFailed => "deterministic_gate_failed",
            Self::CriteriaFailed => "criteria_failed",
            Self::CriteriaWeak => "criteria_weak",
            Self::CriteriaUnverifiable => "criteria_unverifiable",
            Self::WorkerExitedPrematurely => "worker_exited_prematurely",
            Self::ThrashLoopDetected => "thrash_loop_detected",
        }
    }

    /// Maps a reconcile / dispatch / review reason code into a [`FailureClass`].
    pub fn from_reason_code(code: &str) -> Option<Self> {
        match code.trim().to_ascii_lowercase().as_str() {
            "agent_not_ready" | "agent_pane_busy" | "transient_herdr" | "review_start_failed" => {
                Some(Self::TransientHerdr)
            }
            "worker_blocked" | "reviewer_blocked" | "pane_stuck_at_prompt" => {
                Some(Self::PaneStuckAtPrompt)
            }
            "worktree_conflict" | "dispatch_failed_open" => Some(Self::WorktreeConflict),
            "auth_or_quota" | "quota_exceeded" | "unauthorized" => Some(Self::AuthOrQuota),
            "review_gate_failed" | "deterministic_gate_failed" => {
                Some(Self::DeterministicGateFailed)
            }
            "criteria_failed" | "changes_requested_stalled" => Some(Self::CriteriaFailed),
            "criteria_weak" | "weak_criteria" => Some(Self::CriteriaWeak),
            "awaiting_attestation" | "criteria_unverifiable" => Some(Self::CriteriaUnverifiable),
            "worker_exited_without_readiness"
            | "reviewer_exited_without_verdict"
            | "worker_exited_prematurely" => Some(Self::WorkerExitedPrematurely),
            "thrash_loop_detected" | "worker_thrashing" | "task_thrashing" => {
                Some(Self::ThrashLoopDetected)
            }
            _ => None,
        }
    }

    /// Returns the bounded remediation policy for this failure class.
    pub const fn remediation_policy(self) -> RemediationPolicy {
        match self {
            Self::TransientHerdr => RemediationPolicy {
                action: RemediationAction::RetryWithBackoff,
                max_auto_retries: 3,
                park_needs_me: false,
                route_to_operator: false,
            },
            Self::PaneStuckAtPrompt => RemediationPolicy {
                action: RemediationAction::AlertAndWait,
                max_auto_retries: 0,
                park_needs_me: false,
                route_to_operator: true,
            },
            Self::WorktreeConflict => RemediationPolicy {
                action: RemediationAction::ParkNeedsMe,
                max_auto_retries: 0,
                park_needs_me: true,
                route_to_operator: true,
            },
            Self::AuthOrQuota => RemediationPolicy {
                action: RemediationAction::ParkNeedsMe,
                max_auto_retries: 0,
                park_needs_me: true,
                route_to_operator: true,
            },
            Self::DeterministicGateFailed => RemediationPolicy {
                action: RemediationAction::ReturnToWorker,
                max_auto_retries: 0,
                park_needs_me: false,
                route_to_operator: false,
            },
            Self::CriteriaFailed => RemediationPolicy {
                action: RemediationAction::ReturnToWorker,
                max_auto_retries: 0,
                park_needs_me: false,
                route_to_operator: false,
            },
            Self::CriteriaWeak => RemediationPolicy {
                action: RemediationAction::RouteToOperator,
                max_auto_retries: 0,
                park_needs_me: true,
                route_to_operator: true,
            },
            Self::CriteriaUnverifiable => RemediationPolicy {
                action: RemediationAction::RouteToOperator,
                max_auto_retries: 0,
                park_needs_me: false,
                route_to_operator: true,
            },
            Self::WorkerExitedPrematurely => RemediationPolicy {
                action: RemediationAction::CheckpointAndRetryOnce,
                max_auto_retries: 1,
                park_needs_me: false,
                route_to_operator: true,
            },
            Self::ThrashLoopDetected => RemediationPolicy {
                action: RemediationAction::InjectLoopGuardAndAlert,
                max_auto_retries: 0,
                park_needs_me: false,
                route_to_operator: true,
            },
        }
    }
}

/// High-level remediation action bound to a [`FailureClass`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RemediationAction {
    RetryWithBackoff,
    AlertAndWait,
    ParkNeedsMe,
    ReturnToWorker,
    RouteToOperator,
    CheckpointAndRetryOnce,
    InjectLoopGuardAndAlert,
}

/// Explicit bounded remediation policy associated with a [`FailureClass`].
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub struct RemediationPolicy {
    pub action: RemediationAction,
    pub max_auto_retries: u32,
    pub park_needs_me: bool,
    pub route_to_operator: bool,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reason_code_classification_and_remediation_policies_are_consistent() {
        assert_eq!(
            FailureClass::from_reason_code("worker_thrashing"),
            Some(FailureClass::ThrashLoopDetected)
        );
        let thrash = FailureClass::ThrashLoopDetected.remediation_policy();
        assert_eq!(thrash.action, RemediationAction::InjectLoopGuardAndAlert);
        assert!(thrash.route_to_operator);

        let auth = FailureClass::AuthOrQuota.remediation_policy();
        assert_eq!(auth.max_auto_retries, 0);
        assert!(auth.park_needs_me);

        let transient = FailureClass::TransientHerdr.remediation_policy();
        assert!(transient.max_auto_retries > 0);
        assert!(!transient.park_needs_me);

        let unv = FailureClass::CriteriaUnverifiable.remediation_policy();
        assert_eq!(unv.action, RemediationAction::RouteToOperator);
        assert!(unv.route_to_operator);
    }
}
