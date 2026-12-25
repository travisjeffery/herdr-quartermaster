//! Orchestration helpers for T3.3 structured OTel/JSONL task traces and
//! offline replay evaluation, merging Postgres canonical event history with
//! local `$QM_STATE_DIR/telemetry/<task_id>.json` hook telemetry.

use std::path::Path;
use std::time::SystemTime;

use qm_store::{
    build_task_trace, evaluate_replay_corpus, ReplayEvalReport, Store, StoreError, TaskTrace,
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

/// Runs the read-only offline replay evaluation harness across historical tasks
/// in Postgres, enriching each task with local hook telemetry when present.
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
    Ok(evaluate_replay_corpus(&corpus, now))
}
