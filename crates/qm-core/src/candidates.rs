//! Pure zero-I/O domain types for speculative multi-candidate dispatch (T3.2).
//!
//! Fans out `N` isolated worktrees/models under one task (`t-<id>-c1` .. `cN`),
//! filters candidates through deterministic conformance gates, routes passing
//! candidates to a single comparative reviewer, and tracks winner selection +
//! loser cleanup.

use std::time::SystemTime;

use serde::{Deserialize, Serialize};

use crate::config::{branch_for_task, validate_agent_kind};
use crate::error::DomainError;

/// Minimum candidate count for speculative multi-candidate dispatch.
pub const MIN_CANDIDATES: usize = 2;

/// Maximum candidate count for speculative multi-candidate dispatch.
pub const MAX_CANDIDATES: usize = 8;

/// Environment variables injected into candidate worker panes.
pub const QM_CANDIDATE_RUN_ENV: &str = "QUARTERMASTER_CANDIDATE_RUN";
pub const QM_CANDIDATE_ID_ENV: &str = "QUARTERMASTER_CANDIDATE_ID";
pub const QM_CANDIDATE_INDEX_ENV: &str = "QUARTERMASTER_CANDIDATE_INDEX";

/// Canonical `qm.events` kinds for speculative multi-candidate lifecycle.
pub const EVENT_CANDIDATE_RUN_STARTED: &str = "candidate.run_started";
pub const EVENT_CANDIDATE_DISPATCHED: &str = "candidate.dispatched";
pub const EVENT_CANDIDATE_GATED: &str = "candidate.gated";
pub const EVENT_CANDIDATE_REVIEW_STARTED: &str = "candidate.review_started";
pub const EVENT_CANDIDATE_SELECTED: &str = "candidate.selected";
pub const EVENT_CANDIDATE_CLEANED: &str = "candidate.cleaned";
pub const EVENT_CANDIDATE_RUN_FAILED: &str = "candidate.run_failed";

/// Lifecycle state of a multi-candidate run (`qm.candidate_runs.state`).
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CandidateRunState {
    Running,
    Gating,
    Reviewing,
    Selected,
    Failed,
    Canceled,
}

impl CandidateRunState {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Running => "running",
            Self::Gating => "gating",
            Self::Reviewing => "reviewing",
            Self::Selected => "selected",
            Self::Failed => "failed",
            Self::Canceled => "canceled",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "running" => Ok(Self::Running),
            "gating" => Ok(Self::Gating),
            "reviewing" => Ok(Self::Reviewing),
            "selected" => Ok(Self::Selected),
            "failed" => Ok(Self::Failed),
            "canceled" => Ok(Self::Canceled),
            other => Err(DomainError::InvalidInput(format!(
                "invalid candidate run state {other:?}"
            ))),
        }
    }

    pub fn is_active(self) -> bool {
        matches!(self, Self::Running | Self::Gating | Self::Reviewing)
    }
}

/// Lifecycle state of an individual candidate (`qm.candidates.state`).
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum CandidateState {
    Launching,
    Running,
    GatePassed,
    GateFailed,
    Winner,
    Eliminated,
    Cleaned,
    Failed,
}

impl CandidateState {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Launching => "launching",
            Self::Running => "running",
            Self::GatePassed => "gate_passed",
            Self::GateFailed => "gate_failed",
            Self::Winner => "winner",
            Self::Eliminated => "eliminated",
            Self::Cleaned => "cleaned",
            Self::Failed => "failed",
        }
    }

    pub fn parse(raw: &str) -> Result<Self, DomainError> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "launching" => Ok(Self::Launching),
            "running" => Ok(Self::Running),
            "gate_passed" => Ok(Self::GatePassed),
            "gate_failed" => Ok(Self::GateFailed),
            "winner" => Ok(Self::Winner),
            "eliminated" => Ok(Self::Eliminated),
            "cleaned" => Ok(Self::Cleaned),
            "failed" => Ok(Self::Failed),
            other => Err(DomainError::InvalidInput(format!(
                "invalid candidate state {other:?}"
            ))),
        }
    }

    pub fn is_live_session(self) -> bool {
        matches!(
            self,
            Self::Launching | Self::Running | Self::GatePassed | Self::Winner
        )
    }
}

/// Validates a candidate run ID (`^cnd-[0-9a-f]{12}$`).
pub fn is_valid_candidate_run_id(id: &str) -> bool {
    is_prefixed_hex12(id, "cnd-")
}

/// Validates a candidate ID (`^cand-[0-9a-f]{12}$`).
pub fn is_valid_candidate_id(id: &str) -> bool {
    is_prefixed_hex12(id, "cand-")
}

fn is_prefixed_hex12(id: &str, prefix: &str) -> bool {
    let Some(hex_part) = id.strip_prefix(prefix) else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates `--candidates N` is within `2..=8`.
pub fn validate_candidate_count(count: usize) -> Result<usize, DomainError> {
    if !(MIN_CANDIDATES..=MAX_CANDIDATES).contains(&count) {
        return Err(DomainError::InvalidInput(format!(
            "--candidates must be between {MIN_CANDIDATES} and {MAX_CANDIDATES} (got {count})"
        )));
    }
    Ok(count)
}

/// Herdr agent name for candidate `index` (1-indexed) of `task_id`: `<task_id>-c<index>`.
pub fn candidate_agent_name(task_id: &str, index: usize) -> String {
    format!("{task_id}-c{index}")
}

/// Git branch name for candidate `index` (1-indexed) of `task_id`.
pub fn candidate_branch_name(
    branch_prefix: &str,
    task_id: &str,
    task_title: &str,
    index: usize,
) -> String {
    format!(
        "{}-c{index}",
        branch_for_task(branch_prefix, task_id, task_title)
    )
}

/// Herdr agent name for the single comparative reviewer evaluating passing
/// candidates of `task_id`.
pub fn comparative_reviewer_agent_name(task_id: &str) -> String {
    format!("rev-{task_id}-cmp")
}

/// Planned `(index, agent_kind, model)` assignment for one speculative candidate.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CandidateSlotSpec {
    pub index: usize,
    pub agent_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
}

/// Resolves `count` candidate `(agent_kind, model)` pairs by cycling optional
/// per-candidate overrides and falling back to defaults.
pub fn resolve_candidate_slots(
    count: usize,
    default_agent: &str,
    default_model: Option<&str>,
    candidate_agents: &[String],
    candidate_models: &[String],
) -> Result<Vec<CandidateSlotSpec>, DomainError> {
    validate_candidate_count(count)?;
    let fallback_agent = validate_agent_kind(default_agent)?;
    let validated_agents: Vec<String> = candidate_agents
        .iter()
        .map(|s| s.trim())
        .filter(|s| !s.is_empty())
        .map(validate_agent_kind)
        .collect::<Result<Vec<_>, _>>()?;
    let normalized_models: Vec<String> = candidate_models
        .iter()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .collect();
    let fallback_model = default_model
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);

    let mut slots = Vec::with_capacity(count);
    for i in 0..count {
        let agent_kind = if validated_agents.is_empty() {
            fallback_agent.clone()
        } else {
            validated_agents[i % validated_agents.len()].clone()
        };
        let model = if normalized_models.is_empty() {
            fallback_model.clone()
        } else {
            Some(normalized_models[i % normalized_models.len()].clone())
        };
        slots.push(CandidateSlotSpec {
            index: i + 1,
            agent_kind,
            model,
        });
    }
    Ok(slots)
}

/// One candidate row from `qm.candidates`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CandidateEntry {
    pub candidate_id: String,
    pub run_id: String,
    pub task_id: String,
    pub candidate_index: i32,
    pub agent_name: String,
    pub agent_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub workspace_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub pane_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub worktree_path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub branch: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub head_sha: String,
    pub state: CandidateState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate_passed: Option<bool>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub gate_summary: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub gate_artifact_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

/// Aggregate multi-candidate run from `qm.candidate_runs` + its candidates.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CandidateRun {
    pub run_id: String,
    pub task_id: String,
    pub state: CandidateRunState,
    pub candidate_count: i32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub winner_candidate_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_pane_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reviewer_agent_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub actor: String,
    pub event_id: String,
    pub created_at: String,
    pub updated_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub completed_at: Option<String>,
    #[serde(default)]
    pub candidates: Vec<CandidateEntry>,
}

/// Input to create a new multi-candidate run in `qm.candidate_runs`.
#[derive(Debug, Clone)]
pub struct CreateCandidateRunInput {
    pub task_id: String,
    pub candidate_count: usize,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input to record a dispatched (or failed-to-launch) candidate in `qm.candidates`.
#[derive(Debug, Clone)]
pub struct RecordCandidateInput {
    pub run_id: String,
    pub task_id: String,
    pub candidate_index: i32,
    pub agent_name: String,
    pub agent_kind: String,
    pub model: Option<String>,
    pub workspace_id: String,
    pub pane_id: String,
    pub tab_id: Option<String>,
    pub worktree_path: String,
    pub branch: String,
    pub head_sha: String,
    pub state: CandidateState,
    pub session_token_hash: Option<String>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input to record deterministic gate results for one candidate.
#[derive(Debug, Clone)]
pub struct RecordCandidateGateInput {
    pub candidate_id: String,
    pub head_sha: String,
    pub passed: bool,
    pub summary: String,
    pub artifact_ids: Vec<String>,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Input to record winner selection on a candidate run.
#[derive(Debug, Clone)]
pub struct SelectCandidateWinnerInput {
    pub task_id: String,
    pub candidate_id: String,
    pub actor: String,
    pub reason: String,
    pub allow_unvalidated: bool,
    pub now: Option<SystemTime>,
}

/// Cleanup result for one losing candidate's pane/worktree/branch.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CandidateCleanupItem {
    pub candidate_id: String,
    pub candidate_index: i32,
    pub agent_name: String,
    pub pane_closed: bool,
    pub worktree_removed: bool,
    pub branch_deleted: bool,
    pub cleaned: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub detail: String,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn candidate_id_and_count_validation() {
        assert!(is_valid_candidate_run_id("cnd-0123456789ab"));
        assert!(!is_valid_candidate_run_id("cand-0123456789ab"));
        assert!(is_valid_candidate_id("cand-abcdef012345"));
        assert!(!is_valid_candidate_id("cnd-abcdef012345"));

        assert!(validate_candidate_count(1).is_err());
        assert!(validate_candidate_count(2).is_ok());
        assert!(validate_candidate_count(8).is_ok());
        assert!(validate_candidate_count(9).is_err());
    }

    #[test]
    fn resolve_candidate_slots_cycles_agents_and_models() {
        let slots = resolve_candidate_slots(
            3,
            "claude",
            Some("opus"),
            &["claude".to_string(), "codex".to_string()],
            &["sonnet".to_string(), "gpt-5".to_string()],
        )
        .unwrap();
        assert_eq!(slots.len(), 3);
        assert_eq!(slots[0].index, 1);
        assert_eq!(slots[0].agent_kind, "claude");
        assert_eq!(slots[0].model.as_deref(), Some("sonnet"));
        assert_eq!(slots[1].index, 2);
        assert_eq!(slots[1].agent_kind, "codex");
        assert_eq!(slots[1].model.as_deref(), Some("gpt-5"));
        assert_eq!(slots[2].index, 3);
        assert_eq!(slots[2].agent_kind, "claude");
        assert_eq!(slots[2].model.as_deref(), Some("sonnet"));
    }

    #[test]
    fn candidate_naming_is_deterministic() {
        assert_eq!(candidate_agent_name("t-abc123", 2), "t-abc123-c2");
        assert_eq!(
            comparative_reviewer_agent_name("t-abc123"),
            "rev-t-abc123-cmp"
        );
        let br = candidate_branch_name("tj/", "t-abc123", "Add cache", 1);
        assert!(br.starts_with("tj/t-abc123-"));
        assert!(br.ends_with("-c1"));
    }
}
