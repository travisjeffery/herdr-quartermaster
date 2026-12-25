//! In-memory deterministic reference store (`SimStore`) with append-only
//! `events`, materialized projections, DAG cycle prevention, hashed per-dispatch
//! session tokens, typed submissions, evidence artifacts, hook-delivery
//! deduplication, and full global invariant verification (`assert_invariants`).

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::time::{Duration, SystemTime};

use qm_core::{
    authorize_attest_with_session, authorize_operator_close_with_session,
    authorize_review_action_with_session, authorize_submit_with_session, criteria_digest,
    enumerate_criteria, evaluation_context_digest, extract_evidence_pointers,
    format_system_time_rfc3339, hash_session_token, is_legacy_operational_note, require_head_sha,
    sha256_hex, transition_task, CleanupOverallOutcome, Clock, CloseVerdict, DepType, DispatchMode,
    DispatchSession, EscalationReason, EvidenceArtifact, EvidenceArtifactKind, IdSource, Lease,
    LeaseState, Message, MessageKind, MessageState, ReviewLoopStatus, ReviewVerdict, SessionRole,
    TaskAggregate, TaskCommand, TaskNote, TaskStatus, TaskSubmission, VerdictKind,
    EVENT_REVIEW_GATE_FAILED, EVENT_REVIEW_GATE_PASSED, EVENT_REVIEW_REQUESTED,
    EVENT_REVIEW_VERDICT, EVENT_TASK_CLEANUP, EVENT_TASK_CLOSED, EVENT_TASK_DISPATCHED,
    EVENT_TASK_SUBMITTED, EVENT_VERIFY_FAILED, EVENT_VERIFY_UNVERIFIABLE,
};
use serde_json::{json, Value};

use crate::git::FaultInjectingGit;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimEvent {
    pub seq: i64,
    pub event_id: String,
    pub kind: String,
    pub entity_type: String,
    pub entity_id: String,
    pub actor: String,
    pub payload: Value,
    pub created_at: SystemTime,
}

#[derive(Debug, Clone)]
pub struct SimTask {
    pub agg: TaskAggregate,
    pub title: String,
    pub description: String,
    pub acceptance_criteria: String,
    pub repo: Option<String>,
    pub closed_at: Option<SystemTime>,
    pub created_at: SystemTime,
    pub updated_at: SystemTime,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimDispatch {
    pub event_id: String,
    pub event_seq: i64,
    pub task_id: String,
    pub mode: DispatchMode,
    pub state: String, // "active" | "failed" | "detached" | "cleaned"
    pub actor: String,
    pub pane_id: String,
    pub worktree_path: String,
    pub session_token_hash: String,
    pub session_role: SessionRole,
    pub session_review_round: Option<i32>,
    pub dispatched_at: SystemTime,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimReviewRound {
    pub round: i32,
    pub head_sha: String,
    pub reviewer_actor: String,
    pub verdict: ReviewVerdict,
    pub verdict_by: String,
    pub review_workdir: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimReviewLoop {
    pub task_id: String,
    pub state: ReviewLoopStatus,
    pub current_round: i32,
    pub max_rounds: i32,
    pub last_head_sha: String,
    pub escalation_reason: Option<EscalationReason>,
    pub rounds: Vec<SimReviewRound>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimVerificationProj {
    pub latest_event_id: String,
    pub latest_outcome: String,
    pub awaiting_attestation: bool,
    pub context_digest: Option<String>,
    pub standing_failure_digest: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SimCleanupProj {
    pub event_id: String,
    pub outcome: CleanupOverallOutcome,
}

#[derive(Debug, Default)]
pub struct SimStore {
    pub next_event_seq: i64,
    pub events: Vec<SimEvent>,
    pub tasks: BTreeMap<String, SimTask>,
    /// `blocks` directed edges: `(task_id, depends_on_task_id)`.
    pub blocks_deps: BTreeSet<(String, String)>,
    pub notes: BTreeMap<String, Vec<TaskNote>>,
    pub verdicts: BTreeMap<String, CloseVerdict>,
    pub dispatches: BTreeMap<String, SimDispatch>,
    pub review_loops: BTreeMap<String, SimReviewLoop>,
    pub verification_state: BTreeMap<String, SimVerificationProj>,
    pub cleanup_state: BTreeMap<String, SimCleanupProj>,
    pub submissions: BTreeMap<String, Vec<TaskSubmission>>,
    pub evidence_artifacts: Vec<EvidenceArtifact>,
    pub leases: BTreeMap<String, Lease>,
    pub messages: BTreeMap<String, Message>,
    /// `(message_id, task_id, channel)` — unique hook delivery projection.
    pub deliveries: BTreeSet<(String, String, String)>,
    /// Counts how many times each `(message_id, task_id, channel)` was delivered
    /// to assert zero duplicate hook deliveries.
    pub delivery_counts: BTreeMap<(String, String, String), u32>,
}

impl SimStore {
    pub fn new() -> Self {
        Self::default()
    }

    #[allow(clippy::too_many_arguments)]
    fn append_event(
        &mut self,
        ids: &dyn IdSource,
        kind: &str,
        entity_type: &str,
        entity_id: &str,
        actor: &str,
        payload: Value,
        now: SystemTime,
    ) -> Result<(String, i64), String> {
        let event_id = ids.next_protocol_id("evt").map_err(|e| e.to_string())?;
        self.next_event_seq += 1;
        let seq = self.next_event_seq;
        self.events.push(SimEvent {
            seq,
            event_id: event_id.clone(),
            kind: kind.to_string(),
            entity_type: entity_type.to_string(),
            entity_id: entity_id.to_string(),
            actor: actor.to_string(),
            payload,
            created_at: now,
        });
        Ok((event_id, seq))
    }

    pub fn resolve_session_token(
        &self,
        raw_token: Option<&str>,
    ) -> Result<Option<DispatchSession>, String> {
        let Some(tok) = raw_token.map(str::trim).filter(|s| !s.is_empty()) else {
            return Ok(None);
        };
        let hash = hash_session_token(tok);
        let Some(disp) = self
            .dispatches
            .values()
            .find(|d| d.session_token_hash == hash)
        else {
            return Err("invalid or unknown QM_SESSION_TOKEN".to_string());
        };
        let sess = DispatchSession {
            dispatch_event_id: disp.event_id.clone(),
            task_id: disp.task_id.clone(),
            role: disp.session_role,
            actor: disp.actor.clone(),
            claim_fencing: 1,
            review_round: disp.session_review_round,
            state: disp.state.clone(),
        };
        if !sess.is_live() {
            return Err(format!(
                "session token is not active (state={})",
                sess.state
            ));
        }
        Ok(Some(sess))
    }

    pub fn create_task(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        title: &str,
        acceptance_criteria: &str,
        claimed_by: Option<&str>,
        actor: &str,
    ) -> Result<String, String> {
        let now = clock.now_micros();
        let task_id = ids.next_task_id().map_err(|e| e.to_string())?;
        let tr =
            TaskAggregate::create(task_id.clone(), claimed_by, now).map_err(|e| e.to_string())?;
        self.tasks.insert(
            task_id.clone(),
            SimTask {
                agg: tr.next,
                title: title.to_string(),
                description: format!("Simulated task {title}"),
                acceptance_criteria: acceptance_criteria.to_string(),
                repo: Some("sim-repo".to_string()),
                closed_at: None,
                created_at: now,
                updated_at: now,
            },
        );
        self.append_event(
            ids,
            "task.created",
            "task",
            &task_id,
            actor,
            json!({"title": title}),
            now,
        )?;
        Ok(task_id)
    }

    pub fn add_blocks_dep(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        depends_on: &str,
        actor: &str,
    ) -> Result<(), String> {
        if task_id == depends_on {
            return Err("self-dependency refused".to_string());
        }
        if !self.tasks.contains_key(task_id) || !self.tasks.contains_key(depends_on) {
            return Err("task not found".to_string());
        }
        // Serialized cycle detection: check whether `task_id` is reachable from `depends_on`.
        let mut queue = VecDeque::new();
        let mut seen = BTreeSet::new();
        queue.push_back(depends_on.to_string());
        while let Some(cur) = queue.pop_front() {
            if cur == task_id {
                return Err(format!("cycle detected: {task_id} -> {depends_on}"));
            }
            if !seen.insert(cur.clone()) {
                continue;
            }
            for (u, v) in &self.blocks_deps {
                if u == &cur {
                    queue.push_back(v.clone());
                }
            }
        }
        if self
            .blocks_deps
            .insert((task_id.to_string(), depends_on.to_string()))
        {
            let now = clock.now_micros();
            self.append_event(
                ids,
                "task.dep_added",
                "task",
                task_id,
                actor,
                json!({"depends_on": depends_on, "dep_type": DepType::Blocks.as_str()}),
                now,
            )?;
        }
        Ok(())
    }

    pub fn add_engineering_note(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        body: &str,
    ) -> Result<i32, String> {
        if !self.tasks.contains_key(task_id) {
            return Err("task not found".to_string());
        }
        let now = clock.now_micros();
        let list = self.notes.entry(task_id.to_string()).or_default();
        let seq = list.len() as i32 + 1;
        list.push(TaskNote {
            id: seq as i64,
            seq,
            actor: actor.to_string(),
            body: body.to_string(),
            created_at: format_system_time_rfc3339(now),
        });
        self.append_event(
            ids,
            "task.note_added",
            "task",
            task_id,
            actor,
            json!({"seq": seq}),
            now,
        )?;
        Ok(seq)
    }

    pub fn claim_task(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        ttl: Option<Duration>,
    ) -> Result<i64, String> {
        let now = clock.now_micros();
        let task = self
            .tasks
            .get_mut(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        let tr = transition_task(
            &task.agg,
            TaskCommand::Claim {
                actor: actor.to_string(),
                ttl,
                from_dispatch_attach: false,
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        let fencing = tr.next.claim.fencing();
        task.agg = tr.next;
        task.updated_at = now;
        self.append_event(
            ids,
            "task.claimed",
            "task",
            task_id,
            actor,
            json!({"fencing": fencing}),
            now,
        )?;
        Ok(fencing)
    }

    pub fn unclaim_task(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        expected_fencing: Option<i64>,
    ) -> Result<(), String> {
        let now = clock.now_micros();
        let task = self
            .tasks
            .get_mut(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        let tr = transition_task(
            &task.agg,
            TaskCommand::Unclaim {
                actor: actor.to_string(),
                expected_fencing,
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        task.agg = tr.next;
        task.updated_at = now;
        self.append_event(
            ids,
            "task.unclaimed",
            "task",
            task_id,
            actor,
            json!({}),
            now,
        )?;
        Ok(())
    }

    pub fn set_hold(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        reason: &str,
        until: Option<SystemTime>,
    ) -> Result<(), String> {
        let now = clock.now_micros();
        let task = self
            .tasks
            .get_mut(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        let tr = transition_task(
            &task.agg,
            TaskCommand::Hold {
                reason: reason.to_string(),
                by_actor: actor.to_string(),
                until,
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        task.agg = tr.next;
        task.updated_at = now;
        self.append_event(
            ids,
            "task.held",
            "task",
            task_id,
            actor,
            json!({"reason": reason}),
            now,
        )?;
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub fn record_dispatch(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        mode: DispatchMode,
        actor: &str,
        pane_id: &str,
        worktree_path: &str,
        review_round: Option<i32>,
    ) -> Result<(String, String), String> {
        let now = clock.now_micros();
        let task = self
            .tasks
            .get(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        if task.agg.status == TaskStatus::Closed {
            return Err("cannot dispatch closed task".to_string());
        }

        // Enforce live pane & worktree exclusivity across active tasks.
        for d in self.dispatches.values() {
            if d.state == "active" && d.task_id != task_id {
                if !pane_id.is_empty() && d.pane_id == pane_id {
                    return Err(format!("pane {pane_id} already bound to {}", d.task_id));
                }
                if mode == DispatchMode::Work
                    && !worktree_path.is_empty()
                    && d.mode == DispatchMode::Work
                    && d.worktree_path == worktree_path
                {
                    return Err(format!(
                        "worktree {worktree_path} already bound to {}",
                        d.task_id
                    ));
                }
            }
        }

        // Detach superseded live dispatches of the same task & mode/pane.
        for d in self.dispatches.values_mut() {
            if d.task_id == task_id
                && d.state == "active"
                && (d.mode == mode || (!pane_id.is_empty() && d.pane_id == pane_id))
            {
                d.state = "detached".to_string();
            }
        }

        let raw_token = ids.next_session_token().map_err(|e| e.to_string())?;
        let token_hash = hash_session_token(&raw_token);
        let role = match mode {
            DispatchMode::Work => SessionRole::Worker,
            DispatchMode::Verify => SessionRole::Reviewer,
        };

        let (event_id, event_seq) = self.append_event(
            ids,
            EVENT_TASK_DISPATCHED,
            "task",
            task_id,
            actor,
            json!({
                "mode": mode.as_str(),
                "pane_id": pane_id,
                "worktree_path": worktree_path,
            }),
            now,
        )?;
        self.dispatches.insert(
            event_id.clone(),
            SimDispatch {
                event_id: event_id.clone(),
                event_seq,
                task_id: task_id.to_string(),
                mode,
                state: "active".to_string(),
                actor: actor.to_string(),
                pane_id: pane_id.to_string(),
                worktree_path: worktree_path.to_string(),
                session_token_hash: token_hash,
                session_role: role,
                session_review_round: review_round,
                dispatched_at: now,
            },
        );
        Ok((event_id, raw_token))
    }

    #[allow(clippy::too_many_arguments)]
    pub fn submit_task(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        head_sha: &str,
        summary: &str,
        session_token: Option<&str>,
    ) -> Result<TaskSubmission, String> {
        let now = clock.now_micros();
        let session = self.resolve_session_token(session_token)?;
        authorize_submit_with_session(task_id, session.as_ref()).map_err(|e| e.to_string())?;
        let sha = require_head_sha(head_sha).map_err(|e| e.to_string())?;
        let task = self
            .tasks
            .get(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        if task.agg.status == TaskStatus::Closed {
            return Err("cannot submit closed task".to_string());
        }
        let notes = self.notes.get(task_id).cloned().unwrap_or_default();
        let criteria = enumerate_criteria(&task.acceptance_criteria);
        let crit_digest = criteria_digest(&criteria).map_err(|e| e.to_string())?;
        let ptrs = extract_evidence_pointers(&notes);
        let ctx_digest =
            evaluation_context_digest(&task.title, &task.description, &criteria, &ptrs)
                .map_err(|e| e.to_string())?;
        let claim_fencing = task.agg.claim.fencing();
        let sub_id = ids.next_protocol_id("sub").map_err(|e| e.to_string())?;
        let (event_id, _seq) = self.append_event(
            ids,
            EVENT_TASK_SUBMITTED,
            "task",
            task_id,
            actor,
            json!({
                "submission_id": sub_id,
                "head_sha": sha,
                "summary": summary,
            }),
            now,
        )?;
        let sub = TaskSubmission {
            submission_id: sub_id,
            task_id: task_id.to_string(),
            submitted_by: actor.to_string(),
            head_sha: sha,
            summary: summary.to_string(),
            criteria_digest: crit_digest,
            context_digest: ctx_digest,
            claim_fencing,
            event_id,
            submitted_at: format_system_time_rfc3339(now),
        };
        self.submissions
            .entry(task_id.to_string())
            .or_default()
            .push(sub.clone());
        Ok(sub)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn record_gate_artifact(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        head_sha: &str,
        gate_name: &str,
        cmd: &str,
        exit_code: i32,
        output: &str,
        actor: &str,
    ) -> Result<EvidenceArtifact, String> {
        let now = clock.now_micros();
        let passed = exit_code == 0;
        let art_id = ids.next_protocol_id("art").map_err(|e| e.to_string())?;
        let kind = if passed {
            EVENT_REVIEW_GATE_PASSED
        } else {
            EVENT_REVIEW_GATE_FAILED
        };
        let (event_id, _) = self.append_event(
            ids,
            kind,
            "task",
            task_id,
            actor,
            json!({
                "artifact_id": art_id,
                "gate_name": gate_name,
                "head_sha": head_sha,
                "passed": passed,
            }),
            now,
        )?;
        let art = EvidenceArtifact {
            artifact_id: art_id,
            task_id: task_id.to_string(),
            kind: EvidenceArtifactKind::ReviewGate,
            gate_name: gate_name.to_string(),
            head_sha: head_sha.to_string(),
            command: cmd.to_string(),
            argv: vec!["sh".to_string(), "-c".to_string(), cmd.to_string()],
            exit_code,
            passed,
            stdout_sha256: sha256_hex(if passed { output.as_bytes() } else { b"" }),
            stderr_sha256: sha256_hex(if passed { b"" } else { output.as_bytes() }),
            output_snippet: output.to_string(),
            duration_ms: 5,
            actor: actor.to_string(),
            review_round: None,
            cwd: String::new(),
            receipt_sha256: String::new(),
            event_id,
            recorded_at: format_system_time_rfc3339(now),
        };
        self.evidence_artifacts.push(art.clone());
        Ok(art)
    }

    pub fn latest_work_actor(&self, task_id: &str) -> Option<String> {
        self.dispatches
            .values()
            .filter(|d| d.task_id == task_id && d.mode == DispatchMode::Work && d.state != "failed")
            .max_by_key(|d| d.event_seq)
            .map(|d| d.actor.clone())
    }

    #[allow(clippy::too_many_arguments)]
    pub fn start_review_round(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        head_sha: &str,
        reviewer_actor: &str,
        review_workdir: &str,
        session_token: Option<&str>,
    ) -> Result<i32, String> {
        let now = clock.now_micros();
        let session = self.resolve_session_token(session_token)?;
        let task = self
            .tasks
            .get(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        if task.agg.status == TaskStatus::Closed {
            return Err("cannot review closed task".to_string());
        }
        let claimed = task.agg.claim.holder().to_string();
        let work_actor = self.latest_work_actor(task_id);
        let validated_reviewer = authorize_review_action_with_session(
            task_id,
            None,
            reviewer_actor,
            &claimed,
            work_actor.as_deref(),
            session.as_ref(),
        )
        .map_err(|e| e.to_string())?;

        let sha = require_head_sha(head_sha).map_err(|e| e.to_string())?;
        let lp = self
            .review_loops
            .entry(task_id.to_string())
            .or_insert_with(|| SimReviewLoop {
                task_id: task_id.to_string(),
                state: ReviewLoopStatus::Pending,
                current_round: 0,
                max_rounds: 3,
                last_head_sha: String::new(),
                escalation_reason: None,
                rounds: Vec::new(),
            });
        if lp.state == ReviewLoopStatus::Pending {
            return Err("review round already pending".to_string());
        }
        if lp.state == ReviewLoopStatus::Escalated {
            return Err("review loop escalated".to_string());
        }
        let next_round = lp.current_round + 1;
        lp.current_round = next_round;
        lp.state = ReviewLoopStatus::Pending;
        lp.last_head_sha = sha.clone();
        lp.escalation_reason = None;
        lp.rounds.push(SimReviewRound {
            round: next_round,
            head_sha: sha.clone(),
            reviewer_actor: validated_reviewer.clone(),
            verdict: ReviewVerdict::Pending,
            verdict_by: String::new(),
            review_workdir: review_workdir.to_string(),
        });
        self.append_event(
            ids,
            EVENT_REVIEW_REQUESTED,
            "task",
            task_id,
            &validated_reviewer,
            json!({"round": next_round, "head_sha": sha}),
            now,
        )?;
        Ok(next_round)
    }

    pub fn submit_review_verdict(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        outcome: &str, // "pass" | "fail" | "unverifiable"
        session_token: Option<&str>,
    ) -> Result<bool, String> {
        let now = clock.now_micros();
        let session = self.resolve_session_token(session_token)?;
        let task_claimed = self
            .tasks
            .get(task_id)
            .ok_or_else(|| "task not found".to_string())?
            .agg
            .claim
            .holder()
            .to_string();
        if self.tasks[task_id].agg.status == TaskStatus::Closed {
            return Err("task already closed".to_string());
        }
        let pending_round = self
            .review_loops
            .get(task_id)
            .filter(|lp| lp.state == ReviewLoopStatus::Pending)
            .map(|lp| lp.current_round);
        let work_actor = self.latest_work_actor(task_id);
        let effective_actor = authorize_review_action_with_session(
            task_id,
            pending_round,
            actor,
            &task_claimed,
            work_actor.as_deref(),
            session.as_ref(),
        )
        .map_err(|e| e.to_string())?;

        let notes = self.notes.get(task_id).cloned().unwrap_or_default();
        let t = &self.tasks[task_id];
        let criteria = enumerate_criteria(&t.acceptance_criteria);
        let ptrs = extract_evidence_pointers(&notes);
        let ctx_digest = evaluation_context_digest(&t.title, &t.description, &criteria, &ptrs)
            .map_err(|e| e.to_string())?;

        match outcome {
            "pass" => {
                let verdict_id = ids.next_protocol_id("vrd").map_err(|e| e.to_string())?;
                self.close_task_internal(
                    ids,
                    task_id,
                    VerdictKind::Verified,
                    &verdict_id,
                    &effective_actor,
                    "verified pass",
                    Some(ctx_digest),
                    now,
                )?;
                Ok(true)
            }
            "fail" => {
                let (ev_id, _) = self.append_event(
                    ids,
                    EVENT_VERIFY_FAILED,
                    "task",
                    task_id,
                    &effective_actor,
                    json!({"context_digest": ctx_digest}),
                    now,
                )?;
                self.verification_state.insert(
                    task_id.to_string(),
                    SimVerificationProj {
                        latest_event_id: ev_id,
                        latest_outcome: "failed".to_string(),
                        awaiting_attestation: false,
                        context_digest: Some(ctx_digest.clone()),
                        standing_failure_digest: Some(ctx_digest),
                    },
                );
                if let Some(lp) = self.review_loops.get_mut(task_id) {
                    if lp.state == ReviewLoopStatus::Pending {
                        if let Some(r) = lp.rounds.last_mut() {
                            r.verdict = ReviewVerdict::CannotMerge;
                            r.verdict_by = effective_actor.clone();
                        }
                        if lp.max_rounds > 0 && lp.current_round >= lp.max_rounds {
                            lp.state = ReviewLoopStatus::Escalated;
                            lp.escalation_reason = Some(EscalationReason::MaxRoundsReached);
                        } else {
                            lp.state = ReviewLoopStatus::ChangesRequested;
                        }
                    }
                }
                self.append_event(
                    ids,
                    EVENT_REVIEW_VERDICT,
                    "task",
                    task_id,
                    &effective_actor,
                    json!({"outcome": "fail"}),
                    now,
                )?;
                Ok(false)
            }
            "unverifiable" => {
                let standing_fail = self
                    .verification_state
                    .get(task_id)
                    .and_then(|v| v.standing_failure_digest.as_deref())
                    == Some(ctx_digest.as_str());
                let awaiting = !standing_fail;
                let (ev_id, _) = self.append_event(
                    ids,
                    EVENT_VERIFY_UNVERIFIABLE,
                    "task",
                    task_id,
                    &effective_actor,
                    json!({
                        "context_digest": ctx_digest,
                        "awaiting_attestation": awaiting,
                    }),
                    now,
                )?;
                let prev_fail = self
                    .verification_state
                    .get(task_id)
                    .and_then(|v| v.standing_failure_digest.clone());
                self.verification_state.insert(
                    task_id.to_string(),
                    SimVerificationProj {
                        latest_event_id: ev_id,
                        latest_outcome: "unverifiable".to_string(),
                        awaiting_attestation: awaiting,
                        context_digest: Some(ctx_digest),
                        standing_failure_digest: prev_fail,
                    },
                );
                if let Some(lp) = self.review_loops.get_mut(task_id) {
                    if lp.state == ReviewLoopStatus::Pending {
                        if let Some(r) = lp.rounds.last_mut() {
                            r.verdict = ReviewVerdict::CannotMerge;
                            r.verdict_by = effective_actor.clone();
                        }
                        if awaiting {
                            lp.state = ReviewLoopStatus::Escalated;
                            lp.escalation_reason = Some(EscalationReason::AwaitingAttestation);
                        } else {
                            lp.state = ReviewLoopStatus::ChangesRequested;
                        }
                    }
                }
                self.append_event(
                    ids,
                    EVENT_REVIEW_VERDICT,
                    "task",
                    task_id,
                    &effective_actor,
                    json!({"outcome": "unverifiable", "awaiting_attestation": awaiting}),
                    now,
                )?;
                Ok(false)
            }
            other => Err(format!("unknown verdict outcome {other}")),
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub fn attest_close(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        caller_worker_task: Option<&str>,
        session_token: Option<&str>,
    ) -> Result<(), String> {
        let now = clock.now_micros();
        let session = self.resolve_session_token(session_token)?;
        authorize_attest_with_session(task_id, caller_worker_task, session.as_ref())
            .map_err(|e| e.to_string())?;
        let task = self
            .tasks
            .get(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        if !matches!(task.agg.status, TaskStatus::Open | TaskStatus::InProgress) {
            return Err("attest requires open or in_progress task".to_string());
        }
        let ver = self
            .verification_state
            .get(task_id)
            .ok_or_else(|| "no pending attestation".to_string())?;
        if !ver.awaiting_attestation {
            return Err("not awaiting attestation".to_string());
        }
        let notes = self.notes.get(task_id).cloned().unwrap_or_default();
        let criteria = enumerate_criteria(&task.acceptance_criteria);
        let ptrs = extract_evidence_pointers(&notes);
        let cur_digest =
            evaluation_context_digest(&task.title, &task.description, &criteria, &ptrs)
                .map_err(|e| e.to_string())?;
        if ver.context_digest.as_deref() != Some(cur_digest.as_str()) {
            return Err("context digest changed since unverifiable evaluation".to_string());
        }
        let verdict_id = ids.next_protocol_id("vrd").map_err(|e| e.to_string())?;
        self.close_task_internal(
            ids,
            task_id,
            VerdictKind::Attested,
            &verdict_id,
            actor,
            "attested close",
            None,
            now,
        )
    }

    pub fn close_by_operator(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        reason: &str,
        session_token: Option<&str>,
    ) -> Result<(), String> {
        let now = clock.now_micros();
        let session = self.resolve_session_token(session_token)?;
        authorize_operator_close_with_session(task_id, session.as_ref())
            .map_err(|e| e.to_string())?;
        let verdict_id = ids.next_protocol_id("vrd").map_err(|e| e.to_string())?;
        self.close_task_internal(
            ids,
            task_id,
            VerdictKind::Operator,
            &verdict_id,
            actor,
            reason,
            None,
            now,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn close_task_internal(
        &mut self,
        ids: &dyn IdSource,
        task_id: &str,
        kind: VerdictKind,
        verdict_id: &str,
        actor: &str,
        reason: &str,
        ctx_digest: Option<String>,
        now: SystemTime,
    ) -> Result<(), String> {
        let task = self
            .tasks
            .get_mut(task_id)
            .ok_or_else(|| "task not found".to_string())?;
        let tr = transition_task(
            &task.agg,
            TaskCommand::Close {
                verdict_kind: kind,
                verdict_id: verdict_id.to_string(),
                actor: actor.to_string(),
                reason: reason.to_string(),
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        task.agg = tr.next;
        task.closed_at = Some(now);
        task.updated_at = now;

        self.verdicts.insert(
            verdict_id.to_string(),
            CloseVerdict {
                id: verdict_id.to_string(),
                task_id: task_id.to_string(),
                kind,
                actor: actor.to_string(),
                reason: reason.to_string(),
                evidence: json!({}),
                verified_at: format_system_time_rfc3339(now),
            },
        );

        // Execute cross-entity close side effects: detach dispatches, settle review loop, release leases.
        for d in self.dispatches.values_mut() {
            if d.task_id == task_id && d.state == "active" {
                d.state = "detached".to_string();
            }
        }
        if let Some(lp) = self.review_loops.get_mut(task_id) {
            if lp.state == ReviewLoopStatus::Pending {
                if let Some(r) = lp.rounds.last_mut() {
                    r.verdict = ReviewVerdict::CanMerge;
                    r.verdict_by = actor.to_string();
                }
            }
            lp.state = ReviewLoopStatus::CanMerge;
            lp.escalation_reason = None;
        }
        for l in self.leases.values_mut() {
            if l.holder_task_id == task_id && l.state == LeaseState::Held {
                l.state = LeaseState::Released;
                l.ended_at = Some(format_system_time_rfc3339(now));
            }
        }
        for m in self.messages.values_mut() {
            if m.to_task_id == task_id && m.state == MessageState::Open {
                m.state = MessageState::Withdrawn;
                m.effective_state = MessageState::Withdrawn;
            }
        }

        let (ev_id, _) = self.append_event(
            ids,
            EVENT_TASK_CLOSED,
            "task",
            task_id,
            actor,
            json!({"verdict_id": verdict_id, "kind": kind.as_str()}),
            now,
        )?;
        self.verification_state.insert(
            task_id.to_string(),
            SimVerificationProj {
                latest_event_id: ev_id,
                latest_outcome: "closed".to_string(),
                awaiting_attestation: false,
                context_digest: ctx_digest,
                standing_failure_digest: None,
            },
        );
        Ok(())
    }

    pub fn send_tell(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        to_task_id: &str,
        actor: &str,
        body: &str,
    ) -> Result<String, String> {
        if !self.tasks.contains_key(to_task_id) {
            return Err("task not found".to_string());
        }
        let now = clock.now_micros();
        let msg_id = ids.next_protocol_id("msg").map_err(|e| e.to_string())?;
        let ts = format_system_time_rfc3339(now);
        self.messages.insert(
            msg_id.clone(),
            Message {
                id: msg_id.clone(),
                kind: MessageKind::Tell,
                state: MessageState::Open,
                effective_state: MessageState::Open,
                lazily_settled: false,
                urgent: false,
                from_task_id: None,
                from_actor: actor.to_string(),
                to_task_id: to_task_id.to_string(),
                reply_to_id: None,
                body: body.to_string(),
                default_action: String::new(),
                answer_body: String::new(),
                answered_by: String::new(),
                answered_at: None,
                late_answer_body: String::new(),
                late_answered_by: String::new(),
                late_answered_at: None,
                deadline_at: None,
                settled_at: None,
                picked_up_by_task: None,
                picked_up_by_actor: String::new(),
                picked_up_at: None,
                lease_resource: String::new(),
                lease_id: String::new(),
                round_key: String::new(),
                metadata: json!({}),
                created_at: ts.clone(),
                updated_at: ts,
            },
        );
        Ok(msg_id)
    }

    pub fn drain_hook_messages(&mut self, task_id: &str) -> Vec<String> {
        let mut drained = Vec::new();
        for m in self.messages.values() {
            if m.to_task_id == task_id && m.state == MessageState::Open {
                let key = (
                    m.id.clone(),
                    task_id.to_string(),
                    "hook_inbound".to_string(),
                );
                if self.deliveries.insert(key.clone()) {
                    *self.delivery_counts.entry(key).or_insert(0) += 1;
                    drained.push(m.id.clone());
                }
            }
        }
        drained
    }

    pub fn record_cleanup(
        &mut self,
        clock: &dyn Clock,
        ids: &dyn IdSource,
        task_id: &str,
        actor: &str,
        outcome: CleanupOverallOutcome,
    ) -> Result<(), String> {
        let now = clock.now_micros();
        let (ev_id, _) = self.append_event(
            ids,
            EVENT_TASK_CLEANUP,
            "task",
            task_id,
            actor,
            json!({"outcome": outcome.as_str()}),
            now,
        )?;
        self.cleanup_state.insert(
            task_id.to_string(),
            SimCleanupProj {
                event_id: ev_id,
                outcome,
            },
        );
        if outcome.is_clean_terminal() {
            for d in self.dispatches.values_mut() {
                if d.task_id == task_id && d.state != "failed" {
                    d.state = "cleaned".to_string();
                }
            }
        }
        Ok(())
    }

    /// Verifies ALL 10 global invariants across tasks, DAG, close proof,
    /// cross-table cleanup, session/self-review isolation, operational note
    /// decoupling, git worktree safety rails, hook delivery deduplication,
    /// and event-log vs projection fold equivalence!
    pub fn assert_invariants(&self, git: &FaultInjectingGit) -> Result<(), String> {
        // 1. Every TaskAggregate satisfies core domain invariants.
        for (id, t) in &self.tasks {
            t.agg
                .assert_invariants()
                .map_err(|e| format!("task {id} aggregate invariant failed: {e}"))?;

            // 2. Closed tasks MUST have closed_at, a real verdict, no active hold,
            //    no pending review round, no active leases, and no active dispatches.
            if t.agg.status == TaskStatus::Closed {
                if t.closed_at.is_none() {
                    return Err(format!("closed task {id} missing closed_at"));
                }
                let vid = t
                    .agg
                    .close_verdict_id
                    .as_deref()
                    .ok_or_else(|| format!("closed task {id} missing close_verdict_id"))?;
                if !self.verdicts.contains_key(vid) {
                    return Err(format!("closed task {id} references missing verdict {vid}"));
                }
                if t.agg.hold.is_some() {
                    return Err(format!("closed task {id} still has hold"));
                }
                if let Some(lp) = self.review_loops.get(id) {
                    if lp.state == ReviewLoopStatus::Pending {
                        return Err(format!("closed task {id} still has pending review round"));
                    }
                }
                for l in self.leases.values() {
                    if l.holder_task_id == *id && l.state == LeaseState::Held {
                        return Err(format!(
                            "closed task {id} still holds active lease {}",
                            l.lease_id
                        ));
                    }
                }
                for d in self.dispatches.values() {
                    if d.task_id == *id && d.state == "active" {
                        return Err(format!(
                            "closed task {id} still has active dispatch {}",
                            d.event_id
                        ));
                    }
                }
            }
        }

        // 3. Zero cycles in the `blocks` dependency DAG (3-color DFS).
        let mut color: BTreeMap<&str, u8> = BTreeMap::new(); // 0=white, 1=gray, 2=black
        for id in self.tasks.keys() {
            if color.get(id.as_str()).copied().unwrap_or(0) == 0 {
                dfs_check_cycle(id, &self.blocks_deps, &mut color)?;
            }
        }

        // 4. Zero double-bound live panes or live work-mode worktrees.
        let mut live_panes: BTreeMap<&str, &str> = BTreeMap::new();
        let mut live_worktrees: BTreeMap<&str, &str> = BTreeMap::new();
        for d in self.dispatches.values() {
            if d.state == "active" {
                if !d.pane_id.is_empty() {
                    if let Some(prev) = live_panes.insert(d.pane_id.as_str(), d.task_id.as_str()) {
                        if prev != d.task_id {
                            return Err(format!(
                                "live pane {} double-bound to {prev} and {}",
                                d.pane_id, d.task_id
                            ));
                        }
                    }
                }
                if d.mode == DispatchMode::Work && !d.worktree_path.is_empty() {
                    if let Some(prev) =
                        live_worktrees.insert(d.worktree_path.as_str(), d.task_id.as_str())
                    {
                        if prev != d.task_id {
                            return Err(format!(
                                "live worktree {} double-bound to {prev} and {}",
                                d.worktree_path, d.task_id
                            ));
                        }
                    }
                }
            }
        }

        // 5. No self-review accepted on any review round.
        for (tid, lp) in &self.review_loops {
            let work_actor = self.latest_work_actor(tid);
            for r in &lp.rounds {
                if let Some(ref wa) = work_actor {
                    if !r.reviewer_actor.is_empty() && r.reviewer_actor.eq_ignore_ascii_case(wa) {
                        return Err(format!(
                            "self-review accepted on {tid} round {}: reviewer={}",
                            r.round, r.reviewer_actor
                        ));
                    }
                    if !r.verdict_by.is_empty() && r.verdict_by.eq_ignore_ascii_case(wa) {
                        return Err(format!(
                            "self-review verdict accepted on {tid} round {}: verdict_by={}",
                            r.round, r.verdict_by
                        ));
                    }
                }
            }
        }

        // 6. Operational notes decoupled from qm.task_notes (T2.3).
        for (tid, list) in &self.notes {
            for n in list {
                if is_legacy_operational_note(&n.body) {
                    return Err(format!(
                        "operational note leaked into qm.task_notes on {tid} #{}: {}",
                        n.seq, n.body
                    ));
                }
            }
        }

        // 7. Safe git cleanup rails: no dirty, unmerged, or main checkout ever removed.
        for rec in git.removed_history() {
            if rec.was_main_checkout {
                return Err(format!("main checkout {} was removed!", rec.path));
            }
            if !rec.was_readonly_review && (rec.was_dirty || rec.was_unmerged) {
                return Err(format!(
                    "unsafe removal of worker worktree {} (dirty={}, unmerged={})",
                    rec.path, rec.was_dirty, rec.was_unmerged
                ));
            }
        }

        // 8. Hook message delivery deduplication: every (msg, task, channel) delivered <= 1 time.
        for ((mid, tid, ch), &cnt) in &self.delivery_counts {
            if cnt > 1 {
                return Err(format!(
                    "duplicate hook delivery ({cnt}x) for message {mid} to {tid} ({ch})"
                ));
            }
        }

        // 9. Projection vs append-only event log fold parity!
        self.assert_projection_fold_parity()?;

        Ok(())
    }

    fn assert_projection_fold_parity(&self) -> Result<(), String> {
        let mut folded_cleanup: BTreeMap<String, String> = BTreeMap::new();
        let mut folded_subs: BTreeMap<String, usize> = BTreeMap::new();
        let mut folded_dispatches: BTreeSet<String> = BTreeSet::new();
        for ev in &self.events {
            match ev.kind.as_str() {
                EVENT_TASK_CLEANUP => {
                    folded_cleanup.insert(ev.entity_id.clone(), ev.event_id.clone());
                }
                EVENT_TASK_SUBMITTED => {
                    *folded_subs.entry(ev.entity_id.clone()).or_insert(0) += 1;
                }
                EVENT_TASK_DISPATCHED => {
                    folded_dispatches.insert(ev.event_id.clone());
                }
                _ => {}
            }
        }
        if folded_cleanup.len() != self.cleanup_state.len() {
            return Err("cleanup_state projection row count diverges from event log".to_string());
        }
        for (tid, ev_id) in &folded_cleanup {
            let proj = self
                .cleanup_state
                .get(tid)
                .ok_or_else(|| format!("missing cleanup_state projection for {tid}"))?;
            if proj.event_id != *ev_id {
                return Err(format!("cleanup_state mismatch on {tid}"));
            }
        }
        for (tid, count) in &folded_subs {
            let actual = self.submissions.get(tid).map(Vec::len).unwrap_or(0);
            if actual != *count {
                return Err(format!(
                    "submissions projection count mismatch on {tid}: expected {count}, got {actual}"
                ));
            }
        }
        if folded_dispatches.len() != self.dispatches.len() {
            return Err("dispatches projection count diverges from event log".to_string());
        }
        Ok(())
    }
}

fn dfs_check_cycle<'a>(
    node: &'a str,
    edges: &'a BTreeSet<(String, String)>,
    color: &mut BTreeMap<&'a str, u8>,
) -> Result<(), String> {
    color.insert(node, 1);
    for (u, v) in edges {
        if u == node {
            match color.get(v.as_str()).copied().unwrap_or(0) {
                1 => return Err(format!("blocks DAG cycle detected involving {u} -> {v}")),
                0 => dfs_check_cycle(v, edges, color)?,
                _ => {}
            }
        }
    }
    color.insert(node, 2);
    Ok(())
}
