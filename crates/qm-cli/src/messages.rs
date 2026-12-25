use std::path::Path;
use std::time::SystemTime;

use qm_herdr::HerdrBackend;
#[allow(unused_imports)]
pub use qm_orchestrator::{
    clear_inbox_dirty, clear_telemetry_state, inbox_dirty_file_path, mark_inbox_dirty,
    record_hook_tool_telemetry, InboxDirtySnapshot,
};
pub use qm_orchestrator::{
    mark_inbox_dirty_default, read_inbox_dirty_snapshot, sync_inbox_dirty_after_drain,
};
use qm_store::{
    agent_name_for_task, format_doorbell_pointer, is_hook_steerable_agent_kind,
    parse_hook_stdin_sample, render_hook_noop, render_hook_output_with_warning, valid_task_id,
    AnswerMessageInput, AskQuestionInput, BroadcastInput, DispatchMode, DoorbellOutcome,
    FileClaimInput, FileClaimResult, HandoffInput, HerdrAgentState, HookClient, HookEvent,
    HookRenderOutput, InboxDirtyLevel, InterfaceProposalInput, LoopGuardConfig, Message,
    PickupHandoffInput, ReleaseFileClaimInput, SendTellInput, SteerDrainResult, WriteStore,
    MSG_KIND_REVIEW_QUESTION,
};
use serde::Serialize;

use crate::dispatch::CliError;

/// Executes the fast-path, fail-open `quartermaster msg hook` entrypoint.
///
/// Never connects to Postgres when `$QUARTERMASTER_TASK` is unset/invalid, when
/// no dirty flag exists and no thrash loop triggers, or when `PreToolUse` sees
/// only a `normal` dirty flag without a loop-guard trigger.
#[allow(dead_code)]
pub async fn execute_msg_hook(
    client: HookClient,
    event: HookEvent,
    task_id: Option<&str>,
    actor: Option<&str>,
    state_dir: &Path,
) -> HookRenderOutput {
    execute_msg_hook_with_options(
        client,
        event,
        task_id,
        actor,
        state_dir,
        "",
        &LoopGuardConfig::default(),
        None,
    )
    .await
}

/// Variant of [`execute_msg_hook`] accepting the raw hook stdin JSON and
/// [`LoopGuardConfig`] so tool-call telemetry updates the local ring buffer and
/// injects `[QUARTERMASTER LOOP GUARD]` warnings on stall/thrash detection.
#[allow(clippy::too_many_arguments)]
pub async fn execute_msg_hook_with_options(
    client: HookClient,
    event: HookEvent,
    task_id: Option<&str>,
    actor: Option<&str>,
    state_dir: &Path,
    stdin_raw: &str,
    loop_guard_cfg: &LoopGuardConfig,
    git_fingerprint_override: Option<&str>,
) -> HookRenderOutput {
    let Some(task_id) = task_id.map(str::trim).filter(|s| valid_task_id(s)) else {
        return render_hook_noop(client, event);
    };

    // Unsupported (client, event) combinations short-circuit before touching disk or DB.
    if matches!(
        (client, event),
        (HookClient::Agy, HookEvent::PostToolUse)
            | (
                HookClient::Claude | HookClient::Codex,
                HookEvent::PreInvocation
            )
    ) {
        return render_hook_noop(client, event);
    }

    // 1. Hook-driven stall/thrash detector (O(1) local ring buffer; zero DB on healthy turns).
    //    Runs on PostToolUse for Claude/Codex (where tool outcome is known) and
    //    PreToolUse for Agy (which does not emit PostToolUse).
    let should_track_telemetry = matches!(
        (client, event),
        (
            HookClient::Claude | HookClient::Codex,
            HookEvent::PostToolUse
        ) | (HookClient::Agy, HookEvent::PreToolUse)
    );
    let mut loop_guard_warning: Option<String> = None;
    let mut pending_thrash_event: Option<(String, String, u64, u32)> = None;

    if should_track_telemetry {
        if let Some(sample) = parse_hook_stdin_sample(stdin_raw) {
            let (state, decision) = record_hook_tool_telemetry(
                state_dir,
                task_id,
                &sample,
                git_fingerprint_override,
                loop_guard_cfg,
                SystemTime::now(),
            );
            if let Some(reason) = decision.triggered {
                loop_guard_warning = decision.steer_warning;
                if decision.should_emit_event {
                    pending_thrash_event = Some((
                        reason.reason_code().to_string(),
                        reason.summary(),
                        state.tool_calls_total,
                        state.consecutive_failures,
                    ));
                }
            }
        }
    }

    // 2. Check inbox dirty sentinel (fast path).
    let snapshot = read_inbox_dirty_snapshot(state_dir, task_id);
    let should_drain_inbox = match snapshot {
        Some(ref snap) => !(event.is_urgent_only() && snap.level != InboxDirtyLevel::Urgent),
        None => false,
    };

    // Fast-path exit: no inbox messages to drain and no thrash event to emit.
    if !should_drain_inbox && pending_thrash_event.is_none() {
        if let Some(ref warn) = loop_guard_warning {
            return render_hook_output_with_warning(
                client,
                event,
                &SteerDrainResult::default(),
                Some(warn),
            );
        }
        return render_hook_noop(client, event);
    }

    let Ok(writer) = WriteStore::connect_env().await else {
        // Fail-open on DB outage: still deliver local loop-guard warning if present.
        if let Some(ref warn) = loop_guard_warning {
            return render_hook_output_with_warning(
                client,
                event,
                &SteerDrainResult::default(),
                Some(warn),
            );
        }
        return render_hook_noop(client, event);
    };

    if let Some((reason_code, summary, tool_calls_total, consecutive_failures)) =
        pending_thrash_event
    {
        let emit_actor = actor
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or("loop-guard");
        let _ = writer
            .record_task_thrashing(
                task_id,
                &reason_code,
                &summary,
                tool_calls_total,
                consecutive_failures,
                emit_actor,
                None,
            )
            .await;
    }

    if !should_drain_inbox {
        return render_hook_output_with_warning(
            client,
            event,
            &SteerDrainResult::default(),
            loop_guard_warning.as_deref(),
        );
    }

    match writer
        .drain_hook_messages(
            task_id,
            actor,
            event.is_urgent_only(),
            client.as_str(),
            event.as_str(),
            None,
        )
        .await
    {
        Ok(res) => {
            sync_inbox_dirty_after_drain(state_dir, task_id, snapshot.as_ref(), &res);
            render_hook_output_with_warning(client, event, &res, loop_guard_warning.as_deref())
        }
        Err(_) => render_hook_output_with_warning(
            client,
            event,
            &SteerDrainResult::default(),
            loop_guard_warning.as_deref(),
        ),
    }
}

/// Structured CLI output pairing a persisted sibling message with the result of
/// the optional one-line Herdr doorbell.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct MessageOutput {
    pub message: Message,
    pub doorbell: DoorbellOutcome,
}

/// Reports whether a Herdr agent status can accept a one-line doorbell prompt.
/// Delegates to the unified [`HerdrAgentState`] parser so `blocked`, `exited`,
/// `starting`, and unclassified `unknown` panes are skipped.
pub fn is_doorbell_eligible_status(status: &str) -> bool {
    HerdrAgentState::from_status(Some(status)).is_doorbell_eligible()
}

/// Best-effort single-line Herdr doorbell after a durable store write.
///
/// The payload is NEVER placed in the prompt — only the single-line pointer
/// naming who sent it, which task it targets, the message ID, and which verb to
/// run. Failures or missing panes degrade cleanly without failing the store write.
#[allow(clippy::too_many_arguments)]
pub async fn ring_doorbell_for_task(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    target_task_id: &str,
    from_label: &str,
    msg_id: &str,
    kind: &str,
    is_answer: bool,
    enabled: bool,
) -> DoorbellOutcome {
    if !enabled {
        return DoorbellOutcome {
            attempted: false,
            rung: false,
            target: None,
            pointer: None,
            skipped_reason: Some("disabled (--no-doorbell)".to_string()),
        };
    }

    let pointer = format_doorbell_pointer(from_label, target_task_id, msg_id, kind, is_answer);
    let agent_name = agent_name_for_task(target_task_id);
    let recorded_pane = writer
        .latest_dispatch_by_mode(target_task_id, DispatchMode::Work)
        .await
        .ok()
        .flatten()
        .map(|d| d.pane_id);

    ring_agent_with_pointer(herdr, &agent_name, recorded_pane.as_deref(), pointer).await
}

/// Rings the reviewer pane for an answered `review_question`, if a verify-mode
/// dispatch is currently live in Herdr.
pub async fn ring_doorbell_for_reviewer(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    task_id: &str,
    from_label: &str,
    msg_id: &str,
    enabled: bool,
) -> DoorbellOutcome {
    if !enabled {
        return DoorbellOutcome {
            attempted: false,
            rung: false,
            target: None,
            pointer: None,
            skipped_reason: Some("disabled (--no-doorbell)".to_string()),
        };
    }

    let pointer =
        format_doorbell_pointer(from_label, task_id, msg_id, MSG_KIND_REVIEW_QUESTION, true);
    let verify_dispatch = writer
        .latest_dispatch_by_mode(task_id, DispatchMode::Verify)
        .await
        .ok()
        .flatten();
    let Some(disp) = verify_dispatch else {
        return DoorbellOutcome {
            attempted: true,
            rung: false,
            target: None,
            pointer: Some(pointer),
            skipped_reason: Some("no verify dispatch recorded for review question".to_string()),
        };
    };

    ring_agent_with_pointer(herdr, &disp.agent_name, Some(&disp.pane_id), pointer).await
}

async fn ring_agent_with_pointer(
    herdr: &dyn HerdrBackend,
    agent_name: &str,
    recorded_pane: Option<&str>,
    pointer: String,
) -> DoorbellOutcome {
    let running = match herdr.find_running_agent(agent_name, recorded_pane).await {
        Ok(Some(agent)) => agent,
        Ok(None) => {
            return DoorbellOutcome {
                attempted: true,
                rung: false,
                target: None,
                pointer: Some(pointer),
                skipped_reason: Some("no live pane running for target".to_string()),
            };
        }
        Err(err) => {
            return DoorbellOutcome {
                attempted: true,
                rung: false,
                target: None,
                pointer: Some(pointer),
                skipped_reason: Some(format!("herdr unavailable: {err}")),
            };
        }
    };

    if !is_doorbell_eligible_status(&running.status) {
        return DoorbellOutcome {
            attempted: true,
            rung: false,
            target: Some(running.name),
            pointer: Some(pointer),
            skipped_reason: Some(format!("target pane is {}", running.status)),
        };
    }

    let agent_state = HerdrAgentState::from_status(Some(&running.status));
    if agent_state.is_working() && is_hook_steerable_agent_kind(&running.agent_kind) {
        return DoorbellOutcome {
            attempted: true,
            rung: false,
            target: Some(running.name),
            pointer: Some(pointer),
            skipped_reason: Some(format!(
                "target pane is working ({}); queued for hook steering",
                running.agent_kind
            )),
        };
    }

    match herdr.prompt_agent_once(&running.name, &pointer).await {
        Ok(()) => DoorbellOutcome {
            attempted: true,
            rung: true,
            target: Some(running.name),
            pointer: Some(pointer),
            skipped_reason: None,
        },
        Err(err) => DoorbellOutcome {
            attempted: true,
            rung: false,
            target: Some(running.name),
            pointer: Some(pointer),
            skipped_reason: Some(format!("doorbell prompt failed: {err}")),
        },
    }
}

pub async fn execute_send_tell(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &SendTellInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.send_tell(input).await?;
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        msg.kind.as_str(),
        false,
        doorbell,
    )
    .await;
    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_ask_question(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &AskQuestionInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.ask_question(input).await?;
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        msg.kind.as_str(),
        false,
        doorbell,
    )
    .await;
    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_propose_interface(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &InterfaceProposalInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.propose_interface(input).await?;
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        msg.kind.as_str(),
        false,
        doorbell,
    )
    .await;
    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_answer_message(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &AnswerMessageInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.answer_message(input).await?;
    let answerer = if !msg.answered_by.trim().is_empty() {
        msg.answered_by.clone()
    } else if !msg.late_answered_by.trim().is_empty() {
        msg.late_answered_by.clone()
    } else {
        msg.to_task_id.clone()
    };

    let db = if msg.kind == MSG_KIND_REVIEW_QUESTION {
        mark_inbox_dirty_default(&msg.to_task_id, input.urgent);
        ring_doorbell_for_reviewer(writer, herdr, &msg.to_task_id, &answerer, &msg.id, doorbell)
            .await
    } else if let Some(ref asker_task) = msg.from_task_id {
        mark_inbox_dirty_default(asker_task, input.urgent);
        ring_doorbell_for_task(
            writer,
            herdr,
            asker_task,
            &answerer,
            &msg.id,
            msg.kind.as_str(),
            true,
            doorbell,
        )
        .await
    } else {
        DoorbellOutcome {
            attempted: false,
            rung: false,
            target: None,
            pointer: None,
            skipped_reason: Some("asker has no from_task_id to ring".to_string()),
        }
    };

    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_broadcast(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &BroadcastInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.send_broadcast(input).await?;
    match writer.active_descendant_task_ids(&msg.to_task_id).await {
        Ok(targets) if !targets.is_empty() => {
            for target in targets {
                mark_inbox_dirty_default(&target, msg.urgent);
            }
        }
        _ => {
            mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
        }
    }
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        msg.kind.as_str(),
        false,
        doorbell,
    )
    .await;
    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_claim_file(
    writer: &WriteStore,
    input: &FileClaimInput,
) -> Result<FileClaimResult, CliError> {
    Ok(writer.claim_file(input).await?)
}

pub async fn execute_release_file_claim(
    writer: &WriteStore,
    input: &ReleaseFileClaimInput,
) -> Result<FileClaimResult, CliError> {
    Ok(writer.release_file_claim(input).await?)
}

pub async fn execute_handoff(
    writer: &WriteStore,
    herdr: &dyn HerdrBackend,
    input: &HandoffInput,
    doorbell: bool,
) -> Result<MessageOutput, CliError> {
    let msg = writer.create_handoff(input).await?;
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        msg.kind.as_str(),
        false,
        doorbell,
    )
    .await;
    Ok(MessageOutput {
        message: msg,
        doorbell: db,
    })
}

pub async fn execute_pickup_handoff(
    writer: &WriteStore,
    input: &PickupHandoffInput,
) -> Result<Message, CliError> {
    Ok(writer.pickup_handoff(input).await?)
}

fn sender_label(msg: &Message) -> String {
    match (&msg.from_task_id, msg.from_actor.trim()) {
        (Some(tid), "") => tid.clone(),
        (Some(tid), actor) => format!("{tid} ({actor})"),
        (None, "") => "sibling".to_string(),
        (None, actor) => actor.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use std::fs;
    use std::time::{SystemTime, UNIX_EPOCH};

    use super::*;

    fn scratch_dir(tag: &str) -> std::path::PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "qm-cli-msg-hook-{tag}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[tokio::test]
    async fn msg_hook_loop_guard_warns_locally_on_thrash_and_resets_on_progress() {
        let dir = scratch_dir("loop-guard");
        let cfg = LoopGuardConfig {
            repeat_window: 10,
            repeat_threshold: 5,
            consecutive_failure_threshold: 10,
            max_tool_calls: 150,
        };
        let payload = r#"{"tool_name":"Bash","tool_input":{"command":"cargo test"},"tool_response":{"exit_code":1}}"#;

        // Healthy baseline without dirty file -> noop.
        let noop = execute_msg_hook(
            HookClient::Claude,
            HookEvent::PostToolUse,
            Some("t-lg0001"),
            Some("claude"),
            &dir,
        )
        .await;
        assert!(!noop.injected);
        assert!(!noop.denied);

        // First 4 repeated calls stay silent.
        for _ in 0..4 {
            let out = execute_msg_hook_with_options(
                HookClient::Claude,
                HookEvent::PostToolUse,
                Some("t-lg0001"),
                Some("claude"),
                &dir,
                payload,
                &cfg,
                Some("sha1:clean"),
            )
            .await;
            assert!(!out.injected);
        }

        // 5th repeat injects [QUARTERMASTER LOOP GUARD] into PostToolUse additionalContext.
        let out5 = execute_msg_hook_with_options(
            HookClient::Claude,
            HookEvent::PostToolUse,
            Some("t-lg0001"),
            Some("claude"),
            &dir,
            payload,
            &cfg,
            Some("sha1:clean"),
        )
        .await;
        assert!(out5.injected);
        assert!(!out5.denied);
        let parsed: serde_json::Value =
            serde_json::from_str(out5.stdout.as_deref().unwrap()).unwrap();
        let ctx = parsed["hookSpecificOutput"]["additionalContext"]
            .as_str()
            .unwrap();
        assert!(ctx.contains("[QUARTERMASTER LOOP GUARD]"));
        assert!(ctx.contains("t-lg0001"));

        // Git progress clears the thrash state cleanly.
        let out6 = execute_msg_hook_with_options(
            HookClient::Claude,
            HookEvent::PostToolUse,
            Some("t-lg0001"),
            Some("claude"),
            &dir,
            payload,
            &cfg,
            Some("sha2:dirty"),
        )
        .await;
        assert!(!out6.injected);

        // Agy PreToolUse loop guard denies with [QUARTERMASTER LOOP GUARD].
        let agy_payload = r#"{"toolName":"run_command","toolInput":{"CommandLine":"cargo check"},"isError":false}"#;
        let agy_cfg = LoopGuardConfig {
            repeat_window: 10,
            repeat_threshold: 3,
            consecutive_failure_threshold: 10,
            max_tool_calls: 150,
        };
        for _ in 0..2 {
            let o = execute_msg_hook_with_options(
                HookClient::Agy,
                HookEvent::PreToolUse,
                Some("t-agy001"),
                Some("agy"),
                &dir,
                agy_payload,
                &agy_cfg,
                Some("sha1:same"),
            )
            .await;
            assert!(!o.denied);
        }
        let o3 = execute_msg_hook_with_options(
            HookClient::Agy,
            HookEvent::PreToolUse,
            Some("t-agy001"),
            Some("agy"),
            &dir,
            agy_payload,
            &agy_cfg,
            Some("sha1:same"),
        )
        .await;
        assert!(o3.denied);
        let agy_json: serde_json::Value =
            serde_json::from_str(o3.stdout.as_deref().unwrap()).unwrap();
        assert_eq!(agy_json["decision"], "deny");
        assert!(agy_json["reason"]
            .as_str()
            .unwrap()
            .contains("[QUARTERMASTER LOOP GUARD]"));

        let _ = fs::remove_dir_all(&dir);
    }
}
