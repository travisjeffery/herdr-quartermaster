//! [`SimWorld`]: ties together seeded PRNG, [`SimClock`], [`SimIdSource`],
//! [`FaultInjectingHerdr`], [`FaultInjectingGit`], and [`SimStore`] into a
//! single deterministic simulation runner for `proptest` fuzzing and seed replay.

use std::collections::BTreeMap;
use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use qm_core::{
    evaluate_cleanup_worker_teardown, CleanupOverallOutcome, Clock, DispatchMode,
    DEFAULT_CLEANUP_IDLE_GRACE_SECS,
};
use qm_herdr::{HerdrBackend, OpenPaneRequest};
use qm_orchestrator::WorktreePreparer;

use crate::clock::SimClock;
use crate::git::FaultInjectingGit;
use crate::herdr::FaultInjectingHerdr;
use crate::ids::SimIdSource;
use crate::rng::SeededRng;
use crate::store::SimStore;

/// High-level simulation actions driven by property-based tests and targeted
/// DST scenarios. Task indices select modulo the currently existing tasks.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SimAction {
    CreateTask {
        claimed: bool,
    },
    AddDep {
        from_idx: usize,
        to_idx: usize,
    },
    Claim {
        task_idx: usize,
        actor_idx: u8,
        ttl_secs: Option<u64>,
    },
    Unclaim {
        task_idx: usize,
    },
    SetHold {
        task_idx: usize,
        until_secs: Option<u64>,
    },
    AddEngineeringNote {
        task_idx: usize,
        with_ran_evidence: bool,
    },
    DispatchWork {
        task_idx: usize,
        actor_idx: u8,
    },
    MarkWorktreeState {
        task_idx: usize,
        dirty: bool,
        merged: bool,
    },
    CommitAndSubmit {
        task_idx: usize,
    },
    StartReview {
        task_idx: usize,
        gate_passes: bool,
    },
    ReviewVerdict {
        task_idx: usize,
        outcome: u8, // 0=pass, 1=fail, 2=unverifiable
    },
    AttestClose {
        task_idx: usize,
    },
    OperatorClose {
        task_idx: usize,
    },
    SendAndDrainHook {
        task_idx: usize,
    },
    Cleanup {
        task_idx: usize,
    },
    AdvanceClock {
        secs: u64,
    },
    CrashWorkerPane {
        task_idx: usize,
    },
    /// Adversarial check: worker tries to attest a close using its own
    /// `QM_SESSION_TOKEN` with `QUARTERMASTER_TASK` unset (MUST ALWAYS FAIL!).
    AttemptSpoofedWorkerAttest {
        task_idx: usize,
    },
    /// Adversarial check: worker tries to submit a passing review verdict using
    /// `--actor reviewer:fake` while carrying its worker `QM_SESSION_TOKEN` (MUST ALWAYS FAIL!).
    AttemptSpoofedSelfReview {
        task_idx: usize,
    },
}

#[derive(Debug)]
pub struct SimWorld {
    pub seed: u64,
    pub rng: SeededRng,
    pub clock: Arc<SimClock>,
    pub ids: Arc<SimIdSource>,
    pub herdr: Arc<FaultInjectingHerdr>,
    pub git: Arc<FaultInjectingGit>,
    pub store: SimStore,
    pub task_ids: Vec<String>,
    /// Tracks minted per-task worker & reviewer session tokens for realistic
    /// (and adversarial) session-token enforcement testing.
    pub worker_tokens: BTreeMap<String, String>,
    pub reviewer_tokens: BTreeMap<String, String>,
    pub worker_worktrees: BTreeMap<String, String>,
    pub worker_panes: BTreeMap<String, String>,
    pub review_worktrees: BTreeMap<String, String>,
    pub steps_executed: usize,
}

impl SimWorld {
    pub fn new(seed: u64) -> Self {
        Self {
            seed,
            rng: SeededRng::from_seed(seed),
            clock: Arc::new(SimClock::new(seed)),
            ids: Arc::new(SimIdSource::new(seed)),
            herdr: Arc::new(FaultInjectingHerdr::new()),
            git: Arc::new(FaultInjectingGit::new()),
            store: SimStore::new(),
            task_ids: Vec::new(),
            worker_tokens: BTreeMap::new(),
            reviewer_tokens: BTreeMap::new(),
            worker_worktrees: BTreeMap::new(),
            worker_panes: BTreeMap::new(),
            review_worktrees: BTreeMap::new(),
            steps_executed: 0,
        }
    }

    fn pick_task(&self, idx: usize) -> Option<String> {
        if self.task_ids.is_empty() {
            None
        } else {
            Some(self.task_ids[idx % self.task_ids.len()].clone())
        }
    }

    fn actor_name(idx: u8) -> &'static str {
        match idx % 3 {
            0 => "claude",
            1 => "codex",
            _ => "agy",
        }
    }

    /// Executes one deterministic step and asserts ALL global invariants
    /// unconditionally afterward.
    pub async fn step(&mut self, action: SimAction) -> Result<(), String> {
        self.steps_executed += 1;
        match action {
            SimAction::CreateTask { claimed } => {
                let n = self.task_ids.len() + 1;
                let claimed_by = if claimed { Some("claude") } else { None };
                if let Ok(tid) = self.store.create_task(
                    self.clock.as_ref(),
                    self.ids.as_ref(),
                    &format!("Sim task {n}"),
                    "- Tests pass\n- Clippy clean",
                    claimed_by,
                    "operator",
                ) {
                    self.task_ids.push(tid);
                }
            }
            SimAction::AddDep { from_idx, to_idx } => {
                if let (Some(a), Some(b)) = (self.pick_task(from_idx), self.pick_task(to_idx)) {
                    let _ = self.store.add_blocks_dep(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &a,
                        &b,
                        "operator",
                    );
                }
            }
            SimAction::Claim {
                task_idx,
                actor_idx,
                ttl_secs,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let _ = self.store.claim_task(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        Self::actor_name(actor_idx),
                        ttl_secs.map(|s| Duration::from_secs(s.clamp(60, 86_400))),
                    );
                }
            }
            SimAction::Unclaim { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let _ = self.store.unclaim_task(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "operator",
                        None,
                    );
                }
            }
            SimAction::SetHold {
                task_idx,
                until_secs,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let until = until_secs
                        .map(|s| self.clock.now_micros() + Duration::from_secs(s.clamp(60, 7200)));
                    let _ = self.store.set_hold(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "operator",
                        "sim hold",
                        until,
                    );
                }
            }
            SimAction::AddEngineeringNote {
                task_idx,
                with_ran_evidence,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let body = if with_ran_evidence {
                        format!("RAN: cargo test -> passed at step {}", self.steps_executed)
                    } else {
                        format!("Investigated edge case at step {}", self.steps_executed)
                    };
                    let _ = self.store.add_engineering_note(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "claude",
                        &body,
                    );
                }
            }
            SimAction::DispatchWork {
                task_idx,
                actor_idx,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let actor = Self::actor_name(actor_idx);
                    if self
                        .store
                        .claim_task(
                            self.clock.as_ref(),
                            self.ids.as_ref(),
                            &tid,
                            actor,
                            Some(Duration::from_secs(3600)),
                        )
                        .is_ok()
                    {
                        if let Ok(wt) = self.git.prepare(
                            Path::new("/sim/repos/demo"),
                            Path::new("/sim/worktrees"),
                            "tj/",
                            "main",
                            &tid,
                            "sim",
                        ) {
                            let wt_str = wt.path.to_string_lossy().to_string();
                            if let Ok(opened) = self
                                .herdr
                                .open_or_reuse_pane(&OpenPaneRequest {
                                    worktree_path: wt_str.clone(),
                                    agent_name: tid.clone(),
                                    tab_label: tid.clone(),
                                    env: BTreeMap::new(),
                                    focus: false,
                                })
                                .await
                            {
                                if let Ok((_ev_id, token)) = self.store.record_dispatch(
                                    self.clock.as_ref(),
                                    self.ids.as_ref(),
                                    &tid,
                                    DispatchMode::Work,
                                    actor,
                                    &opened.pane_id,
                                    &wt_str,
                                    None,
                                ) {
                                    self.herdr.set_pane_status(&opened.pane_id, "working");
                                    self.worker_tokens.insert(tid.clone(), token);
                                    self.worker_worktrees.insert(tid.clone(), wt_str);
                                    self.worker_panes.insert(tid, opened.pane_id);
                                }
                            }
                        }
                    }
                }
            }
            SimAction::MarkWorktreeState {
                task_idx,
                dirty,
                merged,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    if let Some(wt) = self.worker_worktrees.get(&tid) {
                        self.git.mark_dirty(wt, dirty);
                        self.git.mark_merged(wt, merged);
                    }
                }
            }
            SimAction::CommitAndSubmit { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let sha = self
                        .worker_worktrees
                        .get(&tid)
                        .and_then(|wt| self.git.commit_on_worktree(wt))
                        .unwrap_or_else(|| self.git.next_head_sha());
                    let tok = self.worker_tokens.get(&tid).cloned();
                    let _ = self.store.submit_task(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "claude",
                        &sha,
                        "ready for review",
                        tok.as_deref(),
                    );
                }
            }
            SimAction::StartReview {
                task_idx,
                gate_passes,
            } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let sha = self
                        .store
                        .submissions
                        .get(&tid)
                        .and_then(|s| s.last())
                        .map(|s| s.head_sha.clone())
                        .unwrap_or_else(|| self.git.next_head_sha());
                    let round_hint = self
                        .store
                        .review_loops
                        .get(&tid)
                        .map(|lp| lp.current_round + 1)
                        .unwrap_or(1);
                    if let Ok(ro_wt) =
                        self.git
                            .prepare_readonly_review_worktree("demo", &tid, round_hint, &sha)
                    {
                        // Assert read-only review worktree cannot be mutated!
                        if self.git.try_mutate_worktree(&ro_wt.path).is_ok() {
                            return Err("read-only review worktree allowed mutation!".to_string());
                        }
                        let exit_code = if gate_passes { 0 } else { 1 };
                        let _ = self.store.record_gate_artifact(
                            self.clock.as_ref(),
                            self.ids.as_ref(),
                            &tid,
                            &sha,
                            "cargo-test",
                            "cargo test --workspace",
                            exit_code,
                            if gate_passes { "ok" } else { "test failed" },
                            "review-gate",
                        );
                        if !gate_passes {
                            let _ = self.git.safe_cleanup_worktree(&ro_wt.path);
                            let _ = self.store.send_tell(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                "review-gate",
                                "pre-review gate failed",
                            );
                        } else {
                            let rev_actor = format!("reviewer:codex:r{round_hint}");
                            if let Ok(round) = self.store.start_review_round(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                &sha,
                                &rev_actor,
                                &ro_wt.path,
                                None,
                            ) {
                                if let Ok(opened) = self
                                    .herdr
                                    .open_or_reuse_pane(&OpenPaneRequest {
                                        worktree_path: ro_wt.path.clone(),
                                        agent_name: format!("rev-{tid}-r{round}"),
                                        tab_label: format!("rev r{round}"),
                                        env: BTreeMap::new(),
                                        focus: false,
                                    })
                                    .await
                                {
                                    if let Ok((_ev, tok)) = self.store.record_dispatch(
                                        self.clock.as_ref(),
                                        self.ids.as_ref(),
                                        &tid,
                                        DispatchMode::Verify,
                                        &rev_actor,
                                        &opened.pane_id,
                                        &ro_wt.path,
                                        Some(round),
                                    ) {
                                        self.reviewer_tokens.insert(tid.clone(), tok);
                                        self.review_worktrees.insert(tid, ro_wt.path);
                                    }
                                }
                            }
                        }
                    }
                }
            }
            SimAction::ReviewVerdict { task_idx, outcome } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let rev_tok = self.reviewer_tokens.get(&tid).cloned();
                    let label = match outcome % 3 {
                        0 => "pass",
                        1 => "fail",
                        _ => "unverifiable",
                    };
                    let _ = self.store.submit_review_verdict(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "reviewer:codex:r1",
                        label,
                        rev_tok.as_deref(),
                    );
                }
            }
            SimAction::AttestClose { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let _ = self.store.attest_close(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "operator",
                        None,
                        None,
                    );
                }
            }
            SimAction::OperatorClose { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let _ = self.store.close_by_operator(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "operator",
                        "operator override",
                        None,
                    );
                }
            }
            SimAction::SendAndDrainHook { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    let _ = self.store.send_tell(
                        self.clock.as_ref(),
                        self.ids.as_ref(),
                        &tid,
                        "sibling",
                        "heads up",
                    );
                    let first = self.store.drain_hook_messages(&tid);
                    let second = self.store.drain_hook_messages(&tid);
                    if !first.is_empty() && !second.is_empty() {
                        return Err(format!(
                            "hook drain re-delivered already-drained messages on {tid}: {second:?}"
                        ));
                    }
                }
            }
            SimAction::Cleanup { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    if let Some(t) = self.store.tasks.get(&tid) {
                        if t.agg.status == qm_core::TaskStatus::Closed {
                            let pane_status = self
                                .worker_panes
                                .get(&tid)
                                .and_then(|pid| self.herdr.pane(pid))
                                .filter(|p| !p.closed)
                                .and_then(|p| p.agent_status);
                            let decision = evaluate_cleanup_worker_teardown(
                                pane_status.as_deref().unwrap_or("stopped"),
                                t.closed_at,
                                self.clock.now_micros(),
                                Duration::from_secs(DEFAULT_CLEANUP_IDLE_GRACE_SECS),
                            );
                            let outcome = if !decision.blocks_teardown() {
                                if let Some(pid) = self.worker_panes.get(&tid) {
                                    let _ = self.herdr.close_pane(pid).await;
                                }
                                if let Some(rev_wt) = self.review_worktrees.get(&tid) {
                                    let _ = self.git.safe_cleanup_worktree(rev_wt);
                                }
                                match self
                                    .worker_worktrees
                                    .get(&tid)
                                    .map(|wt| self.git.safe_cleanup_worktree(wt))
                                {
                                    Some(Err(_)) => CleanupOverallOutcome::Preserved,
                                    _ => CleanupOverallOutcome::Cleaned,
                                }
                            } else {
                                CleanupOverallOutcome::SkippedLiveWorker
                            };
                            let _ = self.store.record_cleanup(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                "cleanup",
                                outcome,
                            );
                        }
                    }
                }
            }
            SimAction::AdvanceClock { secs } => {
                self.clock.advance(Duration::from_secs(secs.min(86_400)));
            }
            SimAction::CrashWorkerPane { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    if let Some(pid) = self.worker_panes.get(&tid) {
                        self.herdr.crash_pane(pid);
                    }
                }
            }
            SimAction::AttemptSpoofedWorkerAttest { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    if let Some(tok) = self.worker_tokens.get(&tid).cloned() {
                        // Even with QUARTERMASTER_TASK unset, a worker session token
                        // MUST NEVER succeed at attest_close or close_by_operator!
                        if self
                            .store
                            .attest_close(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                "spoofed-operator",
                                None,
                                Some(&tok),
                            )
                            .is_ok()
                        {
                            return Err(format!(
                                "SECURITY VIOLATION: worker session token attested {tid}!"
                            ));
                        }
                        if self
                            .store
                            .close_by_operator(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                "spoofed-operator",
                                "spoof",
                                Some(&tok),
                            )
                            .is_ok()
                        {
                            return Err(format!(
                                "SECURITY VIOLATION: worker session token ran operator close on {tid}!"
                            ));
                        }
                    }
                }
            }
            SimAction::AttemptSpoofedSelfReview { task_idx } => {
                if let Some(tid) = self.pick_task(task_idx) {
                    if let Some(tok) = self.worker_tokens.get(&tid).cloned() {
                        // Even with spoofed `--actor reviewer:fake`, a worker session
                        // token MUST NEVER succeed at submitting a review verdict!
                        if self
                            .store
                            .submit_review_verdict(
                                self.clock.as_ref(),
                                self.ids.as_ref(),
                                &tid,
                                "reviewer:fake",
                                "pass",
                                Some(&tok),
                            )
                            .is_ok()
                        {
                            return Err(format!(
                                "SECURITY VIOLATION: worker session token submitted self-review verdict on {tid}!"
                            ));
                        }
                    }
                }
            }
        }

        // Assert ALL global invariants unconditionally after every single step!
        self.store.assert_invariants(self.git.as_ref())
    }
}
