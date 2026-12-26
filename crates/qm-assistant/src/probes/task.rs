//! Read-only Quartermaster `task_state` probe and `cron_routine` trigger probe
//! (unifying `qm-schedule-runner` schedules with conversational routines).

use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use qm_core::{
    format_system_time_rfc3339, parse_rfc3339_utc, CronExpr, ExternalIngressEnvelope,
    WatchProbeKind, WatchRecord,
};
use qm_store::WriteStore;
use serde_json::{json, Value};

use crate::probes::{ProbeResult, WatchProbe};

/// Read-only `task_state` probe inspecting `qm.tasks` for a target status or transition.
#[derive(Clone)]
pub struct TaskStateProbe {
    store: WriteStore,
}

impl TaskStateProbe {
    pub fn new(store: WriteStore) -> Self {
        Self { store }
    }
}

#[async_trait]
impl WatchProbe for TaskStateProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::TaskState
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(task_id) = watch
            .probe_spec_json
            .get("task_id")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .or(watch.task_id.as_deref())
        else {
            return ProbeResult::Error {
                message: "task_state spec missing `task_id`".into(),
            };
        };

        let detail = match self.store.task_detail(task_id, 5).await {
            Ok(d) => d,
            Err(e) => {
                return ProbeResult::Error {
                    message: format!("read task {task_id}: {e}"),
                };
            }
        };

        let status = detail.status.as_str().to_string();
        let next_cursor = json!({
            "status": status,
            "total_notes": detail.total_notes,
        });
        let evidence = json!({
            "task_id": detail.id,
            "title": detail.title,
            "status": status,
            "total_notes": detail.total_notes,
        });

        let expect_status = watch
            .probe_spec_json
            .get("expect_status")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let prev_status = watch.cursor_json.get("status").and_then(Value::as_str);

        let matched = if let Some(es) = expect_status {
            status.eq_ignore_ascii_case(es)
        } else {
            prev_status.is_some_and(|p| p != status)
        };

        if !matched {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("task {task_id} status={status}"),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("task {task_id} reached status={status}"),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "quartermaster_task".into(),
                item_id: detail.id,
                author: String::new(),
                timestamp: detail.updated_at,
                content: format!("Task {} ({}) is now {}", task_id, detail.title, status),
            }],
            next_check_override_secs: None,
        }
    }
}

/// Cron-driven `cron_routine` probe unifying `qm-schedule-runner` schedules with
/// conversational assistant routines inside the single `WatchEngine` min-heap loop.
#[derive(Debug, Default, Clone)]
pub struct CronRoutineProbe;

#[async_trait]
impl WatchProbe for CronRoutineProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::CronRoutine
    }

    async fn probe(&self, watch: &WatchRecord, now: SystemTime) -> ProbeResult {
        let Some(expr_raw) = watch
            .probe_spec_json
            .get("cron")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "cron_routine spec missing `cron` expression".into(),
            };
        };
        let cron = match CronExpr::parse(expr_raw) {
            Ok(c) => c,
            Err(e) => {
                return ProbeResult::Error {
                    message: e.to_string(),
                };
            }
        };
        let tz = watch
            .probe_spec_json
            .get("tz")
            .or_else(|| watch.probe_spec_json.get("timezone"))
            .and_then(Value::as_str);

        let next_fire = match cron.next_after(now, tz) {
            Ok(t) => t,
            Err(e) => {
                return ProbeResult::Error {
                    message: e.to_string(),
                };
            }
        };
        let delta_secs = next_fire
            .duration_since(now)
            .unwrap_or(Duration::from_secs(60))
            .as_secs() as i64;

        let scheduled_for = parse_rfc3339_utc(&watch.next_check_at).unwrap_or(now);
        let fired_key = format_system_time_rfc3339(scheduled_for);
        let last_fired = watch
            .cursor_json
            .get("last_fired_slot")
            .and_then(Value::as_str);

        if last_fired == Some(fired_key.as_str()) {
            return ProbeResult::NotMet {
                next_cursor: watch.cursor_json.clone(),
                summary: format!(
                    "cron routine {} already fired slot {fired_key}",
                    watch.label
                ),
                evidence_json: json!({ "cron": expr_raw, "slot": fired_key }),
                next_check_override_secs: Some(delta_secs),
            };
        }

        let routine_prompt = watch
            .probe_spec_json
            .get("prompt")
            .and_then(Value::as_str)
            .unwrap_or(&watch.label);
        let schedule_name = watch
            .probe_spec_json
            .get("schedule_name")
            .and_then(Value::as_str)
            .unwrap_or("");

        let next_cursor = json!({
            "last_fired_slot": fired_key,
            "next_fire_at": format_system_time_rfc3339(next_fire),
        });
        let evidence = json!({
            "cron": expr_raw,
            "tz": tz.unwrap_or("UTC"),
            "slot": fired_key,
            "schedule_name": schedule_name,
            "next_fire_at": format_system_time_rfc3339(next_fire),
        });

        ProbeResult::Triggered {
            next_cursor,
            summary: format!("routine {} due ({})", watch.label, expr_raw),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "cron_routine".into(),
                item_id: watch.watch_id.clone(),
                author: String::new(),
                timestamp: format_system_time_rfc3339(now),
                content: routine_prompt.to_string(),
            }],
            next_check_override_secs: Some(delta_secs),
        }
    }
}
