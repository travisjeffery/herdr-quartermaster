//! GitHub connector (`gh` CLI: PR comment, PR review, PR merge with exact
//! `head_sha` verification) and read-only `SendUncertain` verification.
//!
//! Uses an injectable [`CommandRunner`] so unit and integration tests never
//! invoke real `gh` writes.

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use qm_core::{is_valid_head_sha, DraftAction, DraftConnector};
use serde_json::{json, Value};

use crate::connectors::{
    CommandRunner, ConnectorDeliveryOutcome, ConnectorVerifyOutcome, ExternalConnector,
    TokioCommandRunner,
};
use crate::runner::redact_secrets;

/// Configuration for [`GithubConnector`].
#[derive(Debug, Clone)]
pub struct GithubConnectorConfig {
    pub gh_bin: String,
    pub dry_run: bool,
    pub timeout: Duration,
}

impl Default for GithubConnectorConfig {
    fn default() -> Self {
        Self {
            gh_bin: "gh".to_string(),
            dry_run: false,
            timeout: Duration::from_secs(30),
        }
    }
}

/// GitHub connector executing approved PR comments, reviews, and merges via `gh`.
#[derive(Clone)]
pub struct GithubConnector {
    config: GithubConnectorConfig,
    runner: Arc<dyn CommandRunner>,
}

impl GithubConnector {
    pub fn new(config: GithubConnectorConfig) -> Self {
        Self {
            config,
            runner: Arc::new(TokioCommandRunner),
        }
    }

    pub fn with_runner(config: GithubConnectorConfig, runner: Arc<dyn CommandRunner>) -> Self {
        Self { config, runner }
    }

    fn build_execute_argv(draft: &DraftAction) -> Result<(Vec<String>, String), String> {
        let repo = draft
            .payload_json
            .get("repo")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| {
                "github draft payload missing non-empty `repo` (owner/name)".to_string()
            })?;
        let pr_num = draft
            .payload_json
            .get("pr")
            .or_else(|| draft.payload_json.get("number"))
            .and_then(|v| {
                v.as_u64()
                    .map(|n| n.to_string())
                    .or_else(|| v.as_str().map(|s| s.trim().to_string()))
            })
            .filter(|s| !s.is_empty())
            .ok_or_else(|| "github draft payload missing `pr` number".to_string())?;

        match draft.action_kind.as_str() {
            "pr_comment" | "issue_comment" => {
                let body = draft
                    .payload_json
                    .get("body")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .ok_or_else(|| "github pr_comment payload missing `body`".to_string())?;
                Ok((
                    vec![
                        "pr".into(),
                        "comment".into(),
                        pr_num.clone(),
                        "--repo".into(),
                        repo.into(),
                        "--body".into(),
                        body.into(),
                    ],
                    format!("github:{repo}#{pr_num}:comment"),
                ))
            }
            "pr_review" => {
                let event = draft
                    .payload_json
                    .get("event")
                    .and_then(Value::as_str)
                    .unwrap_or("comment")
                    .trim()
                    .to_ascii_lowercase();
                let flag = match event.as_str() {
                    "approve" => "--approve",
                    "request_changes" | "request-changes" => "--request-changes",
                    _ => "--comment",
                };
                let body = draft
                    .payload_json
                    .get("body")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .trim();
                let mut argv = vec![
                    "pr".into(),
                    "review".into(),
                    pr_num.clone(),
                    "--repo".into(),
                    repo.into(),
                    flag.into(),
                ];
                if !body.is_empty() {
                    argv.push("--body".into());
                    argv.push(body.into());
                }
                Ok((argv, format!("github:{repo}#{pr_num}:review:{event}")))
            }
            "pr_merge" | "merge_pr" => {
                // Section 5.3: PR merge requires exact `head_sha` match!
                let head_sha = draft
                    .payload_json
                    .get("head_sha")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| is_valid_head_sha(s))
                    .ok_or_else(|| {
                        "github pr_merge requires valid 40-hex `head_sha` for --match-head-commit"
                            .to_string()
                    })?;
                let method = draft
                    .payload_json
                    .get("method")
                    .and_then(Value::as_str)
                    .unwrap_or("squash")
                    .trim()
                    .to_ascii_lowercase();
                let method_flag = match method.as_str() {
                    "merge" => "--merge",
                    "rebase" => "--rebase",
                    _ => "--squash",
                };
                let argv = vec![
                    "pr".into(),
                    "merge".into(),
                    pr_num.clone(),
                    "--repo".into(),
                    repo.into(),
                    method_flag.into(),
                    "--match-head-commit".into(),
                    head_sha.into(),
                ];
                Ok((argv, format!("github:{repo}#{pr_num}:merge:{head_sha}")))
            }
            other => Err(format!("unsupported github draft action_kind {other:?}")),
        }
    }
}

#[async_trait]
impl ExternalConnector for GithubConnector {
    fn connector_kind(&self) -> DraftConnector {
        DraftConnector::Github
    }

    async fn execute_approved(&self, draft: &DraftAction) -> ConnectorDeliveryOutcome {
        let (argv, id_hint) = match Self::build_execute_argv(draft) {
            Ok(v) => v,
            Err(msg) => {
                return ConnectorDeliveryOutcome::DefiniteFailure {
                    message: msg,
                    retryable_after_edit: true,
                };
            }
        };

        if self.config.dry_run {
            return ConnectorDeliveryOutcome::Delivered {
                external_id: format!("dry-run:{id_hint}"),
                external_url: None,
                summary: format!("dry-run gh {}", argv.join(" ")),
                raw_response: json!({ "dry_run": true, "argv": argv }),
            };
        }

        match self
            .runner
            .run(&self.config.gh_bin, &argv, self.config.timeout)
            .await
        {
            Err(err) => ConnectorDeliveryOutcome::AmbiguousFailure {
                message: redact_secrets(&err),
            },
            Ok(out) if out.timed_out => ConnectorDeliveryOutcome::AmbiguousFailure {
                message: redact_secrets(&out.stderr),
            },
            Ok(out) if out.status_code == 0 => {
                let trimmed = out.stdout.trim();
                let url = trimmed
                    .lines()
                    .find(|l| l.starts_with("https://"))
                    .map(|s| s.trim().to_string());
                ConnectorDeliveryOutcome::Delivered {
                    external_id: id_hint,
                    external_url: url,
                    summary: format!("gh {} succeeded", draft.action_kind),
                    raw_response: json!({
                        "stdout": redact_secrets(trimmed),
                        "exit_code": out.status_code,
                    }),
                }
            }
            Ok(out) => {
                let stderr_lower = out.stderr.to_ascii_lowercase();
                // Deterministic pre-delivery validation failures vs ambiguous 5xx/network errors.
                let is_definite = stderr_lower.contains("not found")
                    || stderr_lower.contains("404")
                    || stderr_lower.contains("422")
                    || stderr_lower.contains("403")
                    || stderr_lower.contains("401")
                    || stderr_lower.contains("head branch was modified")
                    || stderr_lower.contains("not mergeable")
                    || stderr_lower.contains("required");
                if is_definite {
                    ConnectorDeliveryOutcome::DefiniteFailure {
                        message: redact_secrets(out.stderr.trim()),
                        retryable_after_edit: true,
                    }
                } else {
                    ConnectorDeliveryOutcome::AmbiguousFailure {
                        message: redact_secrets(out.stderr.trim()),
                    }
                }
            }
        }
    }

    async fn verify_delivery(&self, draft: &DraftAction) -> ConnectorVerifyOutcome {
        let Some(repo) = draft.payload_json.get("repo").and_then(Value::as_str) else {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload missing repo".into(),
            };
        };
        let Some(pr_num) = draft
            .payload_json
            .get("pr")
            .or_else(|| draft.payload_json.get("number"))
            .and_then(|v| {
                v.as_u64()
                    .map(|n| n.to_string())
                    .or_else(|| v.as_str().map(ToString::to_string))
            })
        else {
            return ConnectorVerifyOutcome::StillUncertain {
                detail: "draft payload missing pr number".into(),
            };
        };

        let fields = match draft.action_kind.as_str() {
            "pr_merge" | "merge_pr" => "state,mergedAt,mergeCommit,url",
            "pr_review" => "reviews,url",
            _ => "comments,url",
        };
        let argv = vec![
            "pr".into(),
            "view".into(),
            pr_num.clone(),
            "--repo".into(),
            repo.into(),
            "--json".into(),
            fields.into(),
        ];

        match self
            .runner
            .run(&self.config.gh_bin, &argv, self.config.timeout)
            .await
        {
            Ok(out) if !out.timed_out && out.status_code == 0 => {
                let parsed: Value = match serde_json::from_str::<Value>(out.stdout.trim()) {
                    Ok(v) if v.is_object() => v,
                    _ => {
                        return ConnectorVerifyOutcome::StillUncertain {
                            detail: format!(
                                "gh pr view returned empty or unparseable JSON for {repo}#{pr_num}"
                            ),
                        };
                    }
                };
                if parsed.get("error").is_some() || parsed.get("errors").is_some() {
                    return ConnectorVerifyOutcome::StillUncertain {
                        detail: format!(
                            "gh pr view returned error payload inside exit-0 JSON for {repo}#{pr_num}"
                        ),
                    };
                }
                let url = parsed
                    .get("url")
                    .and_then(Value::as_str)
                    .map(ToString::to_string);
                match draft.action_kind.as_str() {
                    "pr_merge" | "merge_pr" => {
                        let Some(state) = parsed
                            .get("state")
                            .and_then(Value::as_str)
                            .map(str::trim)
                            .filter(|s| !s.is_empty())
                        else {
                            return ConnectorVerifyOutcome::StillUncertain {
                                detail: format!(
                                    "gh pr view response missing `state` for {repo}#{pr_num}"
                                ),
                            };
                        };
                        if state.eq_ignore_ascii_case("MERGED") {
                            let oid = parsed
                                .get("mergeCommit")
                                .and_then(|m| m.get("oid"))
                                .and_then(Value::as_str)
                                .unwrap_or("merged")
                                .to_string();
                            ConnectorVerifyOutcome::ConfirmedSent {
                                external_id: oid,
                                external_url: url,
                                summary: format!("verified {repo}#{pr_num} is MERGED"),
                                raw_response: parsed,
                            }
                        } else if (state.eq_ignore_ascii_case("OPEN")
                            || state.eq_ignore_ascii_case("CLOSED"))
                            && parsed.get("mergedAt").is_none_or(Value::is_null)
                        {
                            ConnectorVerifyOutcome::ConfirmedNotSent {
                                detail: format!(
                                    "verified {repo}#{pr_num} state is {state} with no mergedAt"
                                ),
                            }
                        } else {
                            ConnectorVerifyOutcome::StillUncertain {
                                detail: format!(
                                    "unexpected PR merge state {state:?} for {repo}#{pr_num}"
                                ),
                            }
                        }
                    }
                    kind => {
                        let body = draft
                            .payload_json
                            .get("body")
                            .and_then(Value::as_str)
                            .map(str::trim)
                            .unwrap_or("");
                        if body.is_empty() {
                            return ConnectorVerifyOutcome::StillUncertain {
                                detail: format!(
                                    "draft payload lacks non-empty `body` to verify {kind} on {repo}#{pr_num}"
                                ),
                            };
                        }
                        let list_key = if kind == "pr_review" {
                            "reviews"
                        } else {
                            "comments"
                        };
                        let Some(items) = parsed.get(list_key).and_then(Value::as_array) else {
                            return ConnectorVerifyOutcome::StillUncertain {
                                detail: format!(
                                    "gh pr view response missing `{list_key}` array for {repo}#{pr_num}"
                                ),
                            };
                        };
                        if let Some(matched) = items.iter().find(|item| {
                            item.get("body")
                                .and_then(Value::as_str)
                                .is_some_and(|b| b.contains(body))
                        }) {
                            let item_id = matched
                                .get("id")
                                .and_then(Value::as_str)
                                .map(ToString::to_string)
                                .unwrap_or_else(|| format!("github:{repo}#{pr_num}:verified"));
                            let item_url = matched
                                .get("url")
                                .and_then(Value::as_str)
                                .map(ToString::to_string)
                                .or(url);
                            return ConnectorVerifyOutcome::ConfirmedSent {
                                external_id: item_id,
                                external_url: item_url,
                                summary: format!(
                                    "verified comment/review present on {repo}#{pr_num}"
                                ),
                                raw_response: parsed,
                            };
                        }

                        // Conservative absence check: GitHub GraphQL connections cap at 100
                        // items per page; if we hit 100 or see explicit truncation, do NOT
                        // assume absence.
                        let truncated = parsed
                            .get("has_more")
                            .and_then(Value::as_bool)
                            .unwrap_or(false)
                            || parsed
                                .get("pageInfo")
                                .and_then(|pi| pi.get("hasNextPage"))
                                .and_then(Value::as_bool)
                                .unwrap_or(false)
                            || items.len() >= 100;
                        if truncated {
                            ConnectorVerifyOutcome::StillUncertain {
                                detail: format!(
                                    "{list_key} list on {repo}#{pr_num} may be truncated (len={}); cannot prove absence",
                                    items.len()
                                ),
                            }
                        } else {
                            ConnectorVerifyOutcome::ConfirmedNotSent {
                                detail: format!(
                                    "verified expected body absent across complete {list_key} list (len={}) on {repo}#{pr_num}",
                                    items.len()
                                ),
                            }
                        }
                    }
                }
            }
            Ok(out) => ConnectorVerifyOutcome::StillUncertain {
                detail: format!("gh pr view failed: {}", redact_secrets(out.stderr.trim())),
            },
            Err(e) => ConnectorVerifyOutcome::StillUncertain {
                detail: redact_secrets(&e),
            },
        }
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Mutex;

    use qm_core::{DraftState, PolicyClass};

    use super::*;
    use crate::connectors::CommandOutput;

    struct FakeRunner {
        calls: Mutex<Vec<(String, Vec<String>)>>,
        reply: CommandOutput,
    }

    #[async_trait]
    impl CommandRunner for FakeRunner {
        async fn run(
            &self,
            program: &str,
            args: &[String],
            _timeout: Duration,
        ) -> Result<CommandOutput, String> {
            self.calls
                .lock()
                .unwrap()
                .push((program.to_string(), args.to_vec()));
            Ok(self.reply.clone())
        }
    }

    fn sample_github_draft(action_kind: &str, payload: Value) -> DraftAction {
        DraftAction {
            draft_id: "drf-0123456789ab".into(),
            connector: DraftConnector::Github,
            action_kind: action_kind.into(),
            risk_class: PolicyClass::Class7,
            state: DraftState::Sending,
            revision: 1,
            target_summary: "o/r#42".into(),
            payload_json: payload,
            payload_sha256: "a".repeat(64),
            rationale: "ship".into(),
            source_turn_id: None,
            task_id: None,
            approved_by: "travis".into(),
            approved_via: "webauthn".into(),
            approved_digest: "a".repeat(64),
            approved_at: Some("2026-12-26T00:00:00Z".into()),
            webauthn_challenge_id: "chl-1".into(),
            send_fencing: 1,
            attempt_started_at: Some("2026-12-26T00:00:01Z".into()),
            delivery_artifact_id: None,
            error_detail: String::new(),
            expires_at: "2026-12-29T00:00:00Z".into(),
            created_at: "2026-12-26T00:00:00Z".into(),
            updated_at: "2026-12-26T00:00:01Z".into(),
        }
    }

    #[tokio::test]
    async fn github_pr_merge_requires_valid_head_sha_and_passes_match_head_commit() {
        let runner = Arc::new(FakeRunner {
            calls: Mutex::new(Vec::new()),
            reply: CommandOutput {
                status_code: 0,
                stdout: "https://github.com/o/r/pull/42\n".into(),
                stderr: String::new(),
                timed_out: false,
            },
        });
        let conn = GithubConnector::with_runner(GithubConnectorConfig::default(), runner.clone());

        // Missing head_sha -> DefiniteFailure without spawning gh.
        let bad = sample_github_draft("pr_merge", json!({ "repo": "o/r", "pr": 42 }));
        let res = conn.execute_approved(&bad).await;
        assert!(matches!(
            res,
            ConnectorDeliveryOutcome::DefiniteFailure { .. }
        ));
        assert!(runner.calls.lock().unwrap().is_empty());

        // Valid 40-hex head_sha -> calls `gh pr merge ... --match-head-commit <sha>`.
        let sha = "b".repeat(40);
        let good = sample_github_draft(
            "pr_merge",
            json!({ "repo": "o/r", "pr": 42, "head_sha": sha, "method": "squash" }),
        );
        let ok = conn.execute_approved(&good).await;
        assert!(matches!(ok, ConnectorDeliveryOutcome::Delivered { .. }));
        let calls = runner.calls.lock().unwrap();
        assert_eq!(calls.len(), 1);
        assert!(calls[0].1.contains(&"--match-head-commit".to_string()));
        assert!(calls[0].1.contains(&sha));
    }

    #[tokio::test]
    async fn github_verify_delivery_found_proven_absent_and_inconclusive() {
        // 1. PR merge: MERGED -> ConfirmedSent.
        let merge_draft = sample_github_draft(
            "pr_merge",
            json!({ "repo": "o/r", "pr": 42, "head_sha": "b".repeat(40) }),
        );
        let conn_merged = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: r#"{"state":"MERGED","mergedAt":"2026-12-26T00:00:05Z","mergeCommit":{"oid":"abc123"},"url":"https://github.com/o/r/pull/42"}"#.into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_merged.verify_delivery(&merge_draft).await,
            ConnectorVerifyOutcome::ConfirmedSent { ref external_id, .. } if external_id == "abc123"
        ));

        // 2. PR merge: OPEN with null mergedAt -> ConfirmedNotSent.
        let conn_open = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout:
                        r#"{"state":"OPEN","mergedAt":null,"url":"https://github.com/o/r/pull/42"}"#
                            .into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_open.verify_delivery(&merge_draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        // 3. PR merge: empty / unparseable / missing state -> StillUncertain.
        for bad in ["", "not-json", "{}", r#"{"error":"rate limit"}"#] {
            let conn_bad = GithubConnector::with_runner(
                GithubConnectorConfig::default(),
                Arc::new(FakeRunner {
                    calls: Mutex::new(Vec::new()),
                    reply: CommandOutput {
                        status_code: 0,
                        stdout: bad.into(),
                        stderr: String::new(),
                        timed_out: false,
                    },
                }),
            );
            assert!(matches!(
                conn_bad.verify_delivery(&merge_draft).await,
                ConnectorVerifyOutcome::StillUncertain { .. }
            ));
        }

        // 4. PR comment: found -> ConfirmedSent; complete <100 -> ConfirmedNotSent;
        //    truncated >=100 or missing array or unparseable -> StillUncertain.
        let comment_draft = sample_github_draft(
            "pr_comment",
            json!({ "repo": "o/r", "pr": 42, "body": "LGTM ship it" }),
        );
        let conn_found = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: r#"{"url":"https://github.com/o/r/pull/42","comments":[{"id":"IC_1","body":"LGTM ship it"}]}"#.into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_found.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::ConfirmedSent { ref external_id, .. } if external_id == "IC_1"
        ));

        let conn_absent = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: r#"{"url":"https://github.com/o/r/pull/42","comments":[{"id":"IC_0","body":"unrelated"}]}"#.into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_absent.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::ConfirmedNotSent { .. }
        ));

        let hundred: Vec<Value> = (0..100)
            .map(|i| json!({ "id": format!("IC_{i}"), "body": format!("other {i}") }))
            .collect();
        let conn_truncated = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: json!({ "url": "https://github.com/o/r/pull/42", "comments": hundred })
                        .to_string(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_truncated.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));

        let conn_missing_key = GithubConnector::with_runner(
            GithubConnectorConfig::default(),
            Arc::new(FakeRunner {
                calls: Mutex::new(Vec::new()),
                reply: CommandOutput {
                    status_code: 0,
                    stdout: r#"{"url":"https://github.com/o/r/pull/42"}"#.into(),
                    stderr: String::new(),
                    timed_out: false,
                },
            }),
        );
        assert!(matches!(
            conn_missing_key.verify_delivery(&comment_draft).await,
            ConnectorVerifyOutcome::StillUncertain { .. }
        ));
    }
}
