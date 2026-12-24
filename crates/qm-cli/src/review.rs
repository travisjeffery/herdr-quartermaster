use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use qm_herdr::{
    ensure_agy_trusted_workspace_for_agent, start_and_deliver_prompt, HerdrBackend, HerdrError,
    OpenPaneRequest, ReadinessPolicy, RunningAgent, StartAgentRequest,
    DEFAULT_AGENT_START_TIMEOUT_MS,
};
use qm_store::{
    agent_name_for_task, is_live_worker_status, is_valid_head_sha, require_head_sha,
    resolve_repo_path, resolve_role_instructions, reviewer_agent_name_for_task, short_title,
    validate_agent_kind, DispatchMode, DispatchRetrySummary, DomainError, DoorbellOutcome,
    QmConfig, RecordDispatchInput, RequestReviewInput, RequestReviewOutcome, ReviewAskInput,
    ReviewAskResult, ReviewLoop, ReviewVerdictInput, ReviewVerdictResult, StoreError,
    TaskCleanupReport, WriteStore, DEFAULT_REVIEWER_ROLE, QM_WORKER_TASK_ENV,
};
use serde::Serialize;

use crate::cleanup::run_post_close_cleanup;
use crate::dispatch::CliError;
use crate::herdr_metadata::{
    pane_metadata_from_prime_data, pane_metadata_from_task_detail, refresh_task_panes_with_backend,
    report_pane_metadata_best_effort,
};
use crate::messages::{mark_inbox_dirty_default, ring_doorbell_for_task};
use crate::render::{render_review_dispatch_brief, ReviewDispatchBrief};

/// Request parameters for `quartermaster-rs review start <id>`.
#[derive(Debug, Clone)]
pub struct ReviewStartRequest {
    pub task_id: String,
    pub head_sha: Option<String>,
    pub pr_url: String,
    pub reviewer_role: String,
    pub reviewer_actor: Option<String>,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub max_rounds: Option<i32>,
    pub reset: bool,
    pub no_dispatch: bool,
    pub focus: bool,
    pub allow_idle_worker: bool,
    pub notes_limit: i64,
    pub requested_by: String,
}

/// Non-intervening state report for a live Herdr agent observed during review start.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ObservedAgent {
    pub name: String,
    pub agent_kind: String,
    pub status: String,
    pub workspace_id: String,
    pub pane_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cwd: Option<String>,
}

impl From<RunningAgent> for ObservedAgent {
    fn from(a: RunningAgent) -> Self {
        Self {
            name: a.name,
            agent_kind: a.agent_kind,
            status: a.status,
            workspace_id: a.workspace_id,
            pane_id: a.pane_id,
            cwd: a.cwd,
        }
    }
}

/// Outcome of `quartermaster-rs review start <id>`.
#[derive(Debug, Clone, Copy, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReviewStartOutcome {
    /// Task still has a live worker in Herdr: observed and reported cleanly
    /// without clearing, killing, reclaiming, or forcing.
    WorkerRunning,
    /// A fresh reviewing session for this task/round is already live in Herdr.
    ReviewerAlreadyRunning,
    /// This head SHA already passed review in the active cycle.
    AlreadyPassed,
    /// Review round recorded and a fresh reviewing session was dispatched in Herdr.
    Dispatched,
    /// Review round recorded without dispatching a Herdr pane (`--no-dispatch`).
    Recorded,
}

/// Structured output returned by `quartermaster-rs review start <id>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ReviewStartOutput {
    pub task_id: String,
    pub outcome: ReviewStartOutcome,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub round: Option<i32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub head_sha: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_actor: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reviewer_role: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub claimed_by: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub live_worker: Option<ObservedAgent>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub live_reviewer: Option<ObservedAgent>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub agent_kind: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub workspace_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pane_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tab_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub workdir: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub dispatch_event_id: Option<String>,
    pub focused: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub loop_state: Option<ReviewLoop>,
    #[serde(default, skip_serializing_if = "DispatchRetrySummary::is_empty")]
    pub retries: DispatchRetrySummary,
}

/// Structured output returned by `quartermaster-rs review ask <id>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ReviewAskOutput {
    pub ask: ReviewAskResult,
    pub doorbell: DoorbellOutcome,
}

/// Structured output returned by `quartermaster-rs review verdict <id>`.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct ReviewVerdictOutput {
    pub verdict: ReviewVerdictResult,
    pub doorbell: DoorbellOutcome,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cleanup: Option<TaskCleanupReport>,
}

/// Reports whether a Herdr worker status means the worker is still actively
/// running or blocked on a prompt (excludes idle/done/exited statuses so
/// automated review hand-offs can proceed after a worker finishes its turn).
pub fn is_working_or_blocked_worker_status(status: &str) -> bool {
    !matches!(
        status.trim().to_ascii_lowercase().as_str(),
        "stopped" | "failed" | "exited" | "dead" | "idle" | "done" | "completed"
    )
}

/// Orchestrates `review start <id>`:
///
/// 1. Observes whether the task's worker is still live in Herdr — if so,
///    reports `WorkerRunning` cleanly WITHOUT clearing, killing, reclaiming,
///    or forcing anything.
/// 2. Preserves the task's existing work claim (`claimed_by`) so self-review
///    checks remain intact.
/// 3. Resolves the target 40-char head SHA (explicit `--head`, worktree `HEAD`,
///    or first 40 hex chars of Phase 3's `context_digest`).
/// 4. Opens/reuses the review round in `qm.review_loops` / `qm.review_rounds`,
///    refusing self-review if the reviewer actor matches the worker actor.
/// 5. Unless `--no-dispatch`, launches a FRESH reviewing session in Herdr with
///    a distinct agent name (`rev-<task>-r<round>`), `QUARTERMASTER_TASK=<id>`
///    (arming the Phase 3 worker attestation fence), `QUARTERMASTER_ACTOR=<reviewer>`,
///    and the Phase 4 `prime --verify` brief + `EvaluationSkeleton`.
pub async fn execute_review_start(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ReviewStartRequest,
) -> Result<ReviewStartOutput, CliError> {
    execute_review_start_with_policy(
        writer,
        cfg,
        state_dir,
        herdr,
        req,
        ReadinessPolicy::from_env(),
    )
    .await
}

/// Variant of [`execute_review_start`] accepting an explicit [`ReadinessPolicy`].
pub async fn execute_review_start_with_policy(
    writer: &WriteStore,
    cfg: &QmConfig,
    state_dir: &Path,
    herdr: &dyn HerdrBackend,
    req: &ReviewStartRequest,
    readiness: ReadinessPolicy,
) -> Result<ReviewStartOutput, CliError> {
    if req.notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("--notes-limit must be non-negative".to_string()).into(),
        );
    }

    let task = writer.task_detail(&req.task_id, 0).await?;
    if task.status == "closed" {
        return Err(StoreError::InvalidTransition(format!(
            "cannot start review on closed task {}",
            task.id
        ))
        .into());
    }

    let work_dispatch = writer
        .latest_dispatch_by_mode(&task.id, DispatchMode::Work)
        .await?;
    let worker_agent_name = work_dispatch
        .as_ref()
        .map(|d| d.agent_name.clone())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| agent_name_for_task(&task.id));
    let work_pane = work_dispatch.as_ref().map(|d| d.pane_id.as_str());

    // Claimed-by-other / live worker is a STATE to observe, NEVER to clear, kill,
    // reclaim, or force. Check Herdr first before opening or dispatching a review.
    match herdr
        .find_running_agent(&worker_agent_name, work_pane)
        .await
    {
        Ok(Some(running))
            if if req.allow_idle_worker {
                is_working_or_blocked_worker_status(&running.status)
            } else {
                is_live_worker_status(&running.status)
            } =>
        {
            let existing_loop = writer.review_loop(&task.id).await?;
            return Ok(ReviewStartOutput {
                task_id: task.id,
                outcome: ReviewStartOutcome::WorkerRunning,
                round: existing_loop.as_ref().map(|l| l.current_round),
                head_sha: existing_loop
                    .as_ref()
                    .map(|l| l.last_head_sha.clone())
                    .filter(|s| !s.is_empty()),
                reviewer_actor: None,
                reviewer_role: None,
                claimed_by: non_empty_opt(&task.claim.claimed_by),
                live_worker: Some(running.into()),
                live_reviewer: None,
                agent_name: None,
                agent_kind: None,
                model: None,
                workspace_id: None,
                pane_id: None,
                tab_id: None,
                workdir: None,
                dispatch_event_id: None,
                focused: false,
                loop_state: existing_loop,
                retries: DispatchRetrySummary::default(),
            });
        }
        Ok(_) => {}
        Err(HerdrError::SocketNotFound(_)) if req.no_dispatch => {
            // Headless / offline `--no-dispatch` recording allowed when Herdr isn't running.
        }
        Err(err) => return Err(err.into()),
    }

    let reviewer_role = if req.reviewer_role.trim().is_empty() {
        DEFAULT_REVIEWER_ROLE.to_string()
    } else {
        req.reviewer_role.trim().to_string()
    };

    let agent_kind = if req.no_dispatch {
        None
    } else {
        Some(cfg.resolve_agent_for_role(req.agent_kind.as_deref(), None, Some(&reviewer_role))?)
    };
    if let Some(ref raw) = req.agent_kind {
        let _ = validate_agent_kind(raw)?;
    }
    let model = cfg.resolve_model_for_role(req.model.as_deref(), None, Some(&reviewer_role));

    // Resolve the target 40-char head SHA (explicit --head > worktree HEAD > context digest prefix).
    let prime_data = writer
        .task_prime_data(&task.id, req.notes_limit, Some(&task.id))
        .await?;
    let head_sha = resolve_review_head_sha(
        req.head_sha.as_deref(),
        work_dispatch.as_ref().map(|d| d.worktree_path.as_str()),
        &prime_data.context_digest,
    )?;

    let existing_loop = writer.review_loop(&task.id).await?;
    let next_round_hint = match &existing_loop {
        Some(lp) => {
            if let Some(pending) = lp.pending_round() {
                if pending.head_sha == head_sha && !req.reset {
                    pending.round
                } else {
                    lp.rounds.iter().map(|r| r.round).max().unwrap_or(0) + 1
                }
            } else {
                lp.rounds.iter().map(|r| r.round).max().unwrap_or(0) + 1
            }
        }
        None => 1,
    };

    let reviewer_actor = match req
        .reviewer_actor
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(explicit) => explicit.to_string(),
        None => match &agent_kind {
            Some(kind) => format!("reviewer:{kind}:r{next_round_hint}"),
            None => format!("reviewer:r{next_round_hint}"),
        },
    };

    // Check whether a fresh reviewer pane for this task/round is already live in Herdr.
    let reviewer_agent_name = reviewer_agent_name_for_task(&task.id, next_round_hint);
    let verify_dispatch = writer
        .latest_dispatch_by_mode(&task.id, DispatchMode::Verify)
        .await?;
    let verify_pane = verify_dispatch
        .as_ref()
        .filter(|d| d.agent_name == reviewer_agent_name)
        .map(|d| d.pane_id.as_str());
    if !req.no_dispatch {
        if let Some(running_rev) = herdr
            .find_running_agent(&reviewer_agent_name, verify_pane)
            .await?
        {
            if is_live_worker_status(&running_rev.status) {
                let meta = pane_metadata_from_task_detail(
                    &task,
                    Some(DispatchMode::Verify),
                    Some(next_round_hint),
                    Some(&running_rev.name),
                );
                report_pane_metadata_best_effort(herdr, &running_rev.pane_id, &meta).await;
                if req.focus {
                    herdr
                        .focus_dispatch(
                            &running_rev.workspace_id,
                            &running_rev.pane_id,
                            &running_rev.name,
                        )
                        .await?;
                }
                return Ok(ReviewStartOutput {
                    task_id: task.id,
                    outcome: ReviewStartOutcome::ReviewerAlreadyRunning,
                    round: Some(next_round_hint),
                    head_sha: Some(head_sha),
                    reviewer_actor: Some(reviewer_actor),
                    reviewer_role: Some(reviewer_role),
                    claimed_by: non_empty_opt(&task.claim.claimed_by),
                    live_worker: None,
                    live_reviewer: Some(running_rev.clone().into()),
                    agent_name: Some(running_rev.name),
                    agent_kind: non_empty_opt(&running_rev.agent_kind),
                    model,
                    workspace_id: Some(running_rev.workspace_id),
                    pane_id: Some(running_rev.pane_id),
                    tab_id: non_empty_opt(&running_rev.tab_id),
                    workdir: running_rev.cwd,
                    dispatch_event_id: verify_dispatch.as_ref().map(|d| d.event_id.clone()),
                    focused: req.focus,
                    loop_state: existing_loop,
                    retries: verify_dispatch.map(|d| d.retries).unwrap_or_default(),
                });
            }
        }
    }

    // Open or reuse the review round in qm.review_loops / qm.review_rounds.
    // Self-review refusal runs atomically inside request_review_round.
    let round_res = writer
        .request_review_round(&RequestReviewInput {
            task_id: task.id.clone(),
            head_sha: head_sha.clone(),
            pr_url: req.pr_url.clone(),
            reviewer_role: reviewer_role.clone(),
            reviewer_actor: reviewer_actor.clone(),
            requested_by: req.requested_by.clone(),
            max_rounds: req.max_rounds,
            reset: req.reset,
            now: None,
        })
        .await?;

    if round_res.outcome == RequestReviewOutcome::AlreadyPassed {
        return Ok(ReviewStartOutput {
            task_id: task.id,
            outcome: ReviewStartOutcome::AlreadyPassed,
            round: Some(round_res.round.round),
            head_sha: Some(round_res.round.head_sha),
            reviewer_actor: Some(reviewer_actor),
            reviewer_role: Some(round_res.round.reviewer_role),
            claimed_by: non_empty_opt(&task.claim.claimed_by),
            live_worker: None,
            live_reviewer: None,
            agent_name: None,
            agent_kind: None,
            model: None,
            workspace_id: None,
            pane_id: None,
            tab_id: None,
            workdir: None,
            dispatch_event_id: None,
            focused: false,
            loop_state: Some(round_res.loop_state),
            retries: DispatchRetrySummary::default(),
        });
    }

    if req.no_dispatch {
        return Ok(ReviewStartOutput {
            task_id: task.id,
            outcome: ReviewStartOutcome::Recorded,
            round: Some(round_res.round.round),
            head_sha: Some(round_res.round.head_sha),
            reviewer_actor: Some(reviewer_actor),
            reviewer_role: Some(round_res.round.reviewer_role),
            claimed_by: non_empty_opt(&task.claim.claimed_by),
            live_worker: None,
            live_reviewer: None,
            agent_name: None,
            agent_kind: None,
            model: None,
            workspace_id: None,
            pane_id: None,
            tab_id: None,
            workdir: None,
            dispatch_event_id: None,
            focused: false,
            loop_state: Some(round_res.loop_state),
            retries: DispatchRetrySummary::default(),
        });
    }

    let kind = agent_kind.expect("agent_kind resolved when dispatching");
    let final_agent_name = reviewer_agent_name_for_task(&task.id, round_res.round.round);
    let (workdir, branch) = resolve_reviewer_workdir(
        cfg,
        state_dir,
        &task.id,
        round_res.round.round,
        task.repo.as_deref(),
        work_dispatch.as_ref(),
    )?;
    let workdir_str = workdir.to_string_lossy().to_string();

    ensure_agy_trusted_workspace_for_agent(&kind, &workdir, None)?;

    // Re-read prime_data after recording the review round so the brief includes
    // the newly opened review loop/round + fresh evaluation skeleton.
    let fresh_prime = writer
        .task_prime_data(&task.id, req.notes_limit, Some(&task.id))
        .await?;
    let role_instructions =
        resolve_role_instructions(cfg, &round_res.round.reviewer_role).map_err(StoreError::from)?;
    let brief_text = render_review_dispatch_brief(ReviewDispatchBrief {
        data: &fresh_prime,
        round: round_res.round.round,
        max_rounds: round_res.loop_state.max_rounds,
        head_sha: &round_res.round.head_sha,
        reviewer_actor: &reviewer_actor,
        reviewer_role: &round_res.round.reviewer_role,
        role_instructions: role_instructions.as_deref(),
        workdir: &workdir_str,
        branch: &branch,
    });

    let mut pane_env = cfg.agent_env(&kind);
    pane_env.insert("QUARTERMASTER_ACTOR".to_string(), reviewer_actor.clone());
    pane_env.insert(
        "QUARTERMASTER_REVIEW_ROUND".to_string(),
        round_res.round.round.to_string(),
    );
    // Unconditionally arm the Phase 3 worker attestation fence in the reviewer pane:
    // reviewers produce evaluations (`close --eval` / `review verdict`), NEVER attestations.
    pane_env.insert(QM_WORKER_TASK_ENV.to_string(), task.id.clone());

    let opened = herdr
        .open_or_reuse_pane(&OpenPaneRequest {
            worktree_path: workdir_str.clone(),
            agent_name: final_agent_name.clone(),
            tab_label: format!(
                "rev r{}: {}",
                round_res.round.round,
                short_title(&task.title, 24)
            ),
            env: pane_env,
            focus: req.focus,
        })
        .await?;

    let args = cfg.agent_args(&kind, model.as_deref());
    let start_req = StartAgentRequest {
        agent_name: final_agent_name.clone(),
        kind: kind.clone(),
        pane_id: opened.pane_id.clone(),
        args,
        timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
    };
    let launch_outcome = start_and_deliver_prompt(herdr, &start_req, &brief_text, readiness)
        .await
        .map_err(|launch_err| launch_err.error)?;

    let record = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task.id.clone(),
            actor: reviewer_actor.clone(),
            agent_name: final_agent_name.clone(),
            agent_kind: kind.clone(),
            model: model.clone(),
            mode: DispatchMode::Verify,
            workspace_id: opened.workspace_id.clone(),
            pane_id: opened.pane_id.clone(),
            tab_id: opened.tab_id.clone(),
            worktree_path: workdir_str.clone(),
            branch: branch.clone(),
            claim_fencing: task.claim.fencing,
            retries: launch_outcome.retries,
            now: None,
        })
        .await?;

    let pane_meta = pane_metadata_from_prime_data(
        &fresh_prime,
        Some(DispatchMode::Verify),
        Some(round_res.round.round),
        Some(&record.agent_name),
    );
    report_pane_metadata_best_effort(herdr, &record.pane_id, &pane_meta).await;

    Ok(ReviewStartOutput {
        task_id: task.id,
        outcome: ReviewStartOutcome::Dispatched,
        round: Some(round_res.round.round),
        head_sha: Some(round_res.round.head_sha),
        reviewer_actor: Some(reviewer_actor),
        reviewer_role: Some(round_res.round.reviewer_role),
        claimed_by: non_empty_opt(&task.claim.claimed_by),
        live_worker: None,
        live_reviewer: None,
        agent_name: Some(record.agent_name),
        agent_kind: Some(record.agent_kind),
        model: record.model,
        workspace_id: Some(record.workspace_id),
        pane_id: Some(record.pane_id),
        tab_id: record.tab_id,
        workdir: Some(record.worktree_path),
        dispatch_event_id: Some(record.event_id),
        focused: req.focus,
        loop_state: Some(round_res.loop_state),
        retries: record.retries,
    })
}

/// Executes `review ask`: records the reviewer's single allowed question before
/// flagging in the Part 3 message store and optionally rings the worker's
/// one-line Herdr doorbell (never the payload).
pub async fn execute_review_ask(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &ReviewAskInput,
    doorbell: bool,
) -> Result<ReviewAskOutput, CliError> {
    let ask = writer.ask_review_question(input).await?;
    mark_inbox_dirty_default(&ask.message.to_task_id, false);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &ask.message.to_task_id,
        &ask.message.from_actor,
        &ask.message.id,
        &ask.message.kind,
        false,
        doorbell,
    )
    .await;
    Ok(ReviewAskOutput { ask, doorbell: db })
}

/// Executes `review verdict`: runs Phase 3's evaluation + self-review check +
/// review loop verdict recording. Rings the worker's one-line doorbell ONLY
/// when a `changes_requested` / `weak` feedback message was recorded — NEVER
/// when criteria are unverifiable (those route strictly to the operator).
/// When the verdict closes the task (`verdict.close.closed`), invokes the
/// best-effort post-close cleanup hook in the CLI layer.
pub async fn execute_review_verdict(
    writer: &WriteStore,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    input: &ReviewVerdictInput,
    doorbell: bool,
) -> Result<ReviewVerdictOutput, CliError> {
    let verdict = writer.submit_review_verdict(input).await?;
    let db = if verdict.routed_to_operator {
        DoorbellOutcome {
            attempted: false,
            rung: false,
            target: None,
            pointer: None,
            skipped_reason: Some(
                "routed to operator for attestation (never sent to worker)".to_string(),
            ),
        }
    } else if let Some(ref fb) = verdict.feedback_message {
        mark_inbox_dirty_default(&fb.to_task_id, false);
        ring_doorbell_for_task(
            writer,
            herdr,
            &fb.to_task_id,
            &fb.from_actor,
            &fb.id,
            &fb.kind,
            false,
            doorbell,
        )
        .await
    } else {
        DoorbellOutcome::default()
    };
    let cleanup = if verdict.close.closed {
        run_post_close_cleanup(writer, cfg, herdr, &verdict.close.task_id, &input.actor).await
    } else {
        None
    };
    if let (Ok(detail), Ok(dispatches)) = (
        writer.task_detail(&verdict.close.task_id, 0).await,
        writer.list_dispatches(&verdict.close.task_id).await,
    ) {
        refresh_task_panes_with_backend(writer, herdr, &detail, &dispatches).await;
    }
    Ok(ReviewVerdictOutput {
        verdict,
        doorbell: db,
        cleanup,
    })
}

fn resolve_review_head_sha(
    explicit_head: Option<&str>,
    worktree_path: Option<&str>,
    context_digest: &str,
) -> Result<String, CliError> {
    if let Some(raw) = explicit_head.map(str::trim).filter(|s| !s.is_empty()) {
        return Ok(require_head_sha(raw)?);
    }
    if let Some(wt) = worktree_path.map(str::trim).filter(|s| !s.is_empty()) {
        let path = Path::new(wt);
        if path.is_dir() {
            if let Ok(out) = Command::new("git")
                .args(["-C", wt, "rev-parse", "HEAD"])
                .output()
            {
                if out.status.success() {
                    let sha = String::from_utf8_lossy(&out.stdout)
                        .trim()
                        .to_ascii_lowercase();
                    if is_valid_head_sha(&sha) {
                        return Ok(sha);
                    }
                }
            }
        }
    }
    let fallback: String = context_digest
        .trim()
        .to_ascii_lowercase()
        .chars()
        .take(40)
        .collect();
    Ok(require_head_sha(&fallback)?)
}

fn resolve_reviewer_workdir(
    cfg: &QmConfig,
    state_dir: &Path,
    task_id: &str,
    round: i32,
    repo_key: Option<&str>,
    work_dispatch: Option<&qm_store::DispatchRecord>,
) -> Result<(PathBuf, String), CliError> {
    if let Some(disp) = work_dispatch {
        let p = PathBuf::from(&disp.worktree_path);
        if p.is_dir() {
            return Ok((p, disp.branch.clone()));
        }
    }
    if let Ok((_label, repo_path)) = resolve_repo_path(cfg, repo_key) {
        if repo_path.is_dir() {
            return Ok((repo_path, String::new()));
        }
    }
    let dir = state_dir.join("roles").join(format!(
        "review-{}-r{}",
        agent_name_for_task(task_id),
        round
    ));
    fs::create_dir_all(&dir).map_err(|source| StoreError::Io {
        path: dir.clone(),
        source,
    })?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&dir, fs::Permissions::from_mode(0o700));
    }
    Ok((dir, String::new()))
}

fn non_empty_opt(s: &str) -> Option<String> {
    let trimmed = s.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.to_string())
    }
}
