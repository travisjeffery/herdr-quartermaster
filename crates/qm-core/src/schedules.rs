use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::cleanup::CLEANUP_NOTE_PREFIX;
use crate::close::VERIFY_NOTE_PREFIX;
use crate::models::TaskNote;
use crate::prime::{DISPATCH_FAILED_NOTE_PREFIX, DISPATCH_NOTE_PREFIX};
use crate::review::{
    REVIEW_ESCALATED_NOTE_PREFIX, REVIEW_QUESTION_NOTE_PREFIX, REVIEW_REQUEST_NOTE_PREFIX,
    REVIEW_VERDICT_NOTE_PREFIX,
};
use crate::state::{HerdrAgentState, TaskStatus};
use crate::time::parse_rfc3339_utc;

/// Prefix written by scheduled workers when their run is complete and ready
/// for independent review / coordinator close.
pub const READY_FOR_VERIFICATION_PREFIX: &str = "READY FOR VERIFICATION";

/// Prefix used on system-generated stuck-scheduled-task alert notes
/// (`qm.task_notes`). Kept single-line and free of `PR:`/`RUN:`/`RAN:` pointers
/// so alerts never perturb `evaluation_context_digest`.
pub const STUCK_ACTIVE_NOTE_PREFIX: &str = "STUCK ACTIVE:";

/// Canonical `qm.events` kind recorded on a transition into a stuck scheduled
/// task state (deduplicated per task + schedule + reason_code).
pub const EVENT_SCHEDULE_STUCK: &str = "schedule.stuck";

/// Canonical `qm.events` kind recorded when a previously stuck scheduled task
/// recovers (e.g. an independent review is successfully dispatched).
pub const EVENT_SCHEDULE_STUCK_CLEARED: &str = "schedule.stuck_cleared";

/// Normalized Herdr pane state for scheduled-task reconciliation, derived
/// directly from [`HerdrAgentState`].
///
/// Unclassified (`unknown`/empty) panes map to [`Self::Unknown`] rather than
/// [`Self::Working`] so stuck alerts are never cleared on unknown pane states.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ScheduledPaneState {
    Exited,
    IdleOrDone,
    Blocked,
    Working,
    Unknown,
}

impl ScheduledPaneState {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Exited => "exited",
            Self::IdleOrDone => "idle",
            Self::Blocked => "blocked",
            Self::Working => "working",
            Self::Unknown => "unknown",
        }
    }
}

/// Classifies an optional Herdr agent status string into a
/// [`ScheduledPaneState`] via the unified [`HerdrAgentState`] parser.
pub fn classify_worker_pane_status(status: Option<&str>) -> ScheduledPaneState {
    match HerdrAgentState::from_status(status) {
        HerdrAgentState::Exited => ScheduledPaneState::Exited,
        HerdrAgentState::Idle | HerdrAgentState::Done => ScheduledPaneState::IdleOrDone,
        HerdrAgentState::Blocked => ScheduledPaneState::Blocked,
        HerdrAgentState::Starting | HerdrAgentState::Working => ScheduledPaneState::Working,
        HerdrAgentState::Unknown => ScheduledPaneState::Unknown,
    }
}

/// Non-closed scheduled task currently stuck or awaiting operator attention,
/// surfaced by `quartermaster-rs catchup` and `quartermaster-rs schedules`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct StuckScheduledTask {
    pub task_id: String,
    pub schedule_name: String,
    pub title: String,
    pub status: TaskStatus,
    pub reason_code: String,
    pub summary: String,
    pub detected_at: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub event_id: String,
}

/// Formats a single-line, evidence-pointer-free `STUCK ACTIVE:` alert note.
pub fn format_stuck_active_note(schedule_name: &str, reason_code: &str, summary: &str) -> String {
    let sched = sanitize_alert_field(schedule_name);
    let reason = sanitize_alert_field(reason_code);
    let clean_summary = sanitize_alert_field(summary);
    if clean_summary.is_empty() {
        format!("{STUCK_ACTIVE_NOTE_PREFIX} schedule={sched} reason={reason}")
    } else {
        format!("{STUCK_ACTIVE_NOTE_PREFIX} schedule={sched} reason={reason} — {clean_summary}")
    }
}

fn sanitize_alert_field(raw: &str) -> String {
    raw.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Reports whether `notes` contains a `READY FOR VERIFICATION` readiness note
/// created strictly after the current-round cutoff (`max(latest_work_dispatch_at,
/// latest_verdict_at)`).
///
/// Notes from earlier rounds (at or before the cutoff) and system-generated
/// notes (`STUCK ACTIVE:`, `VERIFY:`, `DISPATCH:`, `REVIEW:`, `CLEANUP:`) are
/// ignored so stale readiness notes never trigger premature hand-off.
pub fn has_current_round_ready_for_verification_note(
    notes: &[TaskNote],
    latest_work_dispatch_at: Option<SystemTime>,
    latest_verdict_at: Option<SystemTime>,
) -> bool {
    let cutoff = match (latest_work_dispatch_at, latest_verdict_at) {
        (Some(a), Some(b)) => Some(a.max(b)),
        (Some(a), None) => Some(a),
        (None, Some(b)) => Some(b),
        (None, None) => None,
    };

    notes.iter().any(|note| {
        if is_system_note(&note.body) {
            return false;
        }
        if let Some(boundary) = cutoff {
            let Ok(note_ts) = parse_rfc3339_utc(&note.created_at) else {
                return false;
            };
            if note_ts <= boundary {
                return false;
            }
        }
        body_has_ready_for_verification_line(&note.body)
    })
}

fn is_system_note(body: &str) -> bool {
    let trimmed = body.trim_start();
    trimmed.starts_with(STUCK_ACTIVE_NOTE_PREFIX)
        || trimmed.starts_with(VERIFY_NOTE_PREFIX)
        || trimmed.starts_with(CLEANUP_NOTE_PREFIX)
        || trimmed.starts_with(DISPATCH_NOTE_PREFIX)
        || trimmed.starts_with(DISPATCH_FAILED_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_REQUEST_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_VERDICT_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_QUESTION_NOTE_PREFIX)
        || trimmed.starts_with(REVIEW_ESCALATED_NOTE_PREFIX)
}

fn body_has_ready_for_verification_line(body: &str) -> bool {
    body.lines().any(|line| {
        let mut s = line.trim();
        for prefix in ["- ", "* ", "> "] {
            if let Some(rest) = s.strip_prefix(prefix) {
                s = rest.trim_start();
                break;
            }
        }
        if let Some(rest) = s.strip_prefix('`') {
            s = rest;
        }
        let upper_prefix = READY_FOR_VERIFICATION_PREFIX;
        if s.len() < upper_prefix.len() {
            return false;
        }
        let Some((head, tail)) = s.split_at_checked(upper_prefix.len()) else {
            return false;
        };
        if !head.eq_ignore_ascii_case(upper_prefix) {
            return false;
        }
        let tail = tail.strip_prefix('`').unwrap_or(tail);
        if tail.is_empty() {
            return true;
        }
        let tail_trimmed = tail.trim_start();
        tail_trimmed.is_empty()
            || tail_trimmed.starts_with(':')
            || tail_trimmed.starts_with('-')
            || tail_trimmed.starts_with('—')
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn note(body: &str, created_at: &str) -> TaskNote {
        TaskNote {
            id: 1,
            seq: 1,
            actor: "claude".to_string(),
            body: body.to_string(),
            created_at: created_at.to_string(),
        }
    }

    #[test]
    fn worker_pane_status_reuses_shared_predicates() {
        assert_eq!(
            classify_worker_pane_status(None),
            ScheduledPaneState::Exited
        );
        assert_eq!(
            classify_worker_pane_status(Some("stopped")),
            ScheduledPaneState::Exited
        );
        assert_eq!(
            classify_worker_pane_status(Some("FAILED")),
            ScheduledPaneState::Exited
        );
        assert_eq!(
            classify_worker_pane_status(Some("exited")),
            ScheduledPaneState::Exited
        );
        assert_eq!(
            classify_worker_pane_status(Some("dead")),
            ScheduledPaneState::Exited
        );
        assert_eq!(
            classify_worker_pane_status(Some("idle")),
            ScheduledPaneState::IdleOrDone
        );
        assert_eq!(
            classify_worker_pane_status(Some("DONE")),
            ScheduledPaneState::IdleOrDone
        );
        assert_eq!(
            classify_worker_pane_status(Some("blocked")),
            ScheduledPaneState::Blocked
        );
        assert_eq!(
            classify_worker_pane_status(Some("working")),
            ScheduledPaneState::Working
        );
        assert_eq!(
            classify_worker_pane_status(Some("unknown")),
            ScheduledPaneState::Unknown
        );
        assert_eq!(
            classify_worker_pane_status(Some("")),
            ScheduledPaneState::Unknown
        );
    }

    #[test]
    fn readiness_note_matches_only_current_round_and_valid_prefix() {
        let dispatch_ts = parse_rfc3339_utc("2026-12-24T12:00:00Z").unwrap();
        let verdict_ts = parse_rfc3339_utc("2026-12-24T12:30:00Z").unwrap();

        // Stale note before dispatch does not count.
        assert!(!has_current_round_ready_for_verification_note(
            &[note("READY FOR VERIFICATION: old", "2026-12-24T11:59:59Z")],
            Some(dispatch_ts),
            None,
        ));
        // Stale note after dispatch but before latest verdict does not count.
        assert!(!has_current_round_ready_for_verification_note(
            &[note(
                "READY FOR VERIFICATION: round 1",
                "2026-12-24T12:15:00Z"
            )],
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        // Note exactly at boundary does not count.
        assert!(!has_current_round_ready_for_verification_note(
            &[note(
                "READY FOR VERIFICATION: exact",
                "2026-12-24T12:30:00Z"
            )],
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        // New note strictly after boundary counts.
        assert!(has_current_round_ready_for_verification_note(
            &[note(
                "READY FOR VERIFICATION: round 2 fixed",
                "2026-12-24T12:30:00.000001Z"
            )],
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        // Bullet + lowercase accepted.
        assert!(has_current_round_ready_for_verification_note(
            &[note(
                "Summary done.\n- ready for verification: state file updated",
                "2026-12-24T12:35:00Z"
            )],
            Some(dispatch_ts),
            Some(verdict_ts),
        ));
        // Prose mention is rejected.
        assert!(!has_current_round_ready_for_verification_note(
            &[note(
                "do not emit READY FOR VERIFICATION yet",
                "2026-12-24T12:35:00Z"
            )],
            Some(dispatch_ts),
            None,
        ));
        // System alert notes are ignored.
        assert!(!has_current_round_ready_for_verification_note(
            &[note(
                "STUCK ACTIVE: schedule=daily reason=worker_exited_without_readiness",
                "2026-12-24T12:35:00Z"
            )],
            Some(dispatch_ts),
            None,
        ));
    }

    #[test]
    fn stuck_note_is_single_line_without_evidence_markers() {
        let formatted = format_stuck_active_note(
            "daily-distill",
            "reviewer_idle_without_verdict",
            "reviewer pane is idle\nwithout a verdict",
        );
        assert!(formatted.starts_with(STUCK_ACTIVE_NOTE_PREFIX));
        assert!(!formatted.contains('\n'));
        assert!(!formatted.contains("PR:"));
        assert!(!formatted.contains("RUN:"));
        assert!(!formatted.contains("RAN:"));
    }
}
