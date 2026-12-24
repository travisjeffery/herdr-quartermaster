use std::collections::BTreeMap;
use std::fs;
use std::io::ErrorKind;
use std::path::Path;
use std::time::SystemTime;

use qm_core::{
    advisory_lock_id, clean_labels, format_system_time_rfc3339, generate_task_id,
    is_valid_schedule_name, is_valid_task_kind, truncate_to_micros, ConfiguredSchedule,
    CreateTaskInput, DomainError, ScheduleEntry, ScheduleRun, TaskDetail, DEFAULT_TASK_ISSUE_TYPE,
    DEFAULT_TASK_PRIORITY, TASK_ID_ATTEMPTS, TASK_KIND_DEFAULT,
};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio_postgres::error::SqlState;
use tokio_postgres::{IsolationLevel, Transaction};

use crate::error::StoreError;
use crate::store::{fetch_task_detail, Store};
use crate::write::{append_event_tx, WriteStore};

pub const SCHEDULE_LABEL_PREFIX: &str = "schedule:";
pub const EVENT_SCHEDULE_EVALUATED: &str = "schedule.evaluated";
pub const EVENT_SCHEDULE_REVIEW_HANDOFF: &str = "schedule.review_handoff";
pub const EVENT_SCHEDULE_STUCK_ACTIVE: &str = "schedule.stuck_active";

pub const SCHEDULE_OUTCOME_CREATED: &str = "created";
pub const SCHEDULE_OUTCOME_DISPATCHED: &str = "dispatched";
pub const SCHEDULE_OUTCOME_SKIPPED_ACTIVE: &str = "skipped_active";
pub const SCHEDULE_OUTCOME_DISABLED: &str = "disabled";
pub const SCHEDULE_OUTCOME_ERROR: &str = "error";

/// Existing non-closed task carrying `schedule:<name>`, suppressing duplicate runs.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveScheduleTask {
    pub id: String,
    pub title: String,
    pub status: String,
}

/// Input to upsert one schedule run watermark in `qm.schedule_runs`.
#[derive(Debug, Clone)]
pub struct RecordScheduleRunInput {
    pub name: String,
    pub outcome: String,
    pub task_id: Option<String>,
    pub state_json: Value,
    pub actor: String,
    pub now: Option<SystemTime>,
}

/// Atomic result of checking active-task deduplication and creating a scheduled task.
#[derive(Debug, Clone)]
pub enum ScheduleTaskCreation {
    Created(Box<TaskDetail>),
    SkippedActive {
        active: ActiveScheduleTask,
        run: ScheduleRun,
    },
}

impl Store {
    /// Returns an existing non-closed task carrying `schedule:<name>`, if any.
    pub async fn find_active_schedule_task(
        &self,
        name: &str,
    ) -> Result<Option<ActiveScheduleTask>, StoreError> {
        validate_schedule_name(name)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin find_active_schedule_task transaction",
                source,
            })?;
        let found = find_active_schedule_task_tx(&tx, name).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit find_active_schedule_task transaction",
            source,
        })?;
        Ok(found)
    }
}

impl WriteStore {
    /// Returns an existing non-closed task carrying `schedule:<name>`, if any.
    pub async fn find_active_schedule_task(
        &self,
        name: &str,
    ) -> Result<Option<ActiveScheduleTask>, StoreError> {
        validate_schedule_name(name)?;
        let mut client = self.get_conn().await?;
        let tx = client
            .build_transaction()
            .isolation_level(IsolationLevel::RepeatableRead)
            .read_only(true)
            .start()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin find_active_schedule_task transaction",
                source,
            })?;
        let found = find_active_schedule_task_tx(&tx, name).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit find_active_schedule_task transaction",
            source,
        })?;
        Ok(found)
    }

    /// Upserts `qm.schedule_runs` for `input.name` and appends a canonical
    /// `schedule.evaluated` event to `qm.events`.
    pub async fn record_schedule_run(
        &self,
        input: &RecordScheduleRunInput,
    ) -> Result<ScheduleRun, StoreError> {
        validate_schedule_name(&input.name)?;
        let outcome = input.outcome.trim();
        if outcome.is_empty() {
            return Err(
                DomainError::InvalidInput("schedule outcome is required".to_string()).into(),
            );
        }
        let now = truncate_to_micros(input.now.unwrap_or_else(SystemTime::now));
        let actor = input.actor.trim();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_schedule_run transaction",
                source,
            })?;
        let run = upsert_schedule_run_tx(
            &tx,
            &input.name,
            outcome,
            input.task_id.as_deref(),
            &input.state_json,
            actor,
            now,
        )
        .await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_schedule_run transaction",
            source,
        })?;
        Ok(run)
    }

    /// Appends a schedule lifecycle event (such as `schedule.review_handoff` or
    /// `schedule.stuck_active`) to `qm.events`.
    pub async fn record_schedule_event(
        &self,
        event_kind: &str,
        schedule_name: &str,
        actor: &str,
        payload: &Value,
        now: Option<SystemTime>,
    ) -> Result<(), StoreError> {
        validate_schedule_name(schedule_name)?;
        let kind = event_kind.trim();
        if kind.is_empty() {
            return Err(DomainError::InvalidInput("event kind is required".to_string()).into());
        }
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));
        let actor = actor.trim();

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin record_schedule_event transaction",
                source,
            })?;
        append_event_tx(&tx, kind, "schedule", schedule_name, actor, payload, now).await?;
        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit record_schedule_event transaction",
            source,
        })?;
        Ok(())
    }

    /// Atomically enforces strict active-task deduplication under a per-schedule
    /// Postgres advisory lock (`schedule:<name>`). If any non-closed task
    /// carries `schedule:<name>`, records `skipped_active` in `qm.schedule_runs`
    /// and returns [`ScheduleTaskCreation::SkippedActive`]; otherwise inserts
    /// the new scheduled task cleanly inside the same transaction.
    pub async fn create_schedule_task_if_none_active(
        &self,
        schedule_name: &str,
        input: &CreateTaskInput,
        now: Option<SystemTime>,
    ) -> Result<ScheduleTaskCreation, StoreError> {
        validate_schedule_name(schedule_name)?;
        let title = input.title.trim();
        if title.is_empty() {
            return Err(
                DomainError::InvalidInput("schedule task title is required".to_string()).into(),
            );
        }
        let priority = input.priority.unwrap_or(DEFAULT_TASK_PRIORITY);
        if !(0..=4).contains(&priority) {
            return Err(DomainError::InvalidInput(format!(
                "priority must be between 0 and 4 (got {priority})"
            ))
            .into());
        }
        let issue_type = input
            .issue_type
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEFAULT_TASK_ISSUE_TYPE);
        let task_kind = input
            .task_kind
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(TASK_KIND_DEFAULT);
        if !is_valid_task_kind(task_kind) {
            return Err(
                DomainError::InvalidInput(format!("invalid task_kind {task_kind:?}")).into(),
            );
        }
        let repo = input
            .repo
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(ToString::to_string);
        let mut raw_labels = vec![format!("{SCHEDULE_LABEL_PREFIX}{schedule_name}")];
        raw_labels.extend(input.labels.iter().cloned());
        let labels = clean_labels(&raw_labels)?;
        let actor = input.actor.trim();
        let now = truncate_to_micros(now.unwrap_or_else(SystemTime::now));

        let mut client = self.get_conn().await?;
        let tx = client
            .transaction()
            .await
            .map_err(|source| StoreError::Query {
                context: "begin create_schedule_task transaction",
                source,
            })?;

        let lock_id = advisory_lock_id("schedule", schedule_name);
        tx.execute("SELECT pg_advisory_xact_lock($1)", &[&lock_id])
            .await
            .map_err(|source| StoreError::Query {
                context: "acquire schedule advisory lock",
                source,
            })?;

        if let Some(active) = find_active_schedule_task_tx(&tx, schedule_name).await? {
            let run = upsert_schedule_run_tx(
                &tx,
                schedule_name,
                SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
                Some(&active.id),
                &json!({
                    "active_task_id": active.id,
                    "active_status": active.status,
                }),
                actor,
                now,
            )
            .await?;
            tx.commit().await.map_err(|source| StoreError::Query {
                context: "commit skipped_active schedule run",
                source,
            })?;
            return Ok(ScheduleTaskCreation::SkippedActive { active, run });
        }

        let mut created_id: Option<String> = None;
        for _ in 0..TASK_ID_ATTEMPTS {
            let candidate = generate_task_id()?;
            tx.batch_execute("SAVEPOINT sp_sched_task")
                .await
                .map_err(|source| StoreError::Query {
                    context: "savepoint schedule task insert",
                    source,
                })?;
            let res = tx
                .execute(
                    "INSERT INTO qm.tasks ( \
                         id, title, description, design, acceptance_criteria, \
                         status, priority, issue_type, task_kind, repo, \
                         created_at, updated_at \
                     ) VALUES ( \
                         $1, $2, $3, $4, $5, \
                         'open', $6, $7, $8, $9, \
                         $10, $10 \
                     )",
                    &[
                        &candidate,
                        &title,
                        &input.description,
                        &input.design,
                        &input.acceptance_criteria,
                        &priority,
                        &issue_type,
                        &task_kind,
                        &repo,
                        &now,
                    ],
                )
                .await;
            match res {
                Ok(_) => {
                    tx.batch_execute("RELEASE SAVEPOINT sp_sched_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "release schedule task savepoint",
                            source,
                        })?;
                    created_id = Some(candidate);
                    break;
                }
                Err(err) if err.code() == Some(&SqlState::UNIQUE_VIOLATION) => {
                    tx.batch_execute("ROLLBACK TO SAVEPOINT sp_sched_task")
                        .await
                        .map_err(|source| StoreError::Query {
                            context: "rollback schedule task savepoint",
                            source,
                        })?;
                    continue;
                }
                Err(source) => {
                    return Err(StoreError::Query {
                        context: "insert scheduled task",
                        source,
                    });
                }
            }
        }
        let Some(task_id) = created_id else {
            return Err(StoreError::Conflict(format!(
                "failed to generate unique task id for schedule {schedule_name}"
            )));
        };

        for label in &labels {
            tx.execute(
                "INSERT INTO qm.task_labels (task_id, label, created_at) \
                 VALUES ($1, $2, $3) \
                 ON CONFLICT (task_id, label) DO NOTHING",
                &[&task_id, label, &now],
            )
            .await
            .map_err(|source| StoreError::Query {
                context: "insert scheduled task label",
                source,
            })?;
        }

        append_event_tx(
            &tx,
            "task.created",
            "task",
            &task_id,
            actor,
            &json!({
                "priority": priority,
                "issue_type": issue_type,
                "task_kind": task_kind,
                "repo": repo,
                "labels": labels,
                "schedule": schedule_name,
            }),
            now,
        )
        .await?;

        tx.commit().await.map_err(|source| StoreError::Query {
            context: "commit create_schedule_task transaction",
            source,
        })?;

        let detail = fetch_task_detail(&mut client, &task_id, 20).await?;
        Ok(ScheduleTaskCreation::Created(Box::new(detail)))
    }
}

fn validate_schedule_name(name: &str) -> Result<(), StoreError> {
    if !is_valid_schedule_name(name.trim()) {
        return Err(DomainError::InvalidInput(format!(
            "invalid schedule name {name:?} (expected ^[a-z0-9][a-z0-9_-]*$)"
        ))
        .into());
    }
    Ok(())
}

async fn find_active_schedule_task_tx(
    tx: &Transaction<'_>,
    name: &str,
) -> Result<Option<ActiveScheduleTask>, StoreError> {
    let label = format!("{SCHEDULE_LABEL_PREFIX}{}", name.trim());
    let row = tx
        .query_opt(
            "SELECT t.id, t.title, t.status \
             FROM qm.tasks t \
             JOIN qm.task_labels l ON l.task_id = t.id \
             WHERE l.label = $1 \
               AND t.status <> 'closed' \
             ORDER BY CASE WHEN t.status = 'open' THEN 1 ELSE 0 END ASC, t.id ASC \
             LIMIT 1",
            &[&label],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "check active task for schedule",
            source,
        })?;
    Ok(row.map(|r| ActiveScheduleTask {
        id: r.get(0),
        title: r.get(1),
        status: r.get(2),
    }))
}

async fn upsert_schedule_run_tx(
    tx: &Transaction<'_>,
    name: &str,
    outcome: &str,
    task_id: Option<&str>,
    state_json: &Value,
    actor: &str,
    now: SystemTime,
) -> Result<ScheduleRun, StoreError> {
    let state_text = serde_json::to_string(state_json).map_err(|err| {
        DomainError::InvalidInput(format!("serialize schedule state_json: {err}"))
    })?;
    let row = tx
        .query_one(
            "INSERT INTO qm.schedule_runs (name, last_eval_at, last_outcome, last_task_id, state_json, updated_at) \
             VALUES ($1, $2, $3, $4, $5::text::jsonb, $2) \
             ON CONFLICT (name) DO UPDATE \
             SET last_eval_at = EXCLUDED.last_eval_at, \
                 last_outcome = EXCLUDED.last_outcome, \
                 last_task_id = COALESCE(EXCLUDED.last_task_id, qm.schedule_runs.last_task_id), \
                 state_json = EXCLUDED.state_json, \
                 updated_at = EXCLUDED.updated_at \
             RETURNING name, last_eval_at, last_outcome, last_task_id, updated_at",
            &[&name, &now, &outcome, &task_id, &state_text],
        )
        .await
        .map_err(|source| StoreError::Query {
            context: "upsert qm.schedule_runs",
            source,
        })?;

    append_event_tx(
        tx,
        EVENT_SCHEDULE_EVALUATED,
        "schedule",
        name,
        actor,
        &json!({
            "outcome": outcome,
            "task_id": task_id,
            "state": state_json,
        }),
        now,
    )
    .await?;

    let last_eval_at: Option<SystemTime> = row.get(1);
    let updated_at: SystemTime = row.get(4);
    Ok(ScheduleRun {
        name: row.get(0),
        last_eval_at: last_eval_at.map(format_system_time_rfc3339),
        last_outcome: row.get(2),
        last_task_id: row.get(3),
        updated_at: format_system_time_rfc3339(updated_at),
    })
}

/// Discovers configured schedule markdown files under `dir` (`*.md`), ignoring
/// backup files (`*.bak-*`) and directories. Missing directories yield an empty
/// list rather than failing.
pub fn discover_configured_schedules(dir: &Path) -> Result<Vec<ConfiguredSchedule>, StoreError> {
    let entries = match fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if err.kind() == ErrorKind::NotFound => return Ok(Vec::new()),
        Err(source) => {
            return Err(StoreError::Io {
                path: dir.to_path_buf(),
                source,
            });
        }
    };

    let mut out = Vec::new();
    for entry in entries {
        let entry = entry.map_err(|source| StoreError::Io {
            path: dir.to_path_buf(),
            source,
        })?;
        let path = entry.path();
        if path.is_dir() {
            continue;
        }
        let Some(file_name) = path.file_name().and_then(|s| s.to_str()) else {
            continue;
        };
        if file_name.contains(".bak-") {
            continue;
        }
        let Some(stem) = file_name.strip_suffix(".md") else {
            continue;
        };
        if stem.is_empty() {
            continue;
        }

        let title = fs::read_to_string(&path).ok().and_then(|raw| {
            raw.lines()
                .map(str::trim)
                .find(|line| !line.is_empty())
                .map(|line| line.trim_start_matches('#').trim().to_string())
                .filter(|line| !line.is_empty())
        });

        out.push(ConfiguredSchedule {
            name: stem.to_string(),
            file_path: path.display().to_string(),
            title,
        });
    }

    out.sort_by(|a, b| a.name.cmp(&b.name));
    Ok(out)
}

/// Outer-joins configured schedule files with `qm_core.schedule_runs` rows by
/// schedule name, sorted alphabetically.
pub fn merge_schedules(
    configured: Vec<ConfiguredSchedule>,
    runs: Vec<ScheduleRun>,
) -> Vec<ScheduleEntry> {
    let mut by_name: BTreeMap<String, ScheduleEntry> = BTreeMap::new();

    for cfg in configured {
        by_name.insert(
            cfg.name.clone(),
            ScheduleEntry {
                name: cfg.name,
                configured: true,
                file_path: Some(cfg.file_path),
                title: cfg.title,
                last_eval_at: None,
                last_outcome: None,
                last_task_id: None,
            },
        );
    }

    for run in runs {
        let outcome = if run.last_outcome.is_empty() {
            None
        } else {
            Some(run.last_outcome)
        };
        let entry = by_name
            .entry(run.name.clone())
            .or_insert_with(|| ScheduleEntry {
                name: run.name,
                configured: false,
                file_path: None,
                title: None,
                last_eval_at: None,
                last_outcome: None,
                last_task_id: None,
            });
        entry.last_eval_at = run.last_eval_at;
        entry.last_outcome = outcome;
        entry.last_task_id = run.last_task_id;
    }

    by_name.into_values().collect()
}

#[cfg(test)]
mod tests {
    use std::time::{SystemTime, UNIX_EPOCH};

    use super::*;

    fn temp_test_dir(tag: &str) -> std::path::PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "qm-store-schedules-{tag}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn discovers_markdown_schedules_and_ignores_backups() {
        let dir = temp_test_dir("discover");
        fs::write(
            dir.join("daily-distill.md"),
            "Automation: Daily distillation\n\nDetails here.\n",
        )
        .unwrap();
        fs::write(
            dir.join("daily-distill.md.bak-20261218T223526"),
            "old backup\n",
        )
        .unwrap();
        fs::write(dir.join("stale.bak-20261219.md"), "backup with .md\n").unwrap();
        fs::write(dir.join("notes.txt"), "not markdown\n").unwrap();
        fs::write(dir.join("resolve-linear.md"), "\n# Linear Sweep\n").unwrap();

        let found = discover_configured_schedules(&dir).unwrap();
        let _ = fs::remove_dir_all(&dir);

        assert_eq!(found.len(), 2);
        assert_eq!(found[0].name, "daily-distill");
        assert_eq!(
            found[0].title.as_deref(),
            Some("Automation: Daily distillation")
        );
        assert_eq!(found[1].name, "resolve-linear");
        assert_eq!(found[1].title.as_deref(), Some("Linear Sweep"));
    }

    #[test]
    fn missing_schedules_directory_returns_empty() {
        let missing = std::env::temp_dir().join("qm-store-does-not-exist-schedules");
        let found = discover_configured_schedules(&missing).unwrap();
        assert!(found.is_empty());
    }

    #[test]
    fn merges_configured_and_run_state() {
        let configured = vec![
            ConfiguredSchedule {
                name: "alpha".to_string(),
                file_path: "/tmp/alpha.md".to_string(),
                title: Some("Alpha".to_string()),
            },
            ConfiguredSchedule {
                name: "beta".to_string(),
                file_path: "/tmp/beta.md".to_string(),
                title: Some("Beta".to_string()),
            },
        ];
        let runs = vec![
            ScheduleRun {
                name: "beta".to_string(),
                last_eval_at: Some("2026-12-21T12:00:00Z".to_string()),
                last_outcome: "dispatched".to_string(),
                last_task_id: Some("t-123".to_string()),
                updated_at: "2026-12-21T12:00:00Z".to_string(),
            },
            ScheduleRun {
                name: "gamma".to_string(),
                last_eval_at: None,
                last_outcome: "skipped_active".to_string(),
                last_task_id: None,
                updated_at: "2026-12-21T12:00:00Z".to_string(),
            },
        ];

        let merged = merge_schedules(configured, runs);
        assert_eq!(merged.len(), 3);

        assert_eq!(merged[0].name, "alpha");
        assert!(merged[0].configured);
        assert!(merged[0].last_outcome.is_none());

        assert_eq!(merged[1].name, "beta");
        assert!(merged[1].configured);
        assert_eq!(merged[1].last_outcome.as_deref(), Some("dispatched"));
        assert_eq!(merged[1].last_task_id.as_deref(), Some("t-123"));

        assert_eq!(merged[2].name, "gamma");
        assert!(!merged[2].configured);
        assert_eq!(merged[2].last_outcome.as_deref(), Some("skipped_active"));
    }
}
