//! Throwaway-Postgres integration tests for Migration `0007_assistant_core`
//! and `qm-store::assistant`.
//!
//! Spins up an isolated ephemeral `initdb` + `pg_ctl` cluster in a temp
//! directory so these tests ALWAYS run during `cargo test --workspace` without
//! ever touching the live `/run/user/1000/qm-pg` cluster.

use std::path::PathBuf;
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

struct EphemeralPgCluster {
    root_dir: PathBuf,
    pgdata: PathBuf,
    socket_dir: PathBuf,
    user: String,
    dbname: String,
}

impl EphemeralPgCluster {
    fn start(tag: &str) -> Self {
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

        let init = Command::new("initdb")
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
            .expect("spawn initdb");
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!(
            "-k {} -h '' -F -c listen_addresses='' -c fsync=off -c synchronous_commit=off",
            socket_dir.display()
        );
        let start = Command::new("pg_ctl")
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
            .expect("spawn pg_ctl start");
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}\nlog: {}",
            String::from_utf8_lossy(&start.stderr),
            std::fs::read_to_string(&log_file).unwrap_or_default()
        );

        let createdb = Command::new("createdb")
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("spawn createdb");
        assert!(
            createdb.status.success(),
            "createdb failed: {}",
            String::from_utf8_lossy(&createdb.stderr)
        );

        Self {
            root_dir,
            pgdata,
            socket_dir,
            user,
            dbname,
        }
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
        let _ = Command::new("pg_ctl")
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
    let cluster = EphemeralPgCluster::start("mig0007");
    let cfg = cluster.connect_config();
    let admin = cluster.admin_client().await;

    // 1. Fresh migrate to v7.
    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = unchecked.migrate().await.unwrap();
    assert_eq!(status.versions, vec![1, 2, 3, 4, 5, 6, 7]);
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);
    assert_eq!(CURRENT_SCHEMA_VERSION, 7);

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

    // Read-only Store::connect refuses v6 when expected is v7.
    let err = Store::connect(cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 6,
            expected: 7,
            ..
        }
    ));

    // Running migrate() upgrades v6 -> v7 cleanly and verifies 0001..=0006 checksums.
    let upgraded = unchecked.migrate().await.unwrap();
    assert_eq!(upgraded.versions, vec![1, 2, 3, 4, 5, 6, 7]);
    assert_eq!(upgraded.max_version, 7);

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
    let cluster = EphemeralPgCluster::start("asst");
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
