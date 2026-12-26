//! Orchestration helpers for T3.3 / Sprint 4 structured OTel/JSONL task &
//! causal provenance traces and offline replay evaluation, merging Postgres
//! canonical event history with local `$QM_STATE_DIR/telemetry/<task_id>.json`
//! hook telemetry and assistant replay metrics.

use std::path::Path;
use std::time::SystemTime;

use qm_store::{
    build_causal_trace, build_task_trace, evaluate_replay_corpus_with_assistant, CausalTrace,
    ReplayEvalReport, Store, StoreError, TaskTrace,
};

use crate::telemetry::{load_telemetry_state, telemetry_file_path};

/// Builds a unified [`TaskTrace`] for `task_id` from Postgres (`Store`,
/// strictly read-only) merged with local hook telemetry if present under
/// `state_dir/telemetry/<task_id>.json`.
pub async fn load_enriched_task_trace(
    store: &Store,
    state_dir: &Path,
    task_id: &str,
) -> Result<TaskTrace, StoreError> {
    let mut input = store.load_task_trace_input(task_id).await?;
    if let Some(path) = telemetry_file_path(state_dir, &input.task.id) {
        if path.is_file() {
            input.hook_telemetry = Some(load_telemetry_state(
                state_dir,
                &input.task.id,
                SystemTime::now(),
            ));
        }
    }
    Ok(build_task_trace(&input))
}

/// Builds a unified [`CausalTrace`] rooted at `correlation_id` unifying
/// `desk_inputs`, `desk_turns`, `draft_actions`, `watches`, `decisions`,
/// `tasks`, and `evidence_artifacts`, enriched with local hook telemetry.
pub async fn load_enriched_causal_trace(
    store: &Store,
    state_dir: Option<&Path>,
    correlation_id: &str,
) -> Result<CausalTrace, StoreError> {
    let mut input = store.load_causal_trace_input(correlation_id).await?;
    if let Some(dir) = state_dir {
        let now = SystemTime::now();
        for task_in in &mut input.tasks {
            if let Some(path) = telemetry_file_path(dir, &task_in.task.id) {
                if path.is_file() {
                    task_in.hook_telemetry = Some(load_telemetry_state(dir, &task_in.task.id, now));
                }
            }
        }
    }
    Ok(build_causal_trace(&input))
}

/// Runs the read-only offline replay evaluation harness across historical tasks
/// AND assistant turns/inputs/drafts in Postgres, enriching each task with
/// local hook telemetry when present.
pub async fn run_offline_replay_eval(
    store: &Store,
    state_dir: &Path,
    repo: Option<&str>,
    since: Option<SystemTime>,
    limit: i64,
    now: SystemTime,
) -> Result<ReplayEvalReport, StoreError> {
    let mut corpus = store.load_replay_eval_corpus(repo, since, limit).await?;
    for item in &mut corpus {
        if let Some(path) = telemetry_file_path(state_dir, &item.task.id) {
            if path.is_file() {
                item.hook_telemetry = Some(load_telemetry_state(state_dir, &item.task.id, now));
            }
        }
    }
    let assistant_input = store.load_assistant_eval_inputs(since, limit).await.ok();
    Ok(evaluate_replay_corpus_with_assistant(
        &corpus,
        assistant_input.as_ref(),
        now,
    ))
}
