//! Speculative multi-candidate dispatch, deterministic conformance gate
//! filtering, comparative review routing, winner selection, and loser cleanup
//! (T3.2).

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use qm_herdr::{
    diffstat_against_base_async, ensure_agy_trusted_workspace_for_agent,
    inspect_git_worktree_state_async, prepare_candidate_worktree_async,
    prepare_readonly_review_worktree_async, remove_eliminated_candidate_worktree_async,
    remove_readonly_review_worktree_async, run_git_async, start_and_deliver_prompt_with_clock,
    AsyncClock, BoxFuture, HerdrBackend, HerdrError, OpenPaneRequest, ReadinessPolicy,
    StartAgentRequest, TokioClock, WorktreePrep, DEFAULT_AGENT_START_TIMEOUT_MS,
};
use qm_store::{
    build_pane_metadata, candidate_agent_name, comparative_reviewer_agent_name, hash_session_token,
    resolve_candidate_slots, resolve_repo_path, short_title, validate_agent_kind,
    validate_candidate_count, validate_claim_ttl, CandidateCleanupItem, CandidateEntry,
    CandidateRun, CandidateSlotSpec, CandidateState, ClaimTaskInput, CreateCandidateRunInput,
    DispatchMode, DomainError, GateSuiteReport, PaneMetadataInput, PrimeData, QmConfig,
    RecordCandidateGateInput, RecordCandidateInput, SelectCandidateWinnerInput, StoreError,
    UnclaimTaskInput, WriteStore, QM_CANDIDATE_INDEX_ENV, QM_CANDIDATE_RUN_ENV,
    QM_SESSION_TOKEN_ENV, QM_WORKER_TASK_ENV,
};
use serde::Serialize;

use crate::dispatch::{
    DispatchLaunchRequest, DispatchService, DispatchSpec, GitWorktreePreparer, OrchestratorError,
    PreparedWorkdir, WorkdirSpec,
};
use crate::gates::{run_pre_review_gates, GateRunner, PreReviewGateRequest};

/// Injectable worktree seam for speculative multi-candidate dispatch & loser
/// cleanup (swappable in tests).
pub trait CandidateWorktreePreparer: Send + Sync {
    #[allow(clippy::too_many_arguments)]
    fn prepare_candidate<'a>(
        &'a self,
        repo_path: &'a Path,
        worktree_root: &'a Path,
        branch_prefix: &'a str,
        base_branch: &'a str,
        task_id: &'a str,
        task_title: &'a str,
        candidate_index: usize,
    ) -> BoxFuture<'a, Result<WorktreePrep, HerdrError>>;

    fn remove_eliminated_candidate<'a>(
        &'a self,
        repo_root: &'a Path,
        worktree_path: &'a Path,
        branch: &'a str,
        base_branch: &'a str,
    ) -> BoxFuture<'a, Result<(bool, bool), HerdrError>>;
}

/// Default [`CandidateWorktreePreparer`] invoking `qm-herdr` git helpers.
#[derive(Debug, Default, Clone, Copy)]
pub struct GitCandidateWorktreePreparer;

impl CandidateWorktreePreparer for GitCandidateWorktreePreparer {
    fn prepare_candidate<'a>(
        &'a self,
        repo_path: &'a Path,
        worktree_root: &'a Path,
        branch_prefix: &'a str,
        base_branch: &'a str,
        task_id: &'a str,
        task_title: &'a str,
        candidate_index: usize,
    ) -> BoxFuture<'a, Result<WorktreePrep, HerdrError>> {
        let repo_path = repo_path.to_path_buf();
        let worktree_root = worktree_root.to_path_buf();
        let branch_prefix = branch_prefix.to_string();
        let base_branch = base_branch.to_string();
        let task_id = task_id.to_string();
        let task_title = task_title.to_string();
        Box::pin(async move {
            prepare_candidate_worktree_async(
                repo_path,
                worktree_root,
                branch_prefix,
                base_branch,
                task_id,
                task_title,
                candidate_index,
            )
            .await
        })
    }

    fn remove_eliminated_candidate<'a>(
        &'a self,
        repo_root: &'a Path,
        worktree_path: &'a Path,
        branch: &'a str,
        base_branch: &'a str,
    ) -> BoxFuture<'a, Result<(bool, bool), HerdrError>> {
        let repo_root = repo_root.to_path_buf();
        let worktree_path = worktree_path.to_path_buf();
        let branch = branch.to_string();
        let base_branch = base_branch.to_string();
        Box::pin(async move {
            remove_eliminated_candidate_worktree_async(
                repo_root,
                worktree_path,
                branch,
                base_branch,
            )
            .await
        })
    }
}

/// Request parameters for `quartermaster dispatch <id> --candidates N`.
#[derive(Debug, Clone)]
pub struct MultiCandidateDispatchRequest {
    pub task_id: String,
    pub count: usize,
    pub agent_kind: Option<String>,
    pub model: Option<String>,
    pub candidate_agents: Vec<String>,
    pub candidate_models: Vec<String>,
    pub focus: bool,
    pub actor: Option<String>,
    pub ttl_seconds: Option<i64>,
    pub notes_limit: i64,
    pub readiness: ReadinessPolicy,
    pub agy_settings_path: Option<PathBuf>,
}

/// Structured output returned after fanning out `N` speculative candidates.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct MultiCandidateDispatchReport {
    pub run: CandidateRun,
    pub launched: usize,
    pub failed: usize,
    pub claim_fencing: i64,
}

/// Fans out `N` isolated candidate worktrees/panes under one task.
pub async fn execute_multi_candidate_dispatch<F>(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn CandidateWorktreePreparer,
    req: &MultiCandidateDispatchRequest,
    mut render_candidate_brief: F,
) -> Result<MultiCandidateDispatchReport, OrchestratorError>
where
    F: FnMut(&PrimeData, &CandidateSlotSpec, usize, &str, &str, i64) -> String,
{
    execute_multi_candidate_dispatch_with_clock(
        writer,
        cfg,
        worktree_root,
        herdr,
        worktrees,
        Arc::new(TokioClock::default()),
        req,
        &mut render_candidate_brief,
    )
    .await
}

/// Clock-injectable variant of [`execute_multi_candidate_dispatch`] for tests.
#[allow(clippy::too_many_arguments)]
pub async fn execute_multi_candidate_dispatch_with_clock<F>(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn CandidateWorktreePreparer,
    clock: Arc<dyn AsyncClock>,
    req: &MultiCandidateDispatchRequest,
    render_candidate_brief: &mut F,
) -> Result<MultiCandidateDispatchReport, OrchestratorError>
where
    F: FnMut(&PrimeData, &CandidateSlotSpec, usize, &str, &str, i64) -> String,
{
    validate_candidate_count(req.count)?;
    if req.notes_limit < 0 {
        return Err(
            DomainError::InvalidInput("--notes-limit must be non-negative".to_string()).into(),
        );
    }
    if let Some(ttl) = req.ttl_seconds {
        validate_claim_ttl(ttl)?;
    }

    let default_agent = match req
        .agent_kind
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => validate_agent_kind(raw)?,
        None => validate_agent_kind(&cfg.default_worker_agent())?,
    };
    let slots = resolve_candidate_slots(
        req.count,
        &default_agent,
        req.model.as_deref(),
        &req.candidate_agents,
        &req.candidate_models,
    )?;

    let actor = req
        .actor
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string)
        .unwrap_or_else(|| format!("candidates:{default_agent}"));

    let preflight = writer
        .preflight_dispatch(&req.task_id, &actor, None)
        .await?;
    let (_repo_label, repo_path) = resolve_repo_path(cfg, preflight.task.repo.as_deref())?;
    if !repo_path.is_dir() {
        return Err(HerdrError::InvalidInput(format!(
            "configured repository path for task {} does not exist: {}",
            preflight.task.id,
            repo_path.display()
        ))
        .into());
    }

    let claim_res = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: preflight.task.id.clone(),
            actor: actor.clone(),
            ttl_seconds: req.ttl_seconds,
            now: None,
        })
        .await?;

    let run = match writer
        .create_candidate_run(&CreateCandidateRunInput {
            task_id: claim_res.task.id.clone(),
            candidate_count: req.count,
            actor: actor.clone(),
            now: None,
        })
        .await
    {
        Ok(r) => r,
        Err(err) => {
            if claim_res.acquired_new_claim {
                let _ = writer
                    .unclaim_task(&UnclaimTaskInput {
                        task_id: claim_res.task.id.clone(),
                        actor: actor.clone(),
                        expected_fencing: Some(claim_res.fencing),
                    })
                    .await;
            }
            return Err(err.into());
        }
    };

    let mut launched = 0usize;
    let mut failed = 0usize;
    let mut last_error: Option<String> = None;

    for slot in &slots {
        let agent_name = candidate_agent_name(&claim_res.task.id, slot.index);
        let prep = match worktrees
            .prepare_candidate(
                &repo_path,
                worktree_root,
                cfg.branch_prefix(),
                cfg.base_branch(),
                &claim_res.task.id,
                &claim_res.task.title,
                slot.index,
            )
            .await
        {
            Ok(p) => p,
            Err(err) => {
                failed += 1;
                last_error = Some(err.to_string());
                let _ = writer
                    .record_candidate(&RecordCandidateInput {
                        run_id: run.run_id.clone(),
                        task_id: claim_res.task.id.clone(),
                        candidate_index: slot.index as i32,
                        agent_name,
                        agent_kind: slot.agent_kind.clone(),
                        model: slot.model.clone(),
                        workspace_id: String::new(),
                        pane_id: String::new(),
                        tab_id: None,
                        worktree_path: String::new(),
                        branch: String::new(),
                        head_sha: String::new(),
                        state: CandidateState::Failed,
                        session_token_hash: None,
                        actor: actor.clone(),
                        now: None,
                    })
                    .await;
                continue;
            }
        };

        let _ = ensure_agy_trusted_workspace_for_agent(
            &slot.agent_kind,
            &prep.path,
            req.agy_settings_path.as_deref(),
        );

        let mut prime_data = writer
            .task_prime_data(
                &claim_res.task.id,
                req.notes_limit,
                Some(&claim_res.task.id),
            )
            .await?;
        if prime_data.git_state.is_none() {
            prime_data.git_state =
                inspect_git_worktree_state_async(prep.path.clone(), cfg.base_branch().to_string())
                    .await;
        }
        let wt_str = prep.path.to_string_lossy().to_string();
        let brief = render_candidate_brief(
            &prime_data,
            slot,
            req.count,
            &wt_str,
            &prep.branch,
            claim_res.fencing,
        );

        let raw_token = writer.id_source().next_session_token()?;
        let token_hash = hash_session_token(&raw_token);

        let mut pane_env = cfg.agent_env(&slot.agent_kind);
        pane_env.insert("QUARTERMASTER_ACTOR".to_string(), slot.agent_kind.clone());
        pane_env.insert(QM_CANDIDATE_RUN_ENV.to_string(), run.run_id.clone());
        pane_env.insert(QM_CANDIDATE_INDEX_ENV.to_string(), slot.index.to_string());
        pane_env.insert(QM_WORKER_TASK_ENV.to_string(), claim_res.task.id.clone());
        pane_env.insert(QM_SESSION_TOKEN_ENV.to_string(), raw_token);

        let opened = match herdr
            .open_or_reuse_pane(&OpenPaneRequest {
                worktree_path: wt_str.clone(),
                agent_name: agent_name.clone(),
                tab_label: format!(
                    "c{}: {}",
                    slot.index,
                    short_title(&claim_res.task.title, 26)
                ),
                env: pane_env,
                focus: req.focus && slot.index == 1,
            })
            .await
        {
            Ok(o) => o,
            Err(err) => {
                failed += 1;
                last_error = Some(err.to_string());
                let _ = writer
                    .record_candidate(&RecordCandidateInput {
                        run_id: run.run_id.clone(),
                        task_id: claim_res.task.id.clone(),
                        candidate_index: slot.index as i32,
                        agent_name,
                        agent_kind: slot.agent_kind.clone(),
                        model: slot.model.clone(),
                        workspace_id: String::new(),
                        pane_id: String::new(),
                        tab_id: None,
                        worktree_path: wt_str,
                        branch: prep.branch,
                        head_sha: String::new(),
                        state: CandidateState::Failed,
                        session_token_hash: None,
                        actor: actor.clone(),
                        now: None,
                    })
                    .await;
                continue;
            }
        };

        let args = cfg.agent_args(&slot.agent_kind, slot.model.as_deref());
        let start_req = StartAgentRequest {
            agent_name: agent_name.clone(),
            kind: slot.agent_kind.clone(),
            pane_id: opened.pane_id.clone(),
            args,
            timeout_ms: DEFAULT_AGENT_START_TIMEOUT_MS,
        };

        let head_sha = run_git_async(
            prep.path.clone(),
            vec![
                "rev-parse".to_string(),
                "--verify".to_string(),
                "HEAD^{commit}".to_string(),
            ],
            Duration::from_secs(5),
        )
        .await
        .ok()
        .map(|s| s.trim().to_ascii_lowercase())
        .filter(|s| s.len() == 40)
        .unwrap_or_default();

        match start_and_deliver_prompt_with_clock(
            herdr,
            &start_req,
            &brief,
            req.readiness,
            Arc::clone(&clock),
        )
        .await
        {
            Ok(_) => {
                launched += 1;
                let _ = writer
                    .record_candidate(&RecordCandidateInput {
                        run_id: run.run_id.clone(),
                        task_id: claim_res.task.id.clone(),
                        candidate_index: slot.index as i32,
                        agent_name: agent_name.clone(),
                        agent_kind: slot.agent_kind.clone(),
                        model: slot.model.clone(),
                        workspace_id: opened.workspace_id.clone(),
                        pane_id: opened.pane_id.clone(),
                        tab_id: opened.tab_id.clone(),
                        worktree_path: wt_str,
                        branch: prep.branch,
                        head_sha,
                        state: CandidateState::Running,
                        session_token_hash: Some(token_hash),
                        actor: actor.clone(),
                        now: None,
                    })
                    .await?;
                let meta = build_pane_metadata(&PaneMetadataInput {
                    task_id: &prime_data.id,
                    title: &prime_data.title,
                    status: prime_data.status.as_str(),
                    repo: prime_data.repo.as_deref(),
                    mode: Some(DispatchMode::Work),
                    is_held: prime_data.hold_active,
                    review_round: None,
                    display_agent: Some(&agent_name),
                });
                let _ = herdr.report_pane_metadata(&opened.pane_id, &meta).await;
            }
            Err(err) => {
                failed += 1;
                last_error = Some(err.error.to_string());
                let _ = writer
                    .record_candidate(&RecordCandidateInput {
                        run_id: run.run_id.clone(),
                        task_id: claim_res.task.id.clone(),
                        candidate_index: slot.index as i32,
                        agent_name,
                        agent_kind: slot.agent_kind.clone(),
                        model: slot.model.clone(),
                        workspace_id: opened.workspace_id,
                        pane_id: opened.pane_id,
                        tab_id: opened.tab_id,
                        worktree_path: wt_str,
                        branch: prep.branch,
                        head_sha,
                        state: CandidateState::Failed,
                        session_token_hash: None,
                        actor: actor.clone(),
                        now: None,
                    })
                    .await?;
            }
        }
    }

    if launched == 0 {
        let reason = match last_error {
            Some(err) => format!(
                "all speculative candidate launches failed: {}",
                qm_core::redact_secrets(&err)
            ),
            None => "all speculative candidate launches failed".to_string(),
        };
        let failed_run = writer
            .mark_candidate_run_failed(&run.run_id, &reason, &actor, None)
            .await?;
        if claim_res.acquired_new_claim {
            let _ = writer
                .unclaim_task(&UnclaimTaskInput {
                    task_id: claim_res.task.id.clone(),
                    actor: actor.clone(),
                    expected_fencing: Some(claim_res.fencing),
                })
                .await;
        }
        return Ok(MultiCandidateDispatchReport {
            run: failed_run,
            launched: 0,
            failed,
            claim_fencing: claim_res.fencing,
        });
    }

    let final_run = writer
        .latest_candidate_run(&claim_res.task.id)
        .await?
        .unwrap_or(run);

    Ok(MultiCandidateDispatchReport {
        run: final_run,
        launched,
        failed,
        claim_fencing: claim_res.fencing,
    })
}

/// Request parameters for deterministic gate filtering + comparative review routing.
#[derive(Debug, Clone)]
pub struct CandidateEvaluateRequest {
    pub task_id: String,
    pub reviewer_role: String,
    pub reviewer_agent: Option<String>,
    pub reviewer_model: Option<String>,
    pub actor: String,
    pub focus: bool,
    pub no_dispatch: bool,
    pub skip_gates: bool,
    pub notes_limit: i64,
    pub readiness: ReadinessPolicy,
    pub state_dir: PathBuf,
}

/// Gate evaluation summary for one candidate.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct CandidateGateOutcome {
    pub candidate_id: String,
    pub candidate_index: i32,
    pub agent_kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    pub branch: String,
    pub worktree_path: String,
    pub head_sha: String,
    pub passed: bool,
    pub gate_report: GateSuiteReport,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diffstat: Option<String>,
}

/// Aggregate result of filtering candidates via deterministic conformance gates
/// and routing passing candidates to a single comparative reviewer.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct CandidateEvaluateReport {
    pub run: CandidateRun,
    pub evaluated: Vec<CandidateGateOutcome>,
    pub passing_count: usize,
    pub failed_count: usize,
    pub reviewer_dispatched: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_agent_name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_pane_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_workspace_id: Option<String>,
}

/// Filters all active candidates in `task_id`'s latest run through deterministic
/// conformance gates and dispatches a single comparative reviewer over the
/// passing candidates.
#[allow(clippy::too_many_arguments)]
pub async fn execute_candidate_evaluate_and_review<F>(
    writer: &WriteStore,
    cfg: &QmConfig,
    worktree_root: &Path,
    herdr: &dyn HerdrBackend,
    gate_runner: &dyn GateRunner,
    req: &CandidateEvaluateRequest,
    render_comparative_brief: F,
) -> Result<CandidateEvaluateReport, OrchestratorError>
where
    F: FnOnce(&PrimeData, &CandidateRun, &[CandidateGateOutcome], &PreparedWorkdir) -> String,
{
    let task = writer.task_detail(&req.task_id, 0).await?;
    let run = writer
        .latest_candidate_run(&task.id)
        .await?
        .ok_or_else(|| {
            StoreError::NotFound(format!("no candidate run found for task {}", task.id))
        })?;
    if !run.state.is_active() {
        return Err(StoreError::InvalidTransition(format!(
            "candidate run {} is already in terminal state {}",
            run.run_id,
            run.state.as_str()
        ))
        .into());
    }

    let repo_root = resolve_repo_path(cfg, task.repo.as_deref())
        .ok()
        .map(|(_, p)| p)
        .filter(|p| p.is_dir());
    let gate_section = if req.skip_gates {
        None
    } else {
        cfg.review_gates_for_repo(task.repo.as_deref())
    };

    let mut evaluated = Vec::new();
    let mut passing = Vec::new();
    let mut failed_count = 0usize;

    for cand in &run.candidates {
        if matches!(cand.state, CandidateState::Failed | CandidateState::Cleaned) {
            continue;
        }
        let wt_path = PathBuf::from(&cand.worktree_path);
        let head_sha = if wt_path.is_dir() {
            run_git_async(
                wt_path.clone(),
                vec![
                    "rev-parse".to_string(),
                    "--verify".to_string(),
                    "HEAD^{commit}".to_string(),
                ],
                Duration::from_secs(5),
            )
            .await
            .ok()
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| s.len() == 40)
            .unwrap_or_else(|| cand.head_sha.clone())
        } else {
            cand.head_sha.clone()
        };

        let mut ro_review_dir: Option<PathBuf> = None;
        let gate_report = if let Some(gates) = gate_section {
            let check_dir = if let (Some(ref rr), true) = (&repo_root, head_sha.len() == 40) {
                match prepare_readonly_review_worktree_async(
                    rr.clone(),
                    worktree_root.to_path_buf(),
                    format!("{}-c{}", task.id, cand.candidate_index),
                    1,
                    head_sha.clone(),
                )
                .await
                {
                    Ok(dir) => {
                        ro_review_dir = Some(dir.clone());
                        dir
                    }
                    Err(_) => wt_path.clone(),
                }
            } else {
                wt_path.clone()
            };

            let rep = run_pre_review_gates(
                writer,
                gate_runner,
                &PreReviewGateRequest {
                    task_id: &task.id,
                    head_sha: &head_sha,
                    review_round: None,
                    actor: &req.actor,
                    review_workdir: &check_dir,
                    worker_worktree: wt_path.is_dir().then_some(wt_path.as_path()),
                    repo_root: repo_root.as_deref(),
                    base_branch: cfg.base_branch(),
                    gates,
                },
            )
            .await?;

            if let (Some(ref rr), Some(ref ro_dir)) = (&repo_root, &ro_review_dir) {
                let _ = remove_readonly_review_worktree_async(rr.clone(), ro_dir.clone()).await;
            }
            rep
        } else {
            GateSuiteReport {
                passed: true,
                artifacts: Vec::new(),
                failed_gates: Vec::new(),
            }
        };

        let artifact_ids: Vec<String> = gate_report
            .artifacts
            .iter()
            .map(|a| a.artifact_id.clone())
            .collect();
        let summary = if gate_report.passed {
            if gate_report.artifacts.is_empty() {
                "no conformance gates configured (passed)".to_string()
            } else {
                format!("all {} gate(s) passed", gate_report.artifacts.len())
            }
        } else {
            gate_report.failed_gates.join("; ")
        };

        let _ = writer
            .record_candidate_gate(&RecordCandidateGateInput {
                candidate_id: cand.candidate_id.clone(),
                head_sha: head_sha.clone(),
                passed: gate_report.passed,
                summary,
                artifact_ids,
                actor: req.actor.clone(),
                now: None,
            })
            .await?;

        let diffstat = match (&repo_root, head_sha.len() == 40) {
            (Some(rr), true) => {
                diffstat_against_base_async(
                    rr.clone(),
                    cfg.base_branch().to_string(),
                    head_sha.clone(),
                )
                .await
            }
            _ => None,
        };

        let outcome = CandidateGateOutcome {
            candidate_id: cand.candidate_id.clone(),
            candidate_index: cand.candidate_index,
            agent_kind: cand.agent_kind.clone(),
            model: cand.model.clone(),
            branch: cand.branch.clone(),
            worktree_path: cand.worktree_path.clone(),
            head_sha,
            passed: gate_report.passed,
            gate_report,
            diffstat,
        };
        if outcome.passed {
            passing.push(outcome.clone());
        } else {
            failed_count += 1;
        }
        evaluated.push(outcome);
    }

    let passing_count = passing.len();
    if passing.is_empty() {
        let failed_run = writer
            .mark_candidate_run_failed(
                &run.run_id,
                "no candidates passed deterministic conformance gates",
                &req.actor,
                None,
            )
            .await?;
        return Ok(CandidateEvaluateReport {
            run: failed_run,
            evaluated,
            passing_count: 0,
            failed_count,
            reviewer_dispatched: false,
            reviewer_agent_name: None,
            reviewer_pane_id: None,
            reviewer_workspace_id: None,
        });
    }

    let updated_run = writer.latest_candidate_run(&task.id).await?.unwrap_or(run);

    if req.no_dispatch {
        return Ok(CandidateEvaluateReport {
            run: updated_run,
            evaluated,
            passing_count,
            failed_count,
            reviewer_dispatched: false,
            reviewer_agent_name: None,
            reviewer_pane_id: None,
            reviewer_workspace_id: None,
        });
    }

    let rev_agent_kind = cfg.resolve_agent_for_role(
        req.reviewer_agent.as_deref(),
        None,
        Some(&req.reviewer_role),
    )?;
    let rev_model = cfg.resolve_model_for_role(
        req.reviewer_model.as_deref(),
        None,
        Some(&req.reviewer_role),
    );
    let rev_agent_name = comparative_reviewer_agent_name(&task.id);
    let rev_actor = format!("reviewer:{rev_agent_kind}:cmp");

    let review_dir = repo_root
        .clone()
        .unwrap_or_else(|| PathBuf::from(&passing[0].worktree_path));
    let worktrees = GitWorktreePreparer;
    let service = DispatchService::new(writer, cfg, herdr, &worktrees);
    let launch_req = DispatchLaunchRequest {
        spec: DispatchSpec::Work {
            mode: DispatchMode::Verify,
        },
        task_id: task.id.clone(),
        task_title: task.title.clone(),
        actor: rev_actor,
        agent_name: rev_agent_name.clone(),
        agent_kind: rev_agent_kind,
        model: rev_model,
        claim_fencing: task.claim.fencing,
        focus: req.focus,
        notes_limit: req.notes_limit,
        tab_label: format!("cmp: {}", short_title(&task.title, 26)),
        workdir: WorkdirSpec::ExistingDir {
            dir: review_dir,
            branch: String::new(),
        },
        extra_env: BTreeMap::from([(QM_CANDIDATE_RUN_ENV.to_string(), updated_run.run_id.clone())]),
        readiness: req.readiness,
        state_dir: Some(req.state_dir.clone()),
        agy_settings_path: None,
        unclaim_on_failure: false,
    };

    let run_ref = &updated_run;
    let passing_ref = &passing;
    let launched = service
        .launch(&launch_req, |prime_data, prepared| {
            Ok(render_comparative_brief(
                prime_data,
                run_ref,
                passing_ref,
                prepared,
            ))
        })
        .await
        .map_err(|e| *e.error)?;

    let passing_ids: Vec<String> = passing.iter().map(|p| p.candidate_id.clone()).collect();
    let reviewing_run = writer
        .mark_candidate_run_reviewing(
            &updated_run.run_id,
            &launched.record.agent_name,
            &launched.record.pane_id,
            &passing_ids,
            &req.actor,
            None,
        )
        .await?;

    Ok(CandidateEvaluateReport {
        run: reviewing_run,
        evaluated,
        passing_count,
        failed_count,
        reviewer_dispatched: true,
        reviewer_agent_name: Some(launched.record.agent_name),
        reviewer_pane_id: Some(launched.record.pane_id),
        reviewer_workspace_id: Some(launched.record.workspace_id),
    })
}

/// Output of winner selection + automatic loser cleanup.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct CandidateSelectReport {
    pub run: CandidateRun,
    pub winner: CandidateEntry,
    pub cleaned_losers: Vec<CandidateCleanupItem>,
}

/// Selects a winning candidate and cleans up all losing candidates' Herdr panes
/// and isolated git worktrees/branches.
pub async fn execute_candidate_select_and_cleanup(
    writer: &WriteStore,
    cfg: &QmConfig,
    herdr: &dyn HerdrBackend,
    worktrees: &dyn CandidateWorktreePreparer,
    input: &SelectCandidateWinnerInput,
    cleanup_losers: bool,
) -> Result<CandidateSelectReport, OrchestratorError> {
    let run = writer.select_candidate_winner(input).await?;
    let task = writer.task_detail(&run.task_id, 0).await?;
    let repo_root = resolve_repo_path(cfg, task.repo.as_deref())
        .ok()
        .map(|(_, p)| p);

    let winner = run
        .candidates
        .iter()
        .find(|c| c.candidate_id == input.candidate_id)
        .cloned()
        .ok_or_else(|| StoreError::NotFound(format!("candidate {}", input.candidate_id)))?;

    let mut cleaned_losers = Vec::new();
    if cleanup_losers {
        for cand in &run.candidates {
            if cand.candidate_id == winner.candidate_id || cand.state == CandidateState::Cleaned {
                continue;
            }
            let mut pane_closed = false;
            if !cand.pane_id.trim().is_empty() {
                pane_closed = herdr.close_pane(&cand.pane_id).await.unwrap_or(false);
            }

            let (worktree_removed, branch_deleted, detail) = if let Some(ref rr) = repo_root {
                if !cand.worktree_path.trim().is_empty() || !cand.branch.trim().is_empty() {
                    match worktrees
                        .remove_eliminated_candidate(
                            rr,
                            Path::new(&cand.worktree_path),
                            &cand.branch,
                            cfg.base_branch(),
                        )
                        .await
                    {
                        Ok((wt_rm, br_del)) => (
                            wt_rm,
                            br_del,
                            format!(
                                "pane_closed={pane_closed} worktree_removed={wt_rm} branch_deleted={br_del}"
                            ),
                        ),
                        Err(err) => (false, false, format!("cleanup error: {err}")),
                    }
                } else {
                    (false, false, format!("pane_closed={pane_closed}"))
                }
            } else {
                (
                    false,
                    false,
                    format!("pane_closed={pane_closed} (repo path unavailable)"),
                )
            };

            let cleaned = !detail.starts_with("cleanup error:");
            if cleaned {
                let _ = writer
                    .mark_candidate_cleaned(&cand.candidate_id, &detail, &input.actor, None)
                    .await;
            }
            cleaned_losers.push(CandidateCleanupItem {
                candidate_id: cand.candidate_id.clone(),
                candidate_index: cand.candidate_index,
                agent_name: cand.agent_name.clone(),
                pane_closed,
                worktree_removed,
                branch_deleted,
                cleaned,
                detail,
            });
        }
    }

    let final_run = writer
        .latest_candidate_run(&run.task_id)
        .await?
        .unwrap_or(run);

    Ok(CandidateSelectReport {
        run: final_run,
        winner,
        cleaned_losers,
    })
}
