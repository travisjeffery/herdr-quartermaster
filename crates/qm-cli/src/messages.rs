use qm_herdr::HerdrBackend;
use qm_store::{
    agent_name_for_task, format_doorbell_pointer, AnswerMessageInput, AskQuestionInput,
    BroadcastInput, DispatchMode, DoorbellOutcome, FileClaimInput, FileClaimResult, HandoffInput,
    InterfaceProposalInput, Message, PickupHandoffInput, ReleaseFileClaimInput, SendTellInput,
    WriteStore, MSG_KIND_REVIEW_QUESTION,
};
use serde::Serialize;

use crate::dispatch::CliError;

/// Structured CLI output pairing a persisted sibling message with the result of
/// the optional one-line Herdr doorbell.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct MessageOutput {
    pub message: Message,
    pub doorbell: DoorbellOutcome,
}

/// Reports whether a Herdr agent status can accept a one-line doorbell prompt.
/// Prompts to `blocked`, `stopped`, `failed`, or `exited` panes are skipped so
/// nothing ever fights a blocked dialog or dead pane.
pub fn is_doorbell_eligible_status(status: &str) -> bool {
    !matches!(
        status.trim().to_ascii_lowercase().as_str(),
        "blocked" | "stopped" | "failed" | "exited" | "dead"
    )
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
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        &msg.kind,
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
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        &msg.kind,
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
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        &msg.kind,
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
        ring_doorbell_for_reviewer(writer, herdr, &msg.to_task_id, &answerer, &msg.id, doorbell)
            .await
    } else if let Some(ref asker_task) = msg.from_task_id {
        ring_doorbell_for_task(
            writer, herdr, asker_task, &answerer, &msg.id, &msg.kind, true, doorbell,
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
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        &msg.kind,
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
    let from = sender_label(&msg);
    let db = ring_doorbell_for_task(
        writer,
        herdr,
        &msg.to_task_id,
        &from,
        &msg.id,
        &msg.kind,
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
