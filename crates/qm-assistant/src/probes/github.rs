//! Strictly read-only GitHub watch probes (`gh-pr`, `gh-run`, `gh-release`)
//! via injectable [`CommandRunner`]. Never executes mutating `gh` subcommands.

use std::sync::Arc;
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use qm_core::{ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};

use crate::connectors::{CommandRunner, TokioCommandRunner};
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

const DEFAULT_GH_PROBE_TIMEOUT: Duration = Duration::from_secs(15);

/// Read-only `gh_pr` probe (`gh pr view <pr> --repo <owner/repo> --json ...`).
///
/// Detects:
/// - Target state match (e.g. `expect_state: "MERGED"` or `"CLOSED"`),
/// - Target review decision (e.g. `expect_review_decision: "APPROVED"`),
/// - Target CI rollup passing (`expect_checks_pass: true`),
/// - Or any new comment / state / review / head SHA change vs `cursor_json`.
#[derive(Clone)]
pub struct GhPrProbe {
    gh_bin: String,
    timeout: Duration,
    runner: Arc<dyn CommandRunner>,
}

impl GhPrProbe {
    pub fn new(gh_bin: impl Into<String>) -> Self {
        Self::with_runner(gh_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(gh_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self {
            gh_bin: gh_bin.into(),
            timeout: DEFAULT_GH_PROBE_TIMEOUT,
            runner,
        }
    }
}

#[async_trait]
impl WatchProbe for GhPrProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::GhPr
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(repo) = watch
            .probe_spec_json
            .get("repo")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "gh_pr spec missing `repo` (owner/name)".into(),
            };
        };
        let Some(pr) = watch
            .probe_spec_json
            .get("pr")
            .or_else(|| watch.probe_spec_json.get("number"))
            .and_then(|v| {
                v.as_u64()
                    .map(|n| n.to_string())
                    .or_else(|| v.as_str().map(|s| s.trim().to_string()))
            })
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "gh_pr spec missing `pr` number".into(),
            };
        };

        let argv = vec![
            "pr".into(),
            "view".into(),
            pr.clone(),
            "--repo".into(),
            repo.into(),
            "--json".into(),
            "state,reviewDecision,mergeable,headRefOid,statusCheckRollup,comments,title,url".into(),
        ];
        let out = match self.runner.run(&self.gh_bin, &argv, self.timeout).await {
            Ok(o) if !o.timed_out && o.status_code == 0 => o,
            Ok(o) => {
                return ProbeResult::Error {
                    message: format!("gh pr view failed: {}", redact_secrets(o.stderr.trim())),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let parsed: Value = match serde_json::from_str::<Value>(out.stdout.trim()) {
            Ok(v) if v.is_object() => v,
            _ => {
                return ProbeResult::Error {
                    message: format!("gh pr view returned invalid JSON for {repo}#{pr}"),
                };
            }
        };

        let state = parsed
            .get("state")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let review_decision = parsed
            .get("reviewDecision")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let head_oid = parsed
            .get("headRefOid")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let comments = parsed
            .get("comments")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let comment_count = comments.len();
        let checks = parsed
            .get("statusCheckRollup")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let checks_all_pass = !checks.is_empty()
            && checks.iter().all(|c| {
                let concl = c
                    .get("conclusion")
                    .or_else(|| c.get("state"))
                    .and_then(Value::as_str)
                    .unwrap_or("");
                concl.eq_ignore_ascii_case("SUCCESS") || concl.eq_ignore_ascii_case("NEUTRAL")
            });

        let next_cursor = json!({
            "state": state,
            "review_decision": review_decision,
            "head_oid": head_oid,
            "comment_count": comment_count,
            "checks_all_pass": checks_all_pass,
        });

        let expect_state = watch
            .probe_spec_json
            .get("expect_state")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let expect_review = watch
            .probe_spec_json
            .get("expect_review_decision")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let expect_checks_pass = watch
            .probe_spec_json
            .get("expect_checks_pass")
            .and_then(Value::as_bool)
            .unwrap_or(false);

        let mut reasons = Vec::new();
        let has_explicit_predicate =
            expect_state.is_some() || expect_review.is_some() || expect_checks_pass;

        if let Some(es) = expect_state {
            if state.eq_ignore_ascii_case(es) {
                reasons.push(format!("state={state}"));
            }
        }
        if let Some(er) = expect_review {
            if review_decision.eq_ignore_ascii_case(er) {
                reasons.push(format!("reviewDecision={review_decision}"));
            }
        }
        if expect_checks_pass && checks_all_pass {
            reasons.push("all CI checks passed".into());
        }

        let prev_comment_count = watch
            .cursor_json
            .get("comment_count")
            .and_then(Value::as_u64)
            .map(|n| n as usize);
        let prev_state = watch.cursor_json.get("state").and_then(Value::as_str);
        let prev_review = watch
            .cursor_json
            .get("review_decision")
            .and_then(Value::as_str);

        if !has_explicit_predicate {
            // Change-detection mode against cursor_json.
            if let Some(ps) = prev_state {
                if ps != state {
                    reasons.push(format!("state changed {ps} -> {state}"));
                }
            }
            if let Some(pr_rev) = prev_review {
                if pr_rev != review_decision && !review_decision.is_empty() {
                    reasons.push(format!("review changed {pr_rev} -> {review_decision}"));
                }
            }
            if let Some(pc) = prev_comment_count {
                if comment_count > pc {
                    reasons.push(format!("{} new comment(s)", comment_count - pc));
                }
            }
        }

        let evidence = json!({
            "repo": repo,
            "pr": pr,
            "state": state,
            "review_decision": review_decision,
            "head_oid": head_oid,
            "comment_count": comment_count,
            "checks_all_pass": checks_all_pass,
            "url": parsed.get("url").cloned().unwrap_or(Value::Null),
        });

        if reasons.is_empty() {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("PR {repo}#{pr} unchanged (state={state})"),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        let mut envelopes = Vec::new();
        let title = parsed
            .get("title")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        envelopes.push(ExternalIngressEnvelope {
            source: "github_pr".into(),
            item_id: format!("{repo}#{pr}"),
            author: String::new(),
            timestamp: String::new(),
            content: format!("PR {repo}#{pr}: {title} ({})", reasons.join(", ")),
        });
        let start_idx = prev_comment_count.unwrap_or(comments.len().saturating_sub(3));
        for c in comments.iter().skip(start_idx).take(5) {
            let cid = c.get("id").and_then(Value::as_str).unwrap_or("comment");
            let author = c
                .get("author")
                .and_then(|a| a.get("login"))
                .and_then(Value::as_str)
                .unwrap_or("");
            let body = c.get("body").and_then(Value::as_str).unwrap_or("");
            let created = c.get("createdAt").and_then(Value::as_str).unwrap_or("");
            envelopes.push(ExternalIngressEnvelope {
                source: "github_comment".into(),
                item_id: format!("{repo}#{pr}:{cid}"),
                author: author.to_string(),
                timestamp: created.to_string(),
                content: redact_secrets(body),
            });
        }

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("PR {repo}#{pr}: {}", reasons.join(", ")),
            evidence_json: evidence,
            ingress_envelopes: envelopes,
            next_check_override_secs: None,
        }
    }
}

/// Read-only `gh_run` probe (`gh run view <run_id>` or `gh run list --repo ...`).
#[derive(Clone)]
pub struct GhRunProbe {
    gh_bin: String,
    timeout: Duration,
    runner: Arc<dyn CommandRunner>,
}

impl GhRunProbe {
    pub fn new(gh_bin: impl Into<String>) -> Self {
        Self::with_runner(gh_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(gh_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self {
            gh_bin: gh_bin.into(),
            timeout: DEFAULT_GH_PROBE_TIMEOUT,
            runner,
        }
    }
}

#[async_trait]
impl WatchProbe for GhRunProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::GhRun
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(repo) = watch
            .probe_spec_json
            .get("repo")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "gh_run spec missing `repo`".into(),
            };
        };

        let run_id = watch
            .probe_spec_json
            .get("run_id")
            .and_then(|v| {
                v.as_u64()
                    .map(|n| n.to_string())
                    .or_else(|| v.as_str().map(|s| s.trim().to_string()))
            })
            .filter(|s| !s.is_empty());

        let argv = if let Some(ref rid) = run_id {
            vec![
                "run".into(),
                "view".into(),
                rid.clone(),
                "--repo".into(),
                repo.into(),
                "--json".into(),
                "databaseId,status,conclusion,name,headBranch,url".into(),
            ]
        } else {
            let mut v = vec![
                "run".into(),
                "list".into(),
                "--repo".into(),
                repo.into(),
                "--limit".into(),
                "1".into(),
                "--json".into(),
                "databaseId,status,conclusion,name,headBranch,url".into(),
            ];
            if let Some(branch) = watch
                .probe_spec_json
                .get("branch")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                v.push("--branch".into());
                v.push(branch.into());
            }
            if let Some(wf) = watch
                .probe_spec_json
                .get("workflow")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                v.push("--workflow".into());
                v.push(wf.into());
            }
            v
        };

        let out = match self.runner.run(&self.gh_bin, &argv, self.timeout).await {
            Ok(o) if !o.timed_out && o.status_code == 0 => o,
            Ok(o) => {
                return ProbeResult::Error {
                    message: format!("gh run failed: {}", redact_secrets(o.stderr.trim())),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let parsed: Value = match serde_json::from_str::<Value>(out.stdout.trim()) {
            Ok(v) => v,
            Err(_) => {
                return ProbeResult::Error {
                    message: format!("gh run returned invalid JSON for {repo}"),
                };
            }
        };

        let item = if let Some(arr) = parsed.as_array() {
            let Some(first) = arr.first() else {
                return ProbeResult::NotMet {
                    next_cursor: watch.cursor_json.clone(),
                    summary: format!("no workflow runs found for {repo}"),
                    evidence_json: json!({ "repo": repo, "runs": 0 }),
                    next_check_override_secs: None,
                };
            };
            first.clone()
        } else {
            parsed
        };

        let db_id = item
            .get("databaseId")
            .and_then(Value::as_u64)
            .map(|n| n.to_string())
            .or(run_id)
            .unwrap_or_default();
        let status = item
            .get("status")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let conclusion = item
            .get("conclusion")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let name = item
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or("workflow")
            .to_string();

        let next_cursor = json!({
            "run_id": db_id,
            "status": status,
            "conclusion": conclusion,
        });
        let evidence = json!({
            "repo": repo,
            "run_id": db_id,
            "name": name,
            "status": status,
            "conclusion": conclusion,
            "url": item.get("url").cloned().unwrap_or(Value::Null),
        });

        let expect_conclusion = watch
            .probe_spec_json
            .get("expect_conclusion")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());

        let is_completed = status.eq_ignore_ascii_case("completed");
        let prev_run_id = watch.cursor_json.get("run_id").and_then(Value::as_str);
        let prev_status = watch.cursor_json.get("status").and_then(Value::as_str);
        let already_triggered_same = prev_run_id == Some(db_id.as_str())
            && prev_status.is_some_and(|s| s.eq_ignore_ascii_case("completed"));

        let matched = if let Some(ec) = expect_conclusion {
            is_completed && conclusion.eq_ignore_ascii_case(ec) && !already_triggered_same
        } else {
            is_completed && !already_triggered_same
        };

        if !matched {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("run {repo}:{db_id} status={status} conclusion={conclusion}"),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        let envelope = ExternalIngressEnvelope {
            source: "github_run".into(),
            item_id: format!("{repo}:{db_id}"),
            author: String::new(),
            timestamp: String::new(),
            content: format!("Workflow {name} on {repo} completed with conclusion={conclusion}"),
        };

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("run {repo}:{db_id} completed ({conclusion})"),
            evidence_json: evidence,
            ingress_envelopes: vec![envelope],
            next_check_override_secs: None,
        }
    }
}

/// Read-only `gh_release` probe (`gh release list --repo <owner/repo> --limit 1 --json ...`).
#[derive(Clone)]
pub struct GhReleaseProbe {
    gh_bin: String,
    timeout: Duration,
    runner: Arc<dyn CommandRunner>,
}

impl GhReleaseProbe {
    pub fn new(gh_bin: impl Into<String>) -> Self {
        Self::with_runner(gh_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(gh_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self {
            gh_bin: gh_bin.into(),
            timeout: DEFAULT_GH_PROBE_TIMEOUT,
            runner,
        }
    }
}

#[async_trait]
impl WatchProbe for GhReleaseProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::GhRelease
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(repo) = watch
            .probe_spec_json
            .get("repo")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "gh_release spec missing `repo`".into(),
            };
        };

        let argv = vec![
            "release".into(),
            "list".into(),
            "--repo".into(),
            repo.into(),
            "--limit".into(),
            "1".into(),
            "--json".into(),
            "tagName,name,publishedAt,isPrerelease,isDraft".into(),
        ];
        let out = match self.runner.run(&self.gh_bin, &argv, self.timeout).await {
            Ok(o) if !o.timed_out && o.status_code == 0 => o,
            Ok(o) => {
                return ProbeResult::Error {
                    message: format!(
                        "gh release list failed: {}",
                        redact_secrets(o.stderr.trim())
                    ),
                };
            }
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let releases: Vec<Value> = match serde_json::from_str(out.stdout.trim()) {
            Ok(v) => v,
            Err(_) => {
                return ProbeResult::Error {
                    message: format!("gh release list returned invalid JSON for {repo}"),
                };
            }
        };
        let Some(latest) = releases.first() else {
            return ProbeResult::NotMet {
                next_cursor: watch.cursor_json.clone(),
                summary: format!("no releases on {repo}"),
                evidence_json: json!({ "repo": repo, "releases": 0 }),
                next_check_override_secs: None,
            };
        };

        let tag = latest
            .get("tagName")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        let name = latest
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or(&tag)
            .to_string();
        let published = latest
            .get("publishedAt")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();

        let next_cursor = json!({ "last_tag": tag });
        let evidence = json!({
            "repo": repo,
            "tag": tag,
            "name": name,
            "published_at": published,
        });

        let prev_tag = watch.cursor_json.get("last_tag").and_then(Value::as_str);
        let expect_tag = watch
            .probe_spec_json
            .get("expect_tag")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());

        let triggered = if let Some(et) = expect_tag {
            tag == et && prev_tag != Some(tag.as_str())
        } else {
            prev_tag.is_some_and(|p| p != tag && !tag.is_empty())
        };

        if !triggered {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("latest release on {repo} is {tag}"),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("new release {tag} on {repo}"),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "github_release".into(),
                item_id: format!("{repo}@{tag}"),
                author: String::new(),
                timestamp: published,
                content: format!("Release {tag} ({name}) published on {repo}"),
            }],
            next_check_override_secs: None,
        }
    }
}
