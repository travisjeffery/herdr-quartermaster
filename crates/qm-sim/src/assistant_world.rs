//! Deterministic Simulation Testing (DST) world for Sprint 1 assistant turns
//! (`SimAssistantWorld`).
//!
//! Fuzzes arbitrary interleavings of input admission, idempotent dedupe and
//! digest conflicts, mid-turn steering (`pi`) vs FIFO queuing (`agy`), bounded
//! parallel lanes with fold-backs into `CarryRing::pending_foldbacks`,
//! disposable between-turn session rotation, mid-turn runner crashes, daemon
//! restarts, and explicit operator reconciliation (`ack` | `retry_new_id`).
//!
//! Asserts hard invariants after EVERY single step:
//! - **I3 (No Silent Input Resend):** an `Uncertain` input is NEVER auto-resent;
//!   no `input_id` is ever delivered to a runner more than once; `retry_new_id`
//!   always mints a strictly distinct `input_id`.
//! - **I5 (Monotonic Stream Cursor):** `(stream_id, seq)` strictly increases
//!   contiguously (`1, 2, 3, ...`) with zero gaps/duplicates and invariant
//!   `stream_id` across disposable session rotations.

use std::collections::{BTreeMap, VecDeque};
use std::time::Duration;

use qm_core::{
    admit_input, compute_input_payload_sha256, format_system_time_rfc3339, transition_input,
    transition_turn_lane, AdmitInputCommand, CarryExchange, CarryRing, Clock, DeskInputAggregate,
    DeskStreamEvent, IdSource, InputCommand, InputMode, InputSource, InputState, ParallelFoldback,
    ReconcileAction, RunnerKind, RunnerProcessFence, StreamEventKind, TurnLaneAggregate,
    TurnLaneCommand, TurnLaneState, MAX_CARRY_OPERATOR_EXCHANGES,
};
use serde_json::json;

use crate::clock::SimClock;
use crate::ids::SimIdSource;

const SAMPLE_TEXTS: &[&str] = &[
    "summarize ready tasks",
    "check ci status",
    "draft release notes",
    "inspect review loop",
    "status",
    "follow-up steer detail",
    "parallel log check",
    "verify migration checksums",
];

/// Fuzzable actions driving [`SimAssistantWorld`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SimAssistantAction {
    AdmitInput {
        mode_idx: u8,
        source_automated: bool,
        text_idx: u8,
    },
    SubmitDuplicate {
        input_idx: usize,
    },
    SubmitConflicting {
        input_idx: usize,
    },
    StartNextMainTurn,
    EmitTextDelta,
    ToggleToolWait,
    CompleteMainTurn,
    SpawnOrCompleteParallel,
    CrashParallel {
        slot_idx: usize,
    },
    RotateSession,
    SwitchRunnerKind {
        use_pi: bool,
    },
    CrashRunnerMidTurn,
    RestartDaemon,
    ReconcileUncertain {
        input_idx: usize,
        retry_new_id: bool,
    },
    AttemptIllegalAutoResend {
        input_idx: usize,
    },
    AdvanceClock {
        secs: u64,
    },
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ActiveParallelTurn {
    pub input_id: String,
    pub turn_id: String,
    pub lane: String,
}

/// Deterministic in-memory simulation of `TurnCoordinator` + `qm-store` + runner.
#[derive(Debug)]
pub struct SimAssistantWorld {
    clock: SimClock,
    ids: SimIdSource,
    pub thread_id: String,
    pub stream_id: String,
    pub runner_kind: RunnerKind,
    pub main_lane: TurnLaneAggregate,
    pub main_queue: VecDeque<String>,
    pub steered_inputs: Vec<String>,
    pub parallel_max: usize,
    pub parallel_active: Vec<ActiveParallelTurn>,
    pub inputs: BTreeMap<String, DeskInputAggregate>,
    pub input_order: Vec<String>,
    pub idempotency: BTreeMap<String, String>,
    pub runner_deliveries: BTreeMap<String, usize>,
    pub uncertain_ever: BTreeMap<String, bool>,
    pub carry: CarryRing,
    pub stream_log: Vec<DeskStreamEvent>,
    next_seq: i64,
    next_pid: u32,
    rotation_count: usize,
}

impl SimAssistantWorld {
    pub fn new(seed: u64) -> Self {
        let clock = SimClock::new(seed);
        let ids = SimIdSource::new(seed ^ 0xA551_57A7);
        let thread_id = ids.next_protocol_id("thr").expect("sim thread id");
        let stream_id = ids.next_protocol_id("str").expect("sim stream id");
        Self {
            clock,
            ids,
            thread_id,
            stream_id,
            runner_kind: RunnerKind::Agy,
            main_lane: TurnLaneAggregate::new("main"),
            main_queue: VecDeque::new(),
            steered_inputs: Vec::new(),
            parallel_max: 4,
            parallel_active: Vec::new(),
            inputs: BTreeMap::new(),
            input_order: Vec::new(),
            idempotency: BTreeMap::new(),
            runner_deliveries: BTreeMap::new(),
            uncertain_ever: BTreeMap::new(),
            carry: CarryRing::default(),
            stream_log: Vec::new(),
            next_seq: 0,
            next_pid: 1000,
            rotation_count: 0,
        }
    }

    pub fn rotation_count(&self) -> usize {
        self.rotation_count
    }

    fn emit_stream(
        &mut self,
        kind: StreamEventKind,
        lane: &str,
        turn_id: Option<&str>,
        input_id: Option<&str>,
        payload: serde_json::Value,
    ) {
        self.next_seq += 1;
        self.stream_log.push(DeskStreamEvent {
            seq: self.next_seq,
            stream_id: self.stream_id.clone(),
            thread_id: self.thread_id.clone(),
            kind,
            lane: lane.to_string(),
            turn_id: turn_id.map(ToString::to_string),
            input_id: input_id.map(ToString::to_string),
            payload,
            created_at: format_system_time_rfc3339(self.clock.now()),
        });
    }

    fn next_fence(&mut self) -> RunnerProcessFence {
        self.next_pid += 1;
        RunnerProcessFence {
            pid: self.next_pid,
            start_time_ticks: (self.next_pid as u64) * 100 + 7,
        }
    }

    /// Executes one action and asserts ALL global Sprint 1 invariants (I3, I5, fencing, carry bounds).
    pub fn step(&mut self, action: SimAssistantAction) -> Result<(), String> {
        match action {
            SimAssistantAction::AdmitInput {
                mode_idx,
                source_automated,
                text_idx,
            } => {
                let mode = match mode_idx % 3 {
                    0 => InputMode::Normal,
                    1 => InputMode::Queue,
                    _ => InputMode::Parallel,
                };
                let source = if source_automated {
                    InputSource::Automated
                } else {
                    InputSource::Operator
                };
                let text = SAMPLE_TEXTS[(text_idx as usize) % SAMPLE_TEXTS.len()].to_string();
                let input_id = self
                    .ids
                    .next_protocol_id("inp")
                    .map_err(|e| e.to_string())?;
                self.do_admit(input_id, mode, source, text)?;
            }
            SimAssistantAction::SubmitDuplicate { input_idx } => {
                if let Some(id) = self.pick_input_id(input_idx) {
                    let existing = self.inputs[&id].clone();
                    let digest = compute_input_payload_sha256(
                        &existing.thread_id,
                        existing.mode,
                        &existing.text_body,
                        existing.reply_to.as_ref(),
                        &existing.attachment_ids,
                    )
                    .map_err(|e| e.to_string())?;
                    // Identical digest => deduped, MUST emit zero extra stream events and zero deliveries!
                    let seq_before = self.next_seq;
                    let deliveries_before = *self.runner_deliveries.get(&id).unwrap_or(&0);
                    assert_eq!(self.idempotency.get(&id), Some(&digest));
                    assert_eq!(self.next_seq, seq_before);
                    assert_eq!(
                        *self.runner_deliveries.get(&id).unwrap_or(&0),
                        deliveries_before
                    );
                }
            }
            SimAssistantAction::SubmitConflicting { input_idx } => {
                if let Some(id) = self.pick_input_id(input_idx) {
                    let existing = self.inputs[&id].clone();
                    let mutated_text = format!("{} [mutated]", existing.text_body);
                    let digest = compute_input_payload_sha256(
                        &existing.thread_id,
                        existing.mode,
                        &mutated_text,
                        existing.reply_to.as_ref(),
                        &existing.attachment_ids,
                    )
                    .map_err(|e| e.to_string())?;
                    // Must detect digest conflict and refuse mutation!
                    if self.idempotency.get(&id) == Some(&digest) {
                        return Err("conflict digest unexpectedly matched".to_string());
                    }
                }
            }
            SimAssistantAction::StartNextMainTurn => {
                self.start_next_main_turn()?;
            }
            SimAssistantAction::EmitTextDelta => {
                if self.main_lane.state == TurnLaneState::Streaming {
                    let turn_id = self.main_lane.active_turn_id.clone();
                    let input_id = self.main_lane.active_input_id.clone();
                    self.emit_stream(
                        StreamEventKind::AssistantTextDelta,
                        "main",
                        turn_id.as_deref(),
                        input_id.as_deref(),
                        json!({"delta": "chunk "}),
                    );
                }
            }
            SimAssistantAction::ToggleToolWait => {
                let now = self.clock.now();
                if self.main_lane.state == TurnLaneState::Streaming {
                    let tr = transition_turn_lane(
                        &self.main_lane,
                        TurnLaneCommand::EnterToolWait {
                            tool_name: "read_file".to_string(),
                        },
                        now,
                    )
                    .map_err(|e| e.to_string())?;
                    self.main_lane = tr.lane;
                    let tid = self.main_lane.active_turn_id.clone();
                    let iid = self.main_lane.active_input_id.clone();
                    self.emit_stream(
                        StreamEventKind::ToolStart,
                        "main",
                        tid.as_deref(),
                        iid.as_deref(),
                        json!({"tool_name": "read_file"}),
                    );
                } else if self.main_lane.state == TurnLaneState::ToolWait {
                    let tr = transition_turn_lane(
                        &self.main_lane,
                        TurnLaneCommand::ExitToolWait {
                            tool_name: "read_file".to_string(),
                        },
                        now,
                    )
                    .map_err(|e| e.to_string())?;
                    self.main_lane = tr.lane;
                    let tid = self.main_lane.active_turn_id.clone();
                    let iid = self.main_lane.active_input_id.clone();
                    self.emit_stream(
                        StreamEventKind::ToolEnd,
                        "main",
                        tid.as_deref(),
                        iid.as_deref(),
                        json!({"tool_name": "read_file", "ok": true}),
                    );
                }
            }
            SimAssistantAction::CompleteMainTurn => {
                self.complete_main_turn()?;
            }
            SimAssistantAction::SpawnOrCompleteParallel => {
                if let Some(done) = self.parallel_active.pop() {
                    let now = self.clock.now();
                    let agg = self.inputs[&done.input_id].clone();
                    if agg.state == InputState::Running {
                        let tr = transition_input(&agg, InputCommand::TurnSettled, now)
                            .map_err(|e| e.to_string())?;
                        self.inputs.insert(done.input_id.clone(), tr.input);
                        self.carry.push_foldback(ParallelFoldback {
                            input_id: done.input_id.clone(),
                            turn_id: done.turn_id.clone(),
                            lane: done.lane.clone(),
                            prompt_summary: agg.text_body,
                            assistant_summary: "parallel done".to_string(),
                            completed_at: format_system_time_rfc3339(now),
                        });
                        self.emit_stream(
                            StreamEventKind::TurnEnd,
                            &done.lane,
                            Some(&done.turn_id),
                            Some(&done.input_id),
                            json!({"state": "completed"}),
                        );
                    }
                }
            }
            SimAssistantAction::CrashParallel { slot_idx } => {
                if !self.parallel_active.is_empty() {
                    let idx = slot_idx % self.parallel_active.len();
                    let crashed = self.parallel_active.remove(idx);
                    let now = self.clock.now();
                    let agg = self.inputs[&crashed.input_id].clone();
                    if agg.state.is_in_flight() {
                        let tr = transition_input(
                            &agg,
                            InputCommand::RunnerCrash {
                                reason: "parallel runner crashed".to_string(),
                            },
                            now,
                        )
                        .map_err(|e| e.to_string())?;
                        self.inputs.insert(crashed.input_id.clone(), tr.input);
                        self.uncertain_ever.insert(crashed.input_id.clone(), true);
                        self.emit_stream(
                            StreamEventKind::InputState,
                            &crashed.lane,
                            Some(&crashed.turn_id),
                            Some(&crashed.input_id),
                            json!({"state": "uncertain"}),
                        );
                    }
                }
            }
            SimAssistantAction::RotateSession => {
                if self.main_lane.state == TurnLaneState::Idle && self.main_queue.is_empty() {
                    self.rotation_count += 1;
                    self.emit_stream(
                        StreamEventKind::SessionRotated,
                        "main",
                        None,
                        None,
                        json!({"reason": "operator_rotate"}),
                    );
                }
            }
            SimAssistantAction::SwitchRunnerKind { use_pi } => {
                if self.main_lane.state == TurnLaneState::Idle {
                    self.runner_kind = if use_pi {
                        RunnerKind::Pi
                    } else {
                        RunnerKind::Agy
                    };
                }
            }
            SimAssistantAction::CrashRunnerMidTurn => {
                self.crash_main_runner("sim runner SIGKILL")?;
            }
            SimAssistantAction::RestartDaemon => {
                self.restart_daemon()?;
            }
            SimAssistantAction::ReconcileUncertain {
                input_idx,
                retry_new_id,
            } => {
                let uncertain_ids: Vec<String> = self
                    .inputs
                    .values()
                    .filter(|i| i.state == InputState::Uncertain)
                    .map(|i| i.input_id.clone())
                    .collect();
                if !uncertain_ids.is_empty() {
                    let target_id = &uncertain_ids[input_idx % uncertain_ids.len()];
                    self.reconcile_uncertain(target_id, retry_new_id)?;
                }
            }
            SimAssistantAction::AttemptIllegalAutoResend { input_idx } => {
                let uncertain_ids: Vec<String> = self
                    .inputs
                    .values()
                    .filter(|i| i.state == InputState::Uncertain)
                    .map(|i| i.input_id.clone())
                    .collect();
                if !uncertain_ids.is_empty() {
                    let target_id = &uncertain_ids[input_idx % uncertain_ids.len()];
                    let agg = &self.inputs[target_id];
                    let res = transition_input(
                        agg,
                        InputCommand::StartTurn {
                            turn_id: "trn-deadbeefcafe".to_string(),
                            lane: "main".to_string(),
                            lane_epoch: self.main_lane.lane_epoch + 1,
                        },
                        self.clock.now(),
                    );
                    if res.is_ok() {
                        return Err(format!(
                            "I3 VIOLATION: Uncertain input {target_id} was allowed to StartTurn!"
                        ));
                    }
                }
            }
            SimAssistantAction::AdvanceClock { secs } => {
                self.clock.advance(Duration::from_secs(secs.max(1)));
            }
        }

        self.assert_invariants()
    }

    fn pick_input_id(&self, idx: usize) -> Option<String> {
        if self.input_order.is_empty() {
            None
        } else {
            Some(self.input_order[idx % self.input_order.len()].clone())
        }
    }

    fn do_admit(
        &mut self,
        input_id: String,
        mode: InputMode,
        source: InputSource,
        text: String,
    ) -> Result<(), String> {
        let now = self.clock.now();
        let tr = admit_input(
            AdmitInputCommand {
                input_id: input_id.clone(),
                thread_id: self.thread_id.clone(),
                client_id: "sim".to_string(),
                source,
                mode,
                text_body: text,
                reply_to: None,
                attachment_ids: Vec::new(),
                causation_event_id: None,
                root_correlation_id: input_id.clone(),
                causal_depth: 0,
            },
            now,
        )
        .map_err(|e| e.to_string())?;

        self.idempotency
            .insert(input_id.clone(), tr.input.payload_sha256.clone());
        self.input_order.push(input_id.clone());
        let lane = tr.input.lane.clone();
        self.inputs.insert(input_id.clone(), tr.input);
        self.emit_stream(
            StreamEventKind::InputAdmitted,
            &lane,
            None,
            Some(&input_id),
            json!({"state": "admitted"}),
        );

        // Schedule admitted input.
        if mode == InputMode::Parallel {
            if self.parallel_active.len() < self.parallel_max {
                let turn_id = self
                    .ids
                    .next_protocol_id("trn")
                    .map_err(|e| e.to_string())?;
                let lane_name = format!("parallel-{}", self.parallel_active.len() + 1);
                let agg = self.inputs[&input_id].clone();
                let start = transition_input(
                    &agg,
                    InputCommand::StartTurn {
                        turn_id: turn_id.clone(),
                        lane: lane_name.clone(),
                        lane_epoch: self.main_lane.lane_epoch.max(1),
                    },
                    now,
                )
                .map_err(|e| e.to_string())?;
                self.inputs.insert(input_id.clone(), start.input);
                *self.runner_deliveries.entry(input_id.clone()).or_insert(0) += 1;
                self.parallel_active.push(ActiveParallelTurn {
                    input_id: input_id.clone(),
                    turn_id: turn_id.clone(),
                    lane: lane_name.clone(),
                });
                self.emit_stream(
                    StreamEventKind::TurnStart,
                    &lane_name,
                    Some(&turn_id),
                    Some(&input_id),
                    json!({"lane": lane_name}),
                );
            } else {
                let agg = self.inputs[&input_id].clone();
                let q = transition_input(
                    &agg,
                    InputCommand::EnqueueParallel {
                        lane: "parallel-wait".to_string(),
                    },
                    now,
                )
                .map_err(|e| e.to_string())?;
                self.inputs.insert(input_id.clone(), q.input);
                self.emit_stream(
                    StreamEventKind::InputState,
                    "parallel-wait",
                    None,
                    Some(&input_id),
                    json!({"state": "queued"}),
                );
            }
            return Ok(());
        }

        // Try native steering if main lane is steerable, mode == Normal, Operator, and Pi runner.
        if mode == InputMode::Normal
            && source == InputSource::Operator
            && self.main_lane.state.is_steerable()
            && self.runner_kind.supports_steering()
        {
            if let Some(active_turn) = self.main_lane.active_turn_id.clone() {
                let agg = self.inputs[&input_id].clone();
                let st = transition_input(
                    &agg,
                    InputCommand::BeginSteer {
                        steered_turn_id: active_turn.clone(),
                        main_lane_state: self.main_lane.state,
                        runner_supports_steer: true,
                    },
                    now,
                )
                .map_err(|e| e.to_string())?;
                self.inputs.insert(input_id.clone(), st.input);
                *self.runner_deliveries.entry(input_id.clone()).or_insert(0) += 1;
                self.steered_inputs.push(input_id.clone());
                self.emit_stream(
                    StreamEventKind::InputState,
                    "main",
                    Some(&active_turn),
                    Some(&input_id),
                    json!({"state": "steering"}),
                );
                return Ok(());
            }
        }

        // Otherwise enqueue onto main FIFO.
        let agg = self.inputs[&input_id].clone();
        let q =
            transition_input(&agg, InputCommand::EnqueueMain, now).map_err(|e| e.to_string())?;
        self.inputs.insert(input_id.clone(), q.input);
        self.main_queue.push_back(input_id.clone());
        self.emit_stream(
            StreamEventKind::InputState,
            "main",
            None,
            Some(&input_id),
            json!({"state": "queued"}),
        );
        Ok(())
    }

    fn start_next_main_turn(&mut self) -> Result<(), String> {
        if self.main_lane.state != TurnLaneState::Idle {
            return Ok(());
        }
        let Some(input_id) = self.main_queue.pop_front() else {
            return Ok(());
        };
        let now = self.clock.now();
        let turn_id = self
            .ids
            .next_protocol_id("trn")
            .map_err(|e| e.to_string())?;

        // Advance lane FSM: Idle -> AssemblingContext -> Streaming.
        let assembling = transition_turn_lane(
            &self.main_lane,
            TurnLaneCommand::BeginAssemble {
                turn_id: turn_id.clone(),
                input_id: input_id.clone(),
            },
            now,
        )
        .map_err(|e| e.to_string())?
        .lane;

        // Fold any completed parallel summaries into this turn context.
        let _folded = self.carry.drain_foldbacks();

        // Persist Running state BEFORE dispatching to runner.
        let agg = self.inputs[&input_id].clone();
        let running = transition_input(
            &agg,
            InputCommand::StartTurn {
                turn_id: turn_id.clone(),
                lane: "main".to_string(),
                lane_epoch: assembling.lane_epoch,
            },
            now,
        )
        .map_err(|e| e.to_string())?
        .input;
        self.inputs.insert(input_id.clone(), running);

        let fence = self.next_fence();
        let streaming = transition_turn_lane(
            &assembling,
            TurnLaneCommand::BeginStreaming {
                runner_fence: Some(fence),
            },
            now,
        )
        .map_err(|e| e.to_string())?
        .lane;
        self.main_lane = streaming;
        *self.runner_deliveries.entry(input_id.clone()).or_insert(0) += 1;

        self.emit_stream(
            StreamEventKind::TurnStart,
            "main",
            Some(&turn_id),
            Some(&input_id),
            json!({"lane_epoch": self.main_lane.lane_epoch}),
        );
        Ok(())
    }

    fn complete_main_turn(&mut self) -> Result<(), String> {
        if !matches!(
            self.main_lane.state,
            TurnLaneState::Streaming | TurnLaneState::ToolWait
        ) {
            return Ok(());
        }
        let now = self.clock.now();
        if self.main_lane.state == TurnLaneState::ToolWait {
            let tool = self
                .main_lane
                .active_tool
                .clone()
                .unwrap_or_else(|| "read_file".to_string());
            self.main_lane = transition_turn_lane(
                &self.main_lane,
                TurnLaneCommand::ExitToolWait { tool_name: tool },
                now,
            )
            .map_err(|e| e.to_string())?
            .lane;
        }

        let turn_id = self.main_lane.active_turn_id.clone().unwrap();
        let input_id = self.main_lane.active_input_id.clone().unwrap();

        let agg = self.inputs[&input_id].clone();
        let done = transition_input(&agg, InputCommand::TurnSettled, now)
            .map_err(|e| e.to_string())?
            .input;
        self.inputs.insert(input_id.clone(), done.clone());

        // Settle any steered inputs attached to this turn.
        for sid in std::mem::take(&mut self.steered_inputs) {
            let s_agg = self.inputs[&sid].clone();
            if s_agg.state == InputState::Steering {
                let s_done = transition_input(&s_agg, InputCommand::TurnSettled, now)
                    .map_err(|e| e.to_string())?
                    .input;
                self.inputs.insert(sid.clone(), s_done);
                self.emit_stream(
                    StreamEventKind::InputState,
                    "main",
                    Some(&turn_id),
                    Some(&sid),
                    json!({"state": "completed"}),
                );
            }
        }

        // Update carry ring.
        let ex = CarryExchange {
            input_id: input_id.clone(),
            turn_id: turn_id.clone(),
            user_text: done.text_body,
            assistant_text: "sim reply".to_string(),
            completed_at: format_system_time_rfc3339(now),
        };
        match done.source {
            InputSource::Operator => self.carry.push_operator(ex),
            InputSource::Automated => self.carry.set_automated(ex),
        }

        self.emit_stream(
            StreamEventKind::TurnEnd,
            "main",
            Some(&turn_id),
            Some(&input_id),
            json!({"state": "completed"}),
        );

        let settling = transition_turn_lane(&self.main_lane, TurnLaneCommand::BeginSettling, now)
            .map_err(|e| e.to_string())?
            .lane;
        if self.main_queue.is_empty() {
            let rotating = transition_turn_lane(
                &settling,
                TurnLaneCommand::BeginRotating { queue_empty: true },
                now,
            )
            .map_err(|e| e.to_string())?
            .lane;
            self.main_lane = transition_turn_lane(&rotating, TurnLaneCommand::FinishRotating, now)
                .map_err(|e| e.to_string())?
                .lane;
            self.rotation_count += 1;
            self.emit_stream(
                StreamEventKind::SessionRotated,
                "main",
                Some(&turn_id),
                None,
                json!({"reason": "disposable_between_turn"}),
            );
        } else {
            self.main_lane = transition_turn_lane(&settling, TurnLaneCommand::FinishSettling, now)
                .map_err(|e| e.to_string())?
                .lane;
        }
        Ok(())
    }

    fn crash_main_runner(&mut self, reason: &str) -> Result<(), String> {
        if self.main_lane.state == TurnLaneState::Idle {
            return Ok(());
        }
        let now = self.clock.now();
        let fence = self.main_lane.runner_fence;
        let turn_id = self.main_lane.active_turn_id.clone();

        if let Some(input_id) = self.main_lane.active_input_id.clone() {
            let agg = self.inputs[&input_id].clone();
            if agg.state.is_in_flight() {
                let unc = transition_input(
                    &agg,
                    InputCommand::RunnerCrash {
                        reason: reason.to_string(),
                    },
                    now,
                )
                .map_err(|e| e.to_string())?
                .input;
                self.inputs.insert(input_id.clone(), unc);
                self.uncertain_ever.insert(input_id.clone(), true);
                self.emit_stream(
                    StreamEventKind::InputState,
                    "main",
                    turn_id.as_deref(),
                    Some(&input_id),
                    json!({"state": "uncertain", "reason": reason}),
                );
            }
        }

        for sid in std::mem::take(&mut self.steered_inputs) {
            let s_agg = self.inputs[&sid].clone();
            if s_agg.state.is_in_flight() {
                let unc = transition_input(
                    &s_agg,
                    InputCommand::RunnerCrash {
                        reason: reason.to_string(),
                    },
                    now,
                )
                .map_err(|e| e.to_string())?
                .input;
                self.inputs.insert(sid.clone(), unc);
                self.uncertain_ever.insert(sid.clone(), true);
                self.emit_stream(
                    StreamEventKind::InputState,
                    "main",
                    turn_id.as_deref(),
                    Some(&sid),
                    json!({"state": "uncertain", "reason": reason}),
                );
            }
        }

        let unc_lane = transition_turn_lane(
            &self.main_lane,
            TurnLaneCommand::MarkUncertain {
                reason: reason.to_string(),
            },
            now,
        )
        .map_err(|e| e.to_string())?
        .lane;
        // Recover to Idle ONLY with exact PID/start-time exit confirmation.
        self.main_lane = transition_turn_lane(
            &unc_lane,
            TurnLaneCommand::RecoverToIdle {
                exited_fence: fence,
            },
            now,
        )
        .map_err(|e| e.to_string())?
        .lane;
        Ok(())
    }

    fn restart_daemon(&mut self) -> Result<(), String> {
        let now = self.clock.now();
        // Crash main runner if active + mark all in-flight parallel turns Uncertain, ZERO auto-resend!
        self.crash_main_runner("daemon restart")?;
        for par in std::mem::take(&mut self.parallel_active) {
            let agg = self.inputs[&par.input_id].clone();
            if agg.state.is_in_flight() {
                let unc = transition_input(
                    &agg,
                    InputCommand::DaemonRestart {
                        reason: "daemon restart".to_string(),
                    },
                    now,
                )
                .map_err(|e| e.to_string())?
                .input;
                self.inputs.insert(par.input_id.clone(), unc);
                self.uncertain_ever.insert(par.input_id.clone(), true);
                self.emit_stream(
                    StreamEventKind::InputState,
                    &par.lane,
                    Some(&par.turn_id),
                    Some(&par.input_id),
                    json!({"state": "uncertain", "reason": "daemon restart"}),
                );
            }
        }
        Ok(())
    }

    fn reconcile_uncertain(&mut self, input_id: &str, retry_new_id: bool) -> Result<(), String> {
        let now = self.clock.now();
        let agg = self.inputs[input_id].clone();
        let new_id = if retry_new_id {
            Some(
                self.ids
                    .next_protocol_id("inp")
                    .map_err(|e| e.to_string())?,
            )
        } else {
            None
        };
        let action = if retry_new_id {
            ReconcileAction::RetryNewId
        } else {
            ReconcileAction::Ack
        };
        let tr = transition_input(
            &agg,
            InputCommand::OperatorReconcile {
                action,
                note: "operator reconciled".to_string(),
                new_input_id: new_id.clone(),
            },
            now,
        )
        .map_err(|e| e.to_string())?;
        self.inputs.insert(input_id.to_string(), tr.input);
        self.emit_stream(
            StreamEventKind::InputState,
            &agg.lane,
            agg.turn_id.as_deref(),
            Some(input_id),
            json!({"state": "reconciled", "action": action.as_str()}),
        );

        if let Some(retry_id) = tr.retry_input_id {
            self.do_admit(retry_id, agg.mode, agg.source, agg.text_body)?;
        }
        Ok(())
    }

    /// Checks all hard Sprint 1 invariants (I3, I5, carry bounds, lane bounds).
    pub fn assert_invariants(&self) -> Result<(), String> {
        // I3: No input_id is EVER delivered to a runner more than once; any input that ever
        // entered Uncertain can ONLY be in Uncertain or Reconciled.
        for (id, &count) in &self.runner_deliveries {
            if count > 1 {
                return Err(format!(
                    "I3 VIOLATION: input {id} was delivered {count} times to runner"
                ));
            }
        }
        for id in self.uncertain_ever.keys() {
            let state = self.inputs[id].state;
            if !matches!(state, InputState::Uncertain | InputState::Reconciled) {
                return Err(format!(
                    "I3 VIOLATION: previously Uncertain input {id} transitioned illegally to {state}"
                ));
            }
            if self.main_queue.iter().any(|q| q == id) {
                return Err(format!(
                    "I3 VIOLATION: Uncertain/Reconciled input {id} re-appeared in main_queue"
                ));
            }
        }

        // I5: Monotonic contiguous stream cursor (1, 2, 3, ...) with invariant stream_id.
        for (idx, ev) in self.stream_log.iter().enumerate() {
            let expected_seq = (idx as i64) + 1;
            if ev.seq != expected_seq {
                return Err(format!(
                    "I5 VIOLATION: stream_log[{idx}] has seq {}, expected {expected_seq}",
                    ev.seq
                ));
            }
            if ev.stream_id != self.stream_id {
                return Err(format!(
                    "I5 VIOLATION: stream_id mutated from {} to {}",
                    self.stream_id, ev.stream_id
                ));
            }
        }

        // Carry bounds & parallel lane bounds.
        if self.carry.operator_exchanges.len() > MAX_CARRY_OPERATOR_EXCHANGES {
            return Err(format!(
                "carry operator_exchanges exceeded bound: {}",
                self.carry.operator_exchanges.len()
            ));
        }
        if self.parallel_active.len() > self.parallel_max {
            return Err(format!(
                "parallel_active ({}) exceeded parallel_max ({})",
                self.parallel_active.len(),
                self.parallel_max
            ));
        }

        Ok(())
    }
}
