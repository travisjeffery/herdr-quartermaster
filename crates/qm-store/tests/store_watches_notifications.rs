//! Throwaway-Postgres integration tests for Migration `0009_watches_notifications`,
//! `crates/qm-store/src/watches.rs`, `crates/qm-store/src/notifications.rs`,
//! and extended `fetch_upcoming_deadlines` (`listen.rs`).
//!
//! Never touches `/run/user/1000/qm-pg` or live database `quartermaster`.

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use qm_store::{
    clean_posix_path, parse_rfc3339_utc, sha256_hex, verify_evidence_artifact_receipt,
    CompleteWatchEvalInput, ConnectConfig, CreateTaskInput, CreateWatchInput, DeadlineKind,
    EnqueueNotificationInput, NotificationCategory, NotificationCommand, NotificationState,
    NotificationUrgency, QuietHoursConfig, Store, StoreError, UpsertPushSubscriptionInput,
    WakeWindow, WatchCommand, WatchEvalOutcome, WatchListFilter, WatchOnTrigger, WatchProbeKind,
    WatchProbeReceiptInput, WatchState, WriteStore, CURRENT_SCHEMA_VERSION, DEFAULT_PG_SOCKET,
    MIGRATIONS,
};
use serde_json::json;
use tokio_postgres::NoTls;

static CLUSTER_SEQ: AtomicU64 = AtomicU64::new(1);

struct PgBinaries {
    initdb: PathBuf,
    pg_ctl: PathBuf,
    createdb: PathBuf,
}

fn is_executable_file(path: &Path) -> bool {
    let Ok(meta) = std::fs::metadata(path) else {
        return false;
    };
    if !meta.is_file() {
        return false;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        meta.permissions().mode() & 0o111 != 0
    }
    #[cfg(not(unix))]
    {
        true
    }
}

fn absolutize(path: PathBuf) -> PathBuf {
    if path.is_absolute() {
        path
    } else if let Ok(cwd) = std::env::current_dir() {
        cwd.join(path)
    } else {
        path
    }
}

fn path_dirs() -> Vec<PathBuf> {
    std::env::var_os("PATH")
        .map(|v| std::env::split_paths(&v).collect())
        .unwrap_or_default()
}

fn find_in_dirs(name: &str, dirs: &[PathBuf]) -> Option<PathBuf> {
    dirs.iter().find_map(|dir| {
        let cand = absolutize(dir.join(name));
        is_executable_file(&cand).then_some(cand)
    })
}

fn binaries_in_dir(dir: &Path) -> Option<PgBinaries> {
    let initdb = absolutize(dir.join("initdb"));
    let pg_ctl = absolutize(dir.join("pg_ctl"));
    let createdb = absolutize(dir.join("createdb"));
    if is_executable_file(&initdb) && is_executable_file(&pg_ctl) && is_executable_file(&createdb) {
        Some(PgBinaries {
            initdb,
            pg_ctl,
            createdb,
        })
    } else {
        None
    }
}

fn versioned_bin_dirs(parent: &Path, prefix: &str) -> Vec<PathBuf> {
    let Ok(entries) = std::fs::read_dir(parent) else {
        return Vec::new();
    };
    let mut found: Vec<(Vec<u64>, PathBuf)> = entries
        .flatten()
        .filter_map(|entry| {
            let name = entry.file_name();
            let name = name.to_str()?;
            let ver_str = name.strip_prefix(prefix)?;
            if ver_str.is_empty() {
                return None;
            }
            let ver: Option<Vec<u64>> = ver_str.split('.').map(|p| p.parse::<u64>().ok()).collect();
            let ver = ver?;
            let bin_dir = entry.path().join("bin");
            bin_dir.is_dir().then_some((ver, bin_dir))
        })
        .collect();
    found.sort_by(|a, b| b.0.cmp(&a.0));
    found.into_iter().map(|(_, dir)| dir).collect()
}

fn common_pg_bin_dirs() -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    dirs.extend(versioned_bin_dirs(Path::new("/usr/lib/postgresql"), ""));
    dirs.extend(versioned_bin_dirs(Path::new("/usr"), "pgsql-"));
    dirs.push(PathBuf::from("/usr/local/pgsql/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/opt/homebrew/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/opt/homebrew/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/opt/homebrew/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/usr/local/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/usr/local/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/usr/local/bin"));
    dirs
}

fn pg_config_bindirs(path_entries: &[PathBuf], common_dirs: &[PathBuf]) -> Vec<PathBuf> {
    let mut pg_configs = Vec::new();
    if let Some(p) = find_in_dirs("pg_config", path_entries) {
        pg_configs.push(p);
    }
    for dir in common_dirs {
        let cand = absolutize(dir.join("pg_config"));
        if is_executable_file(&cand) && !pg_configs.contains(&cand) {
            pg_configs.push(cand);
        }
    }
    let mut bindirs = Vec::new();
    for pg_config in pg_configs {
        let Ok(out) = Command::new(&pg_config).arg("--bindir").output() else {
            continue;
        };
        if !out.status.success() {
            continue;
        }
        let dir = String::from_utf8_lossy(&out.stdout).trim().to_string();
        if dir.is_empty() {
            continue;
        }
        let dir = absolutize(PathBuf::from(dir));
        if dir.is_dir() && !bindirs.contains(&dir) {
            bindirs.push(dir);
        }
    }
    bindirs
}

fn find_pg_binaries() -> Option<PgBinaries> {
    let path_entries = path_dirs();
    if let Some(initdb) = find_in_dirs("initdb", &path_entries) {
        if let Some(parent) = initdb.parent() {
            if let Some(bins) = binaries_in_dir(parent) {
                return Some(bins);
            }
        }
        if let (Some(pg_ctl), Some(createdb)) = (
            find_in_dirs("pg_ctl", &path_entries),
            find_in_dirs("createdb", &path_entries),
        ) {
            return Some(PgBinaries {
                initdb,
                pg_ctl,
                createdb,
            });
        }
    }

    let common_dirs = common_pg_bin_dirs();
    let config_dirs = pg_config_bindirs(&path_entries, &common_dirs);
    for dir in &config_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    for dir in &common_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    let all_dirs: Vec<PathBuf> = path_entries
        .into_iter()
        .chain(config_dirs)
        .chain(common_dirs)
        .collect();
    Some(PgBinaries {
        initdb: find_in_dirs("initdb", &all_dirs)?,
        pg_ctl: find_in_dirs("pg_ctl", &all_dirs)?,
        createdb: find_in_dirs("createdb", &all_dirs)?,
    })
}

struct EphemeralPg {
    root_dir: PathBuf,
    pgdata: PathBuf,
    socket_dir: PathBuf,
    pg_ctl: PathBuf,
    user: String,
    dbname: String,
}

impl EphemeralPg {
    fn start(tag: &str, test_name: &str) -> Option<Self> {
        let Some(bins) = find_pg_binaries() else {
            if std::env::var_os("CI").is_some() {
                panic!("{test_name}: PostgreSQL binaries (initdb/pg_ctl/createdb) not found on CI");
            }
            eprintln!("skipping {test_name}: PostgreSQL binaries not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-watch-test-{tag}-{pid}-{seq}"));
        let pgdata = root_dir.join("data");
        let socket_dir = root_dir.join("sock");
        let log_file = root_dir.join("pg.log");

        assert_ne!(
            clean_posix_path(&socket_dir.to_string_lossy()),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "tests must never touch live /run/user/1000/qm-pg"
        );
        let _ = std::fs::remove_dir_all(&root_dir);
        std::fs::create_dir_all(&socket_dir).unwrap();

        let user = std::env::var("USER")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "tj".into());
        let dbname = format!("qm_watch_test_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "-A",
                "trust",
                "--encoding=UTF8",
            ])
            .output()
            .expect("initdb");
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!("-k {} -h ''", socket_dir.display());
        let start = Command::new(&bins.pg_ctl)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-l",
                log_file.to_str().unwrap(),
                "-o",
                &opts,
                "-w",
                "start",
            ])
            .output()
            .expect("pg_ctl start");
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}",
            String::from_utf8_lossy(&start.stderr)
        );

        let create = Command::new(&bins.createdb)
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("createdb");
        assert!(
            create.status.success(),
            "createdb failed: {}",
            String::from_utf8_lossy(&create.stderr)
        );

        Some(Self {
            root_dir,
            pgdata,
            socket_dir,
            pg_ctl: bins.pg_ctl,
            user,
            dbname,
        })
    }

    fn connect_config(&self) -> ConnectConfig {
        ConnectConfig {
            host: self.socket_dir.to_string_lossy().into_owned(),
            dbname: self.dbname.clone(),
            user: self.user.clone(),
            max_pool_size: 4,
        }
    }
}

impl Drop for EphemeralPg {
    fn drop(&mut self) {
        let _ = Command::new(&self.pg_ctl)
            .args([
                "-D",
                self.pgdata.to_str().unwrap(),
                "-m",
                "immediate",
                "-w",
                "stop",
            ])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

#[tokio::test]
async fn migration_0009_watches_notifications_deadlines_and_dedupe_lifecycle() {
    let Some(pg) = EphemeralPg::start("m0009", "migration_0009") else {
        return;
    };
    let cfg = pg.connect_config();

    // 1. Seed schema at v8 (migrations 0001..=0008), verify Store::connect refuses v8, then upgrade to v9.
    let mut pg_cfg = tokio_postgres::Config::new();
    pg_cfg.host(&cfg.host).dbname(&cfg.dbname).user(&cfg.user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.unwrap();
    tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .batch_execute(
            "CREATE SCHEMA IF NOT EXISTS qm; \
             CREATE TABLE IF NOT EXISTS qm.schema_migrations ( \
                 version INTEGER PRIMARY KEY CHECK (version > 0), \
                 name TEXT NOT NULL CHECK (name <> ''), \
                 checksum_sha256 TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'), \
                 applied_at TIMESTAMPTZ NOT NULL DEFAULT now() \
             );",
        )
        .await
        .unwrap();
    for mig in &MIGRATIONS[..8] {
        let checksum = sha256_hex(mig.sql.as_bytes());
        admin.batch_execute(mig.sql).await.unwrap();
        admin
            .execute(
                "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)",
                &[&mig.version, &mig.name, &checksum],
            )
            .await
            .unwrap();
    }

    let err = Store::connect(cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 8,
            expected,
            ..
        } if expected == CURRENT_SCHEMA_VERSION
    ));

    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = unchecked.migrate().await.unwrap();
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);
    assert_eq!(
        status.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    // 2. Arm a watch with wake window + TTL + max_triggers=1, verify deadlines & evaluation receipt.
    let t0 = parse_rfc3339_utc("2026-12-26T04:00:00Z").unwrap(); // outside 08:00-22:00 UTC
    let task = writer
        .create_task(&CreateTaskInput {
            title: "Watch parent task".into(),
            actor: "test".into(),
            ..Default::default()
        })
        .await
        .unwrap();

    let watch = writer
        .arm_watch(&CreateWatchInput {
            label: "PR #99 CI".into(),
            probe_kind: WatchProbeKind::GhPr,
            probe_spec_json: json!({ "repo": "o/r", "pr": 99 }),
            on_trigger: WatchOnTrigger::WakeAssistant,
            interval_secs: 60,
            max_triggers: Some(1),
            wake_window: Some(WakeWindow::new("UTC", "08:00", "22:00").unwrap()),
            initial_cursor: None,
            task_id: Some(task.id.clone()),
            source_turn_id: None,
            root_correlation_id: "root-watch-1".into(),
            causal_depth: None,
            next_check_at: Some(t0),
            expires_at: Some(t0 + Duration::from_secs(6 * 3600)),
            actor: "test".into(),
            now: Some(t0),
        })
        .await
        .unwrap();
    assert_eq!(watch.state, WatchState::Armed);

    // Deadlines should include WatchPoll and WatchExpiry.
    let deadlines = reader
        .upcoming_reconcile_deadlines(Duration::from_secs(3600))
        .await
        .unwrap();
    assert!(deadlines
        .iter()
        .any(|d| d.kind == DeadlineKind::WatchPoll && d.entity_id == watch.watch_id));
    assert!(deadlines
        .iter()
        .any(|d| d.kind == DeadlineKind::WatchExpiry && d.entity_id == watch.watch_id));

    // Begin evaluation -> eval_fencing=1 -> ConditionMet outside wake window -> Snoozed + watch_probe artifact!
    let leased = writer
        .begin_watch_evaluation(&watch.watch_id, false, Some(t0))
        .await
        .unwrap();
    assert_eq!(leased.state, WatchState::Evaluating);
    assert_eq!(leased.eval_fencing, 1);

    let eval_res = writer
        .complete_watch_evaluation(&CompleteWatchEvalInput {
            watch_id: watch.watch_id.clone(),
            eval_fencing: 1,
            command: WatchCommand::ConditionMet {
                eval_fencing: 1,
                next_cursor: json!({ "head_sha": "1234" }),
                snooze_payload: Some(json!({ "summary": "CI passed" })),
                next_check_override: None,
            },
            evidence_json: json!({ "state": "GREEN" }),
            receipt: Some(WatchProbeReceiptInput {
                watch_id: watch.watch_id.clone(),
                probe_kind: WatchProbeKind::GhPr,
                target_summary: "o/r#99".into(),
                passed: true,
                output_snippet: "CI green".into(),
                raw_evidence: json!({ "state": "GREEN" }),
                duration_ms: 15,
                actor: "watch_engine".into(),
            }),
            duration_ms: 15,
            actor: "watch_engine".into(),
            now: Some(t0),
        })
        .await
        .unwrap();
    assert_eq!(eval_res.watch.state, WatchState::Snoozed);
    assert_eq!(eval_res.evaluation.outcome, WatchEvalOutcome::Snoozed);
    assert!(!eval_res.emit_trigger);
    let art_id = eval_res
        .evaluation
        .artifact_id
        .expect("watch_probe artifact");
    let art = reader.get_evidence_artifact(&art_id).await.unwrap();
    assert!(verify_evidence_artifact_receipt(&art).unwrap());

    // Deadlines should now include WakeWindowOpen!
    let deadlines2 = reader
        .upcoming_reconcile_deadlines(Duration::from_secs(3600))
        .await
        .unwrap();
    assert!(deadlines2
        .iter()
        .any(|d| d.kind == DeadlineKind::WakeWindowOpen && d.entity_id == watch.watch_id));

    // Wake snoozed watch at 08:00 UTC -> Triggered (max_triggers = 1 reached).
    let wake_t = parse_rfc3339_utc("2026-12-26T08:00:00Z").unwrap();
    let woken = writer
        .wake_snoozed_watch(&watch.watch_id, None, "watch_engine", Some(wake_t))
        .await
        .unwrap();
    assert_eq!(woken.watch.state, WatchState::Triggered);
    assert_eq!(woken.watch.trigger_count, 1);
    assert!(woken.emit_trigger);

    // Active watches list excludes terminal watches unless include_terminal=true.
    let active = reader
        .list_watches(&WatchListFilter {
            include_terminal: false,
            limit: 20,
            ..Default::default()
        })
        .await
        .unwrap();
    assert!(active.is_empty());

    // 3. Notifications: quiet-hours hold, dedupe supersession, resolution cancel, and push subscriptions.
    let qh = QuietHoursConfig::new("UTC", "22:00", "08:00").unwrap();
    let night = parse_rfc3339_utc("2026-12-26T23:00:00Z").unwrap();
    let n1 = writer
        .enqueue_notification(&EnqueueNotificationInput {
            dedupe_key: "pr:o/r#99".into(),
            category: NotificationCategory::Watch,
            urgency: NotificationUrgency::Normal,
            title: "PR #99 ready".into(),
            body: "checks passed".into(),
            click_path: "/desk".into(),
            source_event_id: None,
            quiet_hours: Some(qh.clone()),
            actor: "notify".into(),
            now: Some(night),
        })
        .await
        .unwrap();
    assert_eq!(n1.episode.state, NotificationState::HeldQuiet);

    // Superseding with same dedupe_key transitions n1 -> superseded and inserts n2 cleanly.
    let n2 = writer
        .enqueue_notification(&EnqueueNotificationInput {
            dedupe_key: "pr:o/r#99".into(),
            category: NotificationCategory::Watch,
            urgency: NotificationUrgency::Critical,
            title: "PR #99 merged".into(),
            body: "merged cleanly".into(),
            click_path: "/desk".into(),
            source_event_id: None,
            quiet_hours: Some(qh.clone()),
            actor: "notify".into(),
            now: Some(night + Duration::from_secs(30)),
        })
        .await
        .unwrap();
    assert_eq!(
        n2.superseded_episode_id.as_deref(),
        Some(n1.episode.episode_id.as_str())
    );
    assert_eq!(n2.episode.state, NotificationState::HeldQuiet);

    // Deadlines should include QuietHoursEnd.
    let deadlines3 = reader
        .upcoming_reconcile_deadlines(Duration::from_secs(3600))
        .await
        .unwrap();
    assert!(deadlines3
        .iter()
        .any(|d| d.kind == DeadlineKind::QuietHoursEnd && d.entity_id == n2.episode.episode_id));

    // Resolving during quiet hours cancels n2 so release at 08:00 returns 0 episodes!
    let canceled = writer
        .cancel_notification_by_dedupe_key(
            "pr:o/r#99",
            "notify",
            Some(night + Duration::from_secs(60)),
        )
        .await
        .unwrap()
        .expect("canceled episode");
    assert_eq!(canceled.state, NotificationState::Canceled);

    let morning = parse_rfc3339_utc("2026-12-27T08:00:00Z").unwrap();
    let released = writer
        .release_due_quiet_notifications(morning)
        .await
        .unwrap();
    assert!(released.is_empty());

    // Delivery attempt -> Unknown (never retried).
    let n3 = writer
        .enqueue_notification(&EnqueueNotificationInput {
            dedupe_key: "watch:wtc-x".into(),
            category: NotificationCategory::Watch,
            urgency: NotificationUrgency::Normal,
            title: "Morning check".into(),
            body: "ok".into(),
            click_path: "/desk".into(),
            source_event_id: None,
            quiet_hours: Some(qh.clone()),
            actor: "notify".into(),
            now: Some(morning),
        })
        .await
        .unwrap();
    let attempting = writer
        .begin_notification_attempts(
            std::slice::from_ref(&n3.episode.episode_id),
            Some(&qh),
            morning,
        )
        .await
        .unwrap();
    assert_eq!(attempting.len(), 1);
    assert_eq!(attempting[0].attempts, 1);

    let unk = writer
        .complete_notification_attempt(
            &n3.episode.episode_id,
            NotificationCommand::MarkUnknown,
            "notify",
            Some(morning),
        )
        .await
        .unwrap();
    assert_eq!(unk.state, NotificationState::Unknown);
    assert!(writer
        .list_due_notifications(morning + Duration::from_secs(120), 20)
        .await
        .unwrap()
        .is_empty());

    // Push subscription upsert + delete.
    let sub = writer
        .upsert_push_subscription(&UpsertPushSubscriptionInput {
            device_name: "iphone".into(),
            endpoint: "https://web.push.apple.com/example-sub-1".into(),
            p256dh: "BNcRdreALRFXTkOOUHK1EtK2wtaz5Ry4YfYCA_0QTpQtUbVlUls0VJXg7A8u-Ts1XbjhazAkj7I99e8QcYP7DkM".into(),
            auth_secret: "tBHItJI5svbpez7KI4CCXg".into(),
            now: Some(morning),
        })
        .await
        .unwrap();
    assert_eq!(reader.list_push_subscriptions().await.unwrap().len(), 1);
    assert!(writer.delete_push_subscription(&sub.sub_id).await.unwrap());
    assert!(reader.list_push_subscriptions().await.unwrap().is_empty());

    // Watch engine advisory lock is distinct from reconcile_engine lock.
    let lock_r = writer.try_acquire_reconcile_engine_lock().await.unwrap();
    assert!(lock_r.is_some());
    let lock_w = writer.try_acquire_watch_engine_lock().await.unwrap();
    assert!(lock_w.is_some());
    let lock_w2 = writer.try_acquire_watch_engine_lock().await.unwrap();
    assert!(lock_w2.is_none());
    lock_w.unwrap().release().await;
    lock_r.unwrap().release().await;
}
