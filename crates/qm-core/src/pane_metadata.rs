use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

use crate::config::short_title;
use crate::ids::{TASK_ID_PREFIX, TASK_SHORT_ID_LEN};
use crate::prime::DispatchMode;

/// Metadata `source` identifier passed to Herdr's `pane.report_metadata` RPC.
pub const HERDR_METADATA_SOURCE: &str = "quartermaster";

/// Maximum character length for the Herdr display-only pane `title`.
pub const PANE_METADATA_TITLE_MAX_CHARS: usize = 72;

/// Maximum character length for the Herdr `display_agent` field (Herdr enforces 80).
pub const PANE_METADATA_DISPLAY_AGENT_MAX_CHARS: usize = 80;

/// Maximum character length for the `qm_title` sidebar token.
pub const PANE_METADATA_TOKEN_TITLE_MAX_CHARS: usize = 56;

/// Maximum character length for the `qm_repo` sidebar token.
pub const PANE_METADATA_TOKEN_REPO_MAX_CHARS: usize = 32;

/// Maximum character length for the `qm_state` sidebar token.
pub const PANE_METADATA_TOKEN_STATE_MAX_CHARS: usize = 48;

/// Maximum number of tokens allowed by Herdr's `PaneReportMetadataParams` schema.
pub const PANE_METADATA_MAX_TOKENS: usize = 16;

pub const TOKEN_QM_TASK: &str = "qm_task";
pub const TOKEN_QM_TITLE: &str = "qm_title";
pub const TOKEN_QM_REPO: &str = "qm_repo";
pub const TOKEN_QM_STATUS: &str = "qm_status";
pub const TOKEN_QM_MODE: &str = "qm_mode";
pub const TOKEN_QM_STATE: &str = "qm_state";

/// Domain inputs used to build a Herdr `pane.report_metadata` payload for a task pane.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PaneMetadataInput<'a> {
    pub task_id: &'a str,
    pub title: &'a str,
    pub status: &'a str,
    pub repo: Option<&'a str>,
    pub mode: Option<DispatchMode>,
    pub is_held: bool,
    pub review_round: Option<i32>,
    pub display_agent: Option<&'a str>,
}

/// Pure, schema-valid display-only metadata payload for Herdr's
/// `pane.report_metadata` RPC.
///
/// Values in `tokens` are `Option<String>`: `Some(v)` sets the token and `None`
/// serializes as JSON `null` so Herdr clears any stale value from an earlier
/// task or status on the same pane.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PaneMetadata {
    pub source: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub display_agent: Option<String>,
    pub tokens: BTreeMap<String, Option<String>>,
}

/// Validates a Herdr metadata token name against `^[A-Za-z0-9_-]{1,32}$`.
pub fn is_valid_herdr_token_key(key: &str) -> bool {
    let bytes = key.as_bytes();
    !bytes.is_empty()
        && bytes.len() <= 32
        && bytes
            .iter()
            .all(|&b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

/// Collapses whitespace, removes ASCII/Unicode control characters, and bounds
/// text to `max_chars` (with a trailing ellipsis when truncated).
pub fn sanitize_metadata_text(raw: &str, max_chars: usize) -> String {
    if max_chars == 0 {
        return String::new();
    }
    let cleaned: String = raw
        .chars()
        .map(|ch| if ch.is_control() { ' ' } else { ch })
        .collect();
    let collapsed = cleaned.split_whitespace().collect::<Vec<_>>().join(" ");
    if collapsed.chars().count() <= max_chars {
        return collapsed;
    }
    if max_chars == 1 {
        return "…".to_string();
    }
    let prefix = short_title(&collapsed, max_chars - 1);
    let prefix = prefix.trim_end();
    if prefix.is_empty() {
        let mut clipped: String = collapsed.chars().take(max_chars - 1).collect();
        clipped.push('…');
        clipped
    } else {
        format!("{prefix}…")
    }
}

/// Formats the human-facing `$qm_state` sidebar badge for a task.
///
/// Prefixes are intentionally aligned with Herdr `[ui.sidebar.agents]` color
/// rules (`needs you`, `blocked`, `review`, `held`, `in progress`, `closed`,
/// `open`).
pub fn format_pane_state_label(
    status: &str,
    mode: Option<DispatchMode>,
    is_held: bool,
    review_round: Option<i32>,
) -> String {
    let norm_status = status.trim().to_ascii_lowercase();

    let raw = match norm_status.as_str() {
        "closed" => "closed".to_string(),
        "needs_me" => "needs you".to_string(),
        "blocked" => "blocked".to_string(),
        _ if is_held => "held".to_string(),
        _ if mode == Some(DispatchMode::Verify) => match review_round.filter(|&r| r > 0) {
            Some(r) => format!("review r{r}"),
            None => "review".to_string(),
        },
        "in_progress" => "in progress".to_string(),
        "open" => "open".to_string(),
        "" => "open".to_string(),
        other => other.replace('_', " "),
    };
    sanitize_metadata_text(&raw, PANE_METADATA_TOKEN_STATE_MAX_CHARS)
}

/// Builds a bounded, schema-valid [`PaneMetadata`] payload from task state.
pub fn build_pane_metadata(input: &PaneMetadataInput<'_>) -> PaneMetadata {
    let task_id = sanitize_metadata_text(input.task_id, 32);
    let clean_title = sanitize_metadata_text(input.title, PANE_METADATA_TOKEN_TITLE_MAX_CHARS);
    let display_title_text = if clean_title.is_empty() {
        task_id.clone()
    } else {
        clean_title
    };

    let pane_title_prefix = match (input.mode, input.review_round.filter(|&r| r > 0)) {
        (Some(DispatchMode::Verify), Some(r)) => format!("rev r{r} {task_id}"),
        (Some(DispatchMode::Verify), None) => format!("rev {task_id}"),
        _ => task_id.clone(),
    };
    let pane_title = if display_title_text == task_id || display_title_text.is_empty() {
        sanitize_metadata_text(&pane_title_prefix, PANE_METADATA_TITLE_MAX_CHARS)
    } else {
        let sep = " · ";
        let prefix_chars = pane_title_prefix.chars().count() + sep.chars().count();
        let avail = PANE_METADATA_TITLE_MAX_CHARS.saturating_sub(prefix_chars);
        if avail >= 8 {
            let trimmed_body = sanitize_metadata_text(input.title, avail);
            format!("{pane_title_prefix}{sep}{trimmed_body}")
        } else {
            sanitize_metadata_text(
                &format!("{pane_title_prefix}{sep}{display_title_text}"),
                PANE_METADATA_TITLE_MAX_CHARS,
            )
        }
    };

    let clean_repo = input
        .repo
        .map(|r| sanitize_metadata_text(r, PANE_METADATA_TOKEN_REPO_MAX_CHARS))
        .filter(|r| !r.is_empty());

    let canonical_status = {
        let s = sanitize_metadata_text(&input.status.trim().to_ascii_lowercase(), 32);
        if s.is_empty() {
            "open".to_string()
        } else {
            s
        }
    };

    let mode_token = input.mode.map(|m| m.as_str().to_string());
    let state_label = format_pane_state_label(
        &canonical_status,
        input.mode,
        input.is_held,
        input.review_round,
    );

    let display_agent = input
        .display_agent
        .map(|a| sanitize_metadata_text(a, PANE_METADATA_DISPLAY_AGENT_MAX_CHARS))
        .filter(|a| !a.is_empty())
        .or_else(|| (!task_id.is_empty()).then_some(task_id.clone()));

    let mut tokens = BTreeMap::new();
    tokens.insert(
        TOKEN_QM_TASK.to_string(),
        (!task_id.is_empty()).then_some(task_id),
    );
    tokens.insert(
        TOKEN_QM_TITLE.to_string(),
        (!display_title_text.is_empty()).then_some(display_title_text),
    );
    tokens.insert(TOKEN_QM_REPO.to_string(), clean_repo);
    tokens.insert(TOKEN_QM_STATUS.to_string(), Some(canonical_status));
    tokens.insert(TOKEN_QM_MODE.to_string(), mode_token);
    tokens.insert(TOKEN_QM_STATE.to_string(), Some(state_label));

    PaneMetadata {
        source: HERDR_METADATA_SOURCE.to_string(),
        title: (!pane_title.is_empty()).then_some(pane_title),
        display_agent,
        tokens,
    }
}

/// Parsed Quartermaster identity extracted from a Herdr agent name.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ParsedAgentTaskIdentity {
    pub task_id: String,
    pub mode: DispatchMode,
    pub review_round: Option<i32>,
}

fn is_flat_v1_task_id(candidate: &str) -> bool {
    let Some(short) = candidate
        .strip_prefix(TASK_ID_PREFIX)
        .and_then(|rest| rest.strip_prefix('-'))
    else {
        return false;
    };
    short.len() == TASK_SHORT_ID_LEN
        && short
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

/// Extracts a Quartermaster task ID, dispatch mode, and optional review round
/// from a Herdr agent name (`t-<6>` for workers, `rev-t-<6>-r<n>` for reviewers).
///
/// Returns `None` for non-Quartermaster names (e.g. `qm-phase2-lifecycle`,
/// `pd-q11m4sw3rt28pj`, `qm-gauge-t-id3pr0`, `unrelated-notes`).
pub fn parse_task_id_from_agent_name(agent_name: &str) -> Option<ParsedAgentTaskIdentity> {
    let trimmed = agent_name.trim();
    if trimmed.is_empty() {
        return None;
    }
    if is_flat_v1_task_id(trimmed) {
        return Some(ParsedAgentTaskIdentity {
            task_id: trimmed.to_string(),
            mode: DispatchMode::Work,
            review_round: None,
        });
    }
    if let Some(rest) = trimmed.strip_prefix("rev-") {
        if let Some(pos) = rest.rfind("-r") {
            let candidate_id = &rest[..pos];
            let round_str = &rest[pos + 2..];
            if is_flat_v1_task_id(candidate_id) {
                if let Ok(round) = round_str.parse::<i32>() {
                    if round >= 1 {
                        return Some(ParsedAgentTaskIdentity {
                            task_id: candidate_id.to_string(),
                            mode: DispatchMode::Verify,
                            review_round: Some(round),
                        });
                    }
                }
            }
        }
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn builds_valid_work_pane_metadata_with_repo_and_bounds() {
        let meta = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-abc123",
            title: "  Wire\tpane\nmetadata\x07 reporting for Herdr sidebar visibility across many active agents  ",
            status: "in_progress",
            repo: Some("herdr-quartermaster"),
            mode: Some(DispatchMode::Work),
            is_held: false,
            review_round: None,
            display_agent: Some("t-abc123"),
        });

        assert_eq!(meta.source, HERDR_METADATA_SOURCE);
        assert_eq!(meta.display_agent.as_deref(), Some("t-abc123"));
        let title = meta.title.as_deref().expect("pane title");
        assert!(title.starts_with("t-abc123 · Wire pane metadata"));
        assert!(title.chars().count() <= PANE_METADATA_TITLE_MAX_CHARS);
        assert!(!title.chars().any(char::is_control));

        assert!(meta.tokens.len() <= PANE_METADATA_MAX_TOKENS);
        for k in meta.tokens.keys() {
            assert!(is_valid_herdr_token_key(k), "invalid key {k}");
        }
        assert_eq!(
            meta.tokens.get(TOKEN_QM_TASK).and_then(Option::as_deref),
            Some("t-abc123")
        );
        assert_eq!(
            meta.tokens.get(TOKEN_QM_REPO).and_then(Option::as_deref),
            Some("herdr-quartermaster")
        );
        assert_eq!(
            meta.tokens.get(TOKEN_QM_STATUS).and_then(Option::as_deref),
            Some("in_progress")
        );
        assert_eq!(
            meta.tokens.get(TOKEN_QM_MODE).and_then(Option::as_deref),
            Some("work")
        );
        assert_eq!(
            meta.tokens.get(TOKEN_QM_STATE).and_then(Option::as_deref),
            Some("in progress")
        );
        let qm_title = meta
            .tokens
            .get(TOKEN_QM_TITLE)
            .and_then(Option::as_deref)
            .expect("qm_title");
        assert!(qm_title.chars().count() <= PANE_METADATA_TOKEN_TITLE_MAX_CHARS);
        assert!(qm_title.ends_with('…'));
    }

    #[test]
    fn emits_null_tokens_when_repo_or_mode_absent_and_formats_all_states() {
        let needs = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-111aaa",
            title: "Check alert",
            status: "needs_me",
            repo: None,
            mode: None,
            is_held: true,
            review_round: None,
            display_agent: None,
        });
        assert_eq!(needs.tokens.get(TOKEN_QM_REPO), Some(&None));
        assert_eq!(needs.tokens.get(TOKEN_QM_MODE), Some(&None));
        assert_eq!(
            needs.tokens.get(TOKEN_QM_STATE).and_then(Option::as_deref),
            Some("needs you")
        );
        assert_eq!(needs.display_agent.as_deref(), Some("t-111aaa"));

        let held = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-222bbb",
            title: "Held work",
            status: "in_progress",
            repo: Some("backend"),
            mode: Some(DispatchMode::Work),
            is_held: true,
            review_round: None,
            display_agent: None,
        });
        assert_eq!(
            held.tokens.get(TOKEN_QM_STATE).and_then(Option::as_deref),
            Some("held")
        );

        let verify = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-333ccc",
            title: "Verify PR",
            status: "in_progress",
            repo: Some("mcp-mux"),
            mode: Some(DispatchMode::Verify),
            is_held: false,
            review_round: Some(2),
            display_agent: Some("rev-t-333ccc-r2"),
        });
        assert_eq!(
            verify.tokens.get(TOKEN_QM_STATE).and_then(Option::as_deref),
            Some("review r2")
        );
        assert_eq!(verify.title.as_deref(), Some("rev r2 t-333ccc · Verify PR"));
        assert_eq!(verify.display_agent.as_deref(), Some("rev-t-333ccc-r2"));

        let closed = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-444ddd",
            title: "Finished",
            status: "closed",
            repo: Some("mcp-mux"),
            mode: Some(DispatchMode::Verify),
            is_held: true,
            review_round: Some(1),
            display_agent: None,
        });
        assert_eq!(
            closed.tokens.get(TOKEN_QM_STATE).and_then(Option::as_deref),
            Some("closed")
        );

        let blocked = build_pane_metadata(&PaneMetadataInput {
            task_id: "t-555eee",
            title: "Blocked task",
            status: "blocked",
            repo: None,
            mode: Some(DispatchMode::Work),
            is_held: false,
            review_round: None,
            display_agent: None,
        });
        assert_eq!(
            blocked
                .tokens
                .get(TOKEN_QM_STATE)
                .and_then(Option::as_deref),
            Some("blocked")
        );
    }

    #[test]
    fn parses_task_identity_from_agent_names_without_false_positives() {
        assert_eq!(
            parse_task_id_from_agent_name("t-id3pr0"),
            Some(ParsedAgentTaskIdentity {
                task_id: "t-id3pr0".to_string(),
                mode: DispatchMode::Work,
                review_round: None,
            })
        );
        assert_eq!(
            parse_task_id_from_agent_name("rev-t-id3pr0-r3"),
            Some(ParsedAgentTaskIdentity {
                task_id: "t-id3pr0".to_string(),
                mode: DispatchMode::Verify,
                review_round: Some(3),
            })
        );
        assert_eq!(parse_task_id_from_agent_name("qm-phase2-lifecycle"), None);
        assert_eq!(parse_task_id_from_agent_name("qm-gauge-t-id3pr0"), None);
        assert_eq!(parse_task_id_from_agent_name("pd-q11m4sw3rt28pj"), None);
        assert_eq!(parse_task_id_from_agent_name("rev-t-id3pr0-r0"), None);
        assert_eq!(parse_task_id_from_agent_name(""), None);
    }
}
