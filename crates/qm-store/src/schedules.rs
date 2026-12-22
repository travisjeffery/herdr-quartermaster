use std::collections::BTreeMap;
use std::fs;
use std::io::ErrorKind;
use std::path::Path;

use crate::error::StoreError;
use crate::models::{ConfiguredSchedule, ScheduleEntry, ScheduleRun};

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
