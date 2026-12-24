use std::fs;
use std::path::{Path, PathBuf};
use std::time::SystemTime;

use qm_herdr::HerdrBackend;
use qm_store::{
    agent_name_for_task, default_state_dir, format_doorbell_pointer, is_hook_steerable_agent_kind,
    render_hook_noop, render_hook_output, valid_task_id, AnswerMessageInput, AskQuestionInput,
    BroadcastInput, DispatchMode, DoorbellOutcome, FileClaimInput, FileClaimResult, HandoffInput,
    HookClient, HookEvent, HookRenderOutput, InboxDirtyLevel, InterfaceProposalInput, Message,
    PickupHandoffInput, ReleaseFileClaimInput, SendTellInput, SteerDrainResult, WriteStore,
    INBOX_DIRTY_DIR_NAME, MSG_KIND_REVIEW_QUESTION,
};
use serde::Serialize;

use crate::dispatch::CliError;

/// Metadata snapshot of a task's dirty-flag file taken before a DB drain so
/// concurrent message writes arriving mid-drain are never clobbered.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct InboxDirtySnapshot {
    pub level: InboxDirtyLevel,
    pub modified: Option<SystemTime>,
    pub len: u64,
    #[cfg(unix)]
    pub ino: u64,
}

/// Returns `<state_dir>/inbox-dirty/<task_id>` if `task_id` is a safe task ID.
pub fn inbox_dirty_file_path(state_dir: &Path, task_id: &str) -> Option<PathBuf> {
    let trimmed = task_id.trim();
    if !valid_task_id(trimmed) {
        return None;
    }
    Some(state_dir.join(INBOX_DIRTY_DIR_NAME).join(trimmed))
}

/// Reads a task's inbox dirty-flag snapshot without hitting Postgres.
pub fn read_inbox_dirty_snapshot(state_dir: &Path, task_id: &str) -> Option<InboxDirtySnapshot> {
    let path = inbox_dirty_file_path(state_dir, task_id)?;
    let meta = fs::metadata(&path).ok()?;
    let raw = fs::read_to_string(&path).ok()?;
    let level = InboxDirtyLevel::parse(&raw)?;
    #[cfg(unix)]
    let ino = {
        use std::os::unix::fs::MetadataExt;
        meta.ino()
    };
    Some(InboxDirtySnapshot {
        level,
        modified: meta.modified().ok(),
        len: meta.len(),
        #[cfg(unix)]
        ino,
    })
}

/// Atomically arms (or upgrades to `urgent`) `<state_dir>/inbox-dirty/<task_id>`.
/// Best-effort: filesystem errors never fail a durable store write.
pub fn mark_inbox_dirty(state_dir: &Path, task_id: &str, urgent: bool) {
    let Some(path) = inbox_dirty_file_path(state_dir, task_id) else {
        return;
    };
    let Some(dir) = path.parent() else {
        return;
    };
    if fs::create_dir_all(dir).is_err() {
        return;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(dir, fs::Permissions::from_mode(0o700));
    }
    let existing = read_inbox_dirty_snapshot(state_dir, task_id).map(|s| s.level);
    let incoming = if urgent {
        InboxDirtyLevel::Urgent
    } else {
        InboxDirtyLevel::Normal
    };
    let merged = InboxDirtyLevel::merge(existing, incoming);
    write_inbox_dirty_atomic(dir, &path, merged);
}

/// Best-effort helper using `default_state_dir()` for call sites that do not
/// receive an explicit state directory.
pub fn mark_inbox_dirty_default(task_id: &str, urgent: bool) {
    if let Ok(state_dir) = default_state_dir() {
        mark_inbox_dirty(&state_dir, task_id, urgent);
    }
}

/// Removes a task's dirty-flag file unconditionally (used after dispatch brief delivery).
pub fn clear_inbox_dirty(state_dir: &Path, task_id: &str) {
    if let Some(path) = inbox_dirty_file_path(state_dir, task_id) {
        let _ = fs::remove_file(path);
    }
}

/// Updates or clears the dirty-flag file after a hook drain, refusing to clobber
/// a newer dirty flag written concurrently while the drain transaction ran.
pub fn sync_inbox_dirty_after_drain(
    state_dir: &Path,
    task_id: &str,
    before: Option<&InboxDirtySnapshot>,
    result: &SteerDrainResult,
) {
    let Some(path) = inbox_dirty_file_path(state_dir, task_id) else {
        return;
    };
    if let Some(prev) = before {
        if let Some(current) = read_inbox_dirty_snapshot(state_dir, task_id) {
            if &current != prev {
                // Another writer armed or upgraded the flag mid-drain; leave it intact.
                return;
            }
        }
    }
    if !result.remaining_pending {
        let _ = fs::remove_file(&path);
        return;
    }
    let Some(dir) = path.parent() else {
        return;
    };
    if fs::create_dir_all(dir).is_err() {
        return;
    }
    let next_level = if result.remaining_has_urgent {
        InboxDirtyLevel::Urgent
    } else {
        InboxDirtyLevel::Normal
    };
    write_inbox_dirty_atomic(dir, &path, next_level);
}

fn write_inbox_dirty_atomic(dir: &Path, target: &Path, level: InboxDirtyLevel) {
    let pid = std::process::id();
    let nanos = SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let tmp = dir.join(format!(".dirty.{pid}.{nanos}.tmp"));
    if fs::write(&tmp, format!("{}\n", level.as_str())).is_err() {
        let _ = fs::remove_file(&tmp);
        return;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let _ = fs::set_permissions(&tmp, fs::Permissions::from_mode(0o600));
    }
    if fs::rename(&tmp, target).is_err() {
        let _ = fs::remove_file(&tmp);
    }
}

/// Executes the fast-path, fail-open `quartermaster msg hook` entrypoint.
///
/// Never connects to Postgres when `$QUARTERMASTER_TASK` is unset/invalid, when
/// no dirty flag exists, or when `PreToolUse` sees only a `normal` dirty flag.
pub async fn execute_msg_hook(
    client: HookClient,
    event: HookEvent,
    task_id: Option<&str>,
    actor: Option<&str>,
    state_dir: &Path,
) -> HookRenderOutput {
    let Some(task_id) = task_id.map(str::trim).filter(|s| valid_task_id(s)) else {
        return render_hook_noop(client, event);
    };

    // Unsupported (client, event) combinations short-circuit before touching DB.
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

    let Some(snapshot) = read_inbox_dirty_snapshot(state_dir, task_id) else {
        return render_hook_noop(client, event);
    };
    if event.is_urgent_only() && snapshot.level != InboxDirtyLevel::Urgent {
        return render_hook_noop(client, event);
    }

    let Ok(writer) = WriteStore::connect_env().await else {
        return render_hook_noop(client, event);
    };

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
            sync_inbox_dirty_after_drain(state_dir, task_id, Some(&snapshot), &res);
            render_hook_output(client, event, &res)
        }
        Err(_) => render_hook_noop(client, event),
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

    if running.status.trim().eq_ignore_ascii_case("working")
        && is_hook_steerable_agent_kind(&running.agent_kind)
    {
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
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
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
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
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
        mark_inbox_dirty_default(&msg.to_task_id, input.urgent);
        ring_doorbell_for_reviewer(writer, herdr, &msg.to_task_id, &answerer, &msg.id, doorbell)
            .await
    } else if let Some(ref asker_task) = msg.from_task_id {
        mark_inbox_dirty_default(asker_task, input.urgent);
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
    mark_inbox_dirty_default(&msg.to_task_id, msg.urgent);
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
