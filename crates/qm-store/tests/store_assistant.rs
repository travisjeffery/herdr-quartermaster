//! Throwaway-Postgres integration tests for Migration `0007_assistant_core`
//! and `qm-store::assistant`.
//!
//! Spins up an isolated ephemeral `initdb` + `pg_ctl` cluster in a temp
//! directory so these tests ALWAYS run during `cargo test --workspace` without
//! ever touching the live `/run/user/1000/qm-pg` cluster.

use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};

use qm_store::{
    clean_posix_path, sha256_hex, AdmitDeskInputRequest, CompleteDeskTurnRequest, ConnectConfig,
    InputMode, InputSource, InputState, ReconcileAction, RunnerKind, StartDeskTurnRequest, Store,
    StoreError, StreamEventKind, WriteStore, CURRENT_SCHEMA_VERSION, DEFAULT_PG_SOCKET, MIGRATIONS,
};
use serde_json::json;
use tokio_postgres::{Config as PgConfig, NoTls};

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

    // 1. Bare names on PATH (prefer siblings of initdb when present).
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

    // 2. `pg_config --bindir` (pg_config on PATH or under common install paths).
    let common_dirs = common_pg_bin_dirs();
    let config_dirs = pg_config_bindirs(&path_entries, &common_dirs);
    for dir in &config_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }

    // 3. Common install paths (highest version first).
    for dir in &common_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }

    // 4. Fallback if binaries are split across candidate directories.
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

struct EphemeralPgCluster {
    root_dir: PathBuf,
    pgdata: PathBuf,
    socket_dir: PathBuf,
    pg_ctl: PathBuf,
    user: String,
    dbname: String,
}

impl EphemeralPgCluster {
    fn start(tag: &str, test_name: &str) -> Option<Self> {
        let Some(bins) = find_pg_binaries() else {
            eprintln!("skipping {test_name}: PostgreSQL initdb/pg_ctl/createdb not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-s1-pg-{tag}-{pid}-{seq}"));
        let pgdata = root_dir.join("data");
        let socket_dir = root_dir.join("sock");
        let log_file = root_dir.join("postgres.log");

        assert_ne!(
            clean_posix_path(&socket_dir.to_string_lossy()),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "throwaway cluster must never point at live socket"
        );

        let _ = std::fs::remove_dir_all(&root_dir);
        std::fs::create_dir_all(&socket_dir).expect("create throwaway socket dir");

        let user = std::env::var("USER")
            .ok()
            .filter(|v| !v.trim().is_empty())
            .unwrap_or_else(|| "tj".to_string());
        let dbname = format!("qm_s1_test_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "--auth=trust",
                "--no-locale",
                "--encoding=UTF8",
            ])
            .output()
            .unwrap_or_else(|e| panic!("spawn initdb ({}): {e}", bins.initdb.display()));
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!(
            "-k {} -h '' -F -c listen_addresses='' -c fsync=off -c synchronous_commit=off",
            socket_dir.display()
        );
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
            .unwrap_or_else(|e| panic!("spawn pg_ctl start ({}): {e}", bins.pg_ctl.display()));
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}\nlog: {}",
            String::from_utf8_lossy(&start.stderr),
            std::fs::read_to_string(&log_file).unwrap_or_default()
        );

        let cluster = Self {
            root_dir,
            pgdata,
            socket_dir,
            pg_ctl: bins.pg_ctl,
            user,
            dbname,
        };

        let createdb = Command::new(&bins.createdb)
            .args([
                "-h",
                cluster.socket_dir.to_str().unwrap(),
                "-U",
                &cluster.user,
                &cluster.dbname,
            ])
            .output()
            .unwrap_or_else(|e| panic!("spawn createdb ({}): {e}", bins.createdb.display()));
        assert!(
            createdb.status.success(),
            "createdb failed: {}",
            String::from_utf8_lossy(&createdb.stderr)
        );

        Some(cluster)
    }

    fn connect_config(&self) -> ConnectConfig {
        ConnectConfig {
            host: self.socket_dir.to_string_lossy().to_string(),
            dbname: self.dbname.clone(),
            user: self.user.clone(),
            max_pool_size: 4,
        }
    }

    async fn admin_client(&self) -> tokio_postgres::Client {
        let mut cfg = PgConfig::new();
        cfg.host(self.socket_dir.to_str().unwrap())
            .user(&self.user)
            .dbname(&self.dbname);
        let (client, conn) = cfg.connect(NoTls).await.expect("connect throwaway admin");
        tokio::spawn(async move {
            let _ = conn.await;
        });
        client
    }
}

impl Drop for EphemeralPgCluster {
    fn drop(&mut self) {
        let _ = Command::new(&self.pg_ctl)
            .args([
                "-D",
                self.pgdata.to_str().unwrap(),
                "-m",
                "immediate",
                "stop",
            ])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

#[tokio::test]
async fn migration_0007_fresh_upgrade_from_v6_checksum_and_no_desk_foldback_table() {
    let Some(cluster) = EphemeralPgCluster::start(
        "mig0007",
        "migration_0007_fresh_upgrade_from_v6_checksum_and_no_desk_foldback_table",
    ) else {
        return;
    };
    let cfg = cluster.connect_config();
    let admin = cluster.admin_client().await;

    // 1. Fresh migrate to CURRENT_SCHEMA_VERSION.
    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = unchecked.migrate().await.unwrap();
    assert_eq!(
        status.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);

    // Verify qm.desk_foldback was NOT created (fold-backs live in qm.desk_carry.pending_foldbacks).
    let foldback_table: Option<String> = admin
        .query_one("SELECT to_regclass('qm.desk_foldback')::text", &[])
        .await
        .unwrap()
        .get(0);
    assert_eq!(foldback_table, None, "qm.desk_foldback must not exist");

    let carry_col: Option<String> = admin
        .query_opt(
            "SELECT column_name FROM information_schema.columns \
             WHERE table_schema = 'qm' AND table_name = 'desk_carry' AND column_name = 'pending_foldbacks'",
            &[],
        )
        .await
        .unwrap()
        .map(|r| r.get(0));
    assert_eq!(carry_col.as_deref(), Some("pending_foldbacks"));

    // 2. Simulate an existing v6 DB (migrations 0001..=0006 only) and upgrade to v7.
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();
    admin
        .batch_execute(
            "CREATE SCHEMA qm; \
             CREATE TABLE qm.schema_migrations ( \
                 version INTEGER PRIMARY KEY CHECK (version > 0), \
                 name TEXT NOT NULL CHECK (name <> ''), \
                 checksum_sha256 TEXT NOT NULL CHECK (checksum_sha256 ~ '^[0-9a-f]{64}$'), \
                 applied_at TIMESTAMPTZ NOT NULL DEFAULT now() \
             );",
        )
        .await
        .unwrap();
    for mig in &MIGRATIONS[..6] {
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

    // Read-only Store::connect refuses v6 when expected is CURRENT_SCHEMA_VERSION.
    let err = Store::connect(cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 6,
            expected,
            ..
        } if expected == CURRENT_SCHEMA_VERSION
    ));

    // Running migrate() upgrades v6 -> CURRENT_SCHEMA_VERSION cleanly and verifies 0001..=0006 checksums.
    let upgraded = unchecked.migrate().await.unwrap();
    assert_eq!(
        upgraded.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(upgraded.max_version, CURRENT_SCHEMA_VERSION);

    // 3. Tampering with migration 7 checksum must trigger MigrationChecksumMismatch.
    admin
        .execute(
            "UPDATE qm.schema_migrations SET checksum_sha256 = $1 WHERE version = 7",
            &[&"0".repeat(64)],
        )
        .await
        .unwrap();
    let tamper_err = unchecked.migrate().await.unwrap_err();
    assert!(matches!(
        tamper_err,
        StoreError::MigrationChecksumMismatch { version: 7, .. }
    ));
}

#[tokio::test]
async fn assistant_store_idempotency_conflict_turns_carry_foldbacks_and_uncertain_reconcile() {
    let Some(cluster) = EphemeralPgCluster::start(
        "asst",
        "assistant_store_idempotency_conflict_turns_carry_foldbacks_and_uncertain_reconcile",
    ) else {
        return;
    };
    let cfg = cluster.connect_config();

    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    unchecked.migrate().await.unwrap();
    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg).await.unwrap();

    let thread = writer
        .ensure_default_desk_thread(RunnerKind::Agy, "gemini-4-neon-high")
        .await
        .unwrap();
    assert!(thread.thread_id.starts_with("thr-"));
    assert!(thread.stream_id.starts_with("str-"));

    // 1. Transactional input admission + dedupe + conflict.
    let req = AdmitDeskInputRequest {
        input_id: "inp-001".to_string(),
        thread_id: thread.thread_id.clone(),
        client_id: "pwa-1".to_string(),
        source: InputSource::Operator,
        mode: InputMode::Normal,
        text_body: "summarize ready tasks".to_string(),
        reply_to: None,
        attachment_ids: Vec::new(),
        causation_event_id: None,
        root_correlation_id: "corr-1".to_string(),
        causal_depth: 0,
    };
    let first = writer.admit_desk_input(&req).await.unwrap();
    assert!(!first.deduped);
    assert_eq!(first.input.state, InputState::Admitted);
    let ev1 = first.stream_event.expect("admit stream event");
    assert_eq!(ev1.kind, StreamEventKind::InputAdmitted);

    // Identical (input_id, payload_sha256) => deduped, zero extra stream event.
    let dup = writer.admit_desk_input(&req).await.unwrap();
    assert!(dup.deduped);
    assert!(dup.stream_event.is_none());
    assert_eq!(dup.input.input_id, "inp-001");

    // Same input_id, different payload => KeyConflict.
    let mut conflict_req = req.clone();
    conflict_req.text_body = "different payload".to_string();
    let err = writer.admit_desk_input(&conflict_req).await.unwrap_err();
    assert!(matches!(err, StoreError::KeyConflict { .. }));

    // 2. Start turn -> complete turn -> carry updated.
    let started = writer
        .start_desk_turn(&StartDeskTurnRequest {
            thread_id: thread.thread_id.clone(),
            input_id: "inp-001".to_string(),
            lane: "main".to_string(),
            runner_kind: RunnerKind::Agy,
            model: "gemini-4-neon-high".to_string(),
            runner_session_id: "sess-1".to_string(),
            causation_event_id: None,
            root_correlation_id: "corr-1".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    assert_eq!(started.turn.lane_epoch, 1);
    assert_eq!(started.input.state, InputState::Running);
    assert!(started.input.started_at.is_some());

    let done = writer
        .complete_desk_turn(&CompleteDeskTurnRequest {
            turn_id: started.turn.turn_id.clone(),
            input_id: "inp-001".to_string(),
            assistant_text: "Here are the top ready tasks.".to_string(),
            tool_summary: json!([]),
            input_tokens: 120,
            output_tokens: 45,
            runner_session_id: Some("sess-1".to_string()),
            is_parallel: false,
        })
        .await
        .unwrap();
    assert_eq!(done.input.state, InputState::Completed);
    assert_eq!(done.carry.operator_exchanges.len(), 1);

    // 3. Parallel lane fold-back into qm.desk_carry.pending_foldbacks.
    let par_req = AdmitDeskInputRequest {
        input_id: "inp-par-1".to_string(),
        thread_id: thread.thread_id.clone(),
        client_id: "pwa-1".to_string(),
        source: InputSource::Operator,
        mode: InputMode::Parallel,
        text_body: "check ci logs".to_string(),
        reply_to: None,
        attachment_ids: Vec::new(),
        causation_event_id: None,
        root_correlation_id: "corr-2".to_string(),
        causal_depth: 0,
    };
    writer.admit_desk_input(&par_req).await.unwrap();
    let par_start = writer
        .start_desk_turn(&StartDeskTurnRequest {
            thread_id: thread.thread_id.clone(),
            input_id: "inp-par-1".to_string(),
            lane: "parallel-1".to_string(),
            runner_kind: RunnerKind::Agy,
            model: "gemini-4-neon-high".to_string(),
            runner_session_id: "sess-par-1".to_string(),
            causation_event_id: None,
            root_correlation_id: "corr-2".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    let par_done = writer
        .complete_desk_turn(&CompleteDeskTurnRequest {
            turn_id: par_start.turn.turn_id.clone(),
            input_id: "inp-par-1".to_string(),
            assistant_text: "CI is green.".to_string(),
            tool_summary: json!([]),
            input_tokens: 50,
            output_tokens: 10,
            runner_session_id: None,
            is_parallel: true,
        })
        .await
        .unwrap();
    assert_eq!(par_done.carry.pending_foldbacks.len(), 1);
    let drained = writer
        .drain_desk_foldbacks(&thread.thread_id)
        .await
        .unwrap();
    assert_eq!(drained.len(), 1);
    assert_eq!(drained[0].assistant_summary, "CI is green.");
    assert!(writer
        .get_desk_carry(&thread.thread_id)
        .await
        .unwrap()
        .pending_foldbacks
        .is_empty());

    // 4. Crash recovery -> Uncertain -> never re-dispatched -> explicit reconcile (retry_new_id).
    let crash_req = AdmitDeskInputRequest {
        input_id: "inp-crash-1".to_string(),
        thread_id: thread.thread_id.clone(),
        client_id: "pwa-1".to_string(),
        source: InputSource::Operator,
        mode: InputMode::Normal,
        text_body: "deploy preview".to_string(),
        reply_to: None,
        attachment_ids: Vec::new(),
        causation_event_id: None,
        root_correlation_id: "corr-3".to_string(),
        causal_depth: 0,
    };
    writer.admit_desk_input(&crash_req).await.unwrap();
    writer
        .start_desk_turn(&StartDeskTurnRequest {
            thread_id: thread.thread_id.clone(),
            input_id: "inp-crash-1".to_string(),
            lane: "main".to_string(),
            runner_kind: RunnerKind::Agy,
            model: "gemini-4-neon-high".to_string(),
            runner_session_id: "sess-crash".to_string(),
            causation_event_id: None,
            root_correlation_id: "corr-3".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();

    let (uncertain, _) = writer
        .mark_in_flight_inputs_uncertain(&thread.thread_id, "runner exited with SIGKILL")
        .await
        .unwrap();
    assert_eq!(uncertain.len(), 1);
    assert_eq!(uncertain[0].state, InputState::Uncertain);

    // Attempting to start a turn on an uncertain input MUST fail!
    let restart_err = writer
        .start_desk_turn(&StartDeskTurnRequest {
            thread_id: thread.thread_id.clone(),
            input_id: "inp-crash-1".to_string(),
            lane: "main".to_string(),
            runner_kind: RunnerKind::Agy,
            model: "gemini-4-neon-high".to_string(),
            runner_session_id: "sess-2".to_string(),
            causation_event_id: None,
            root_correlation_id: "corr-3".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap_err();
    assert!(matches!(restart_err, StoreError::InvalidTransition(_)));

    // Explicit reconcile with retry_new_id creates a brand-new input_id.
    let rec = writer
        .reconcile_uncertain_input(
            "inp-crash-1",
            ReconcileAction::RetryNewId,
            "verified not delivered",
            Some("inp-crash-2"),
        )
        .await
        .unwrap();
    assert_eq!(rec.reconciled.state, InputState::Reconciled);
    let retry = rec.retry_input.expect("retry input created");
    assert_eq!(retry.input_id, "inp-crash-2");
    assert_eq!(retry.state, InputState::Admitted);
    assert_eq!(retry.text_body, "deploy preview");

    // 5. Read-only snapshot & monotonic stream tail.
    let snap = reader
        .desk_stream_snapshot(&thread.thread_id, 100)
        .await
        .unwrap();
    assert_eq!(snap.stream_id, thread.stream_id);
    assert!(snap.last_seq > 0);
    assert!(snap.events.windows(2).all(|w| w[0].seq < w[1].seq));

    let tail = reader
        .tail_desk_stream_events(&thread.stream_id, ev1.seq, 100)
        .await
        .unwrap();
    assert!(!tail.is_empty());
    assert!(tail.iter().all(|e| e.seq > ev1.seq));
}

#[tokio::test]
async fn desk_supervisor_advisory_lock_enforces_single_supervisor() {
    let Some(pg) = EphemeralPgCluster::start(
        "supervisor-lock",
        "desk_supervisor_advisory_lock_enforces_single_supervisor",
    ) else {
        return;
    };

    let cfg = pg.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .expect("connect unchecked")
        .migrate()
        .await
        .expect("migrate");

    let writer1 = WriteStore::connect(cfg.clone())
        .await
        .expect("connect writer1");
    let writer2 = WriteStore::connect(cfg).await.expect("connect writer2");

    // 1. First acquisition succeeds and uses a key distinct from other global locks.
    let lock1 = writer1
        .try_acquire_desk_supervisor_lock()
        .await
        .expect("try acquire lock1")
        .expect("first supervisor lock acquisition should succeed");
    assert_ne!(
        lock1.lock_id(),
        qm_store::advisory_lock_id("reconcile_engine", "global")
    );
    assert_ne!(
        lock1.lock_id(),
        qm_store::advisory_lock_id("schedule_reconcile", "global")
    );
    assert_ne!(
        lock1.lock_id(),
        qm_store::advisory_lock_id("cleanup_sweep", "global")
    );

    // 2. Second concurrent acquisition from another connection fails while held.
    let second = writer2
        .try_acquire_desk_supervisor_lock()
        .await
        .expect("try acquire concurrent lock2");
    assert!(
        second.is_none(),
        "second supervisor must not acquire lock while first holds it"
    );

    // 3. Explicit release unlocks immediately so another supervisor can acquire.
    lock1.release().await;

    let lock2 = writer2
        .try_acquire_desk_supervisor_lock()
        .await
        .expect("try acquire lock2 after release")
        .expect("acquisition should succeed after first supervisor released");

    // Still blocked while lock2 is held.
    assert!(
        writer1
            .try_acquire_desk_supervisor_lock()
            .await
            .expect("try acquire while lock2 held")
            .is_none(),
        "concurrent acquisition must fail while lock2 is held"
    );

    // 4. Abrupt drop/disconnect closes the dedicated session so Postgres releases the lock.
    drop(lock2);

    let mut lock3 = None;
    for _ in 0..50 {
        if let Some(acquired) = writer1
            .try_acquire_desk_supervisor_lock()
            .await
            .expect("try acquire after drop")
        {
            lock3 = Some(acquired);
            break;
        }
        tokio::time::sleep(std::time::Duration::from_millis(20)).await;
    }
    let lock3 = lock3.expect("supervisor lock must be acquirable after holder disconnects");
    lock3.release().await;
}
