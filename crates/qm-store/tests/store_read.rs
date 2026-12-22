use std::fs;
use std::path::Path;

use qm_store::{
    ConnectConfig, Store, StoreError, TaskListFilter, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
    EXPECTED_SCHEMA_VERSION,
};
use serde::Deserialize;
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_SCRATCH_DB: &str = "quartermaster_phase0";
// Shared/exclusive Postgres advisory lock key coordinating Phase 1 snapshot
// read tests with Phase 2 scratch write tests during parallel `cargo test --workspace`.
const PHASE0_TEST_LOCK_KEY: i64 = 0x514d_5048_4153_4532;

#[derive(Deserialize)]
struct StoreSnapshot {
    schema_migrations: Vec<i32>,
    counts: SnapshotCounts,
    recent_tasks: Vec<SnapshotTask>,
}

#[derive(Deserialize)]
struct SnapshotCounts {
    tasks: i64,
    task_notes: i64,
    execution_plans: i64,
    delegations: i64,
    review_loops: i64,
    resource_leases: i64,
    memories: i64,
}

#[derive(Deserialize)]
struct SnapshotTask {
    id: String,
    status: String,
    title: String,
}

fn load_plan_fixtures() -> Vec<serde_json::Value> {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("../qm-compat/tests/fixtures/plans.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    serde_json::from_str(&raw).unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()))
}

fn load_store_snapshot() -> StoreSnapshot {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/store_snapshot.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    serde_json::from_str(&raw).unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()))
}

fn scratch_config() -> ConnectConfig {
    let host = std::env::var("QM_PG_SOCKET")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_SOCKET.to_string());
    let dbname = std::env::var("QM_PG_DB")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_SCRATCH_DB.to_string());
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    ConnectConfig::new(host, dbname, user)
}

struct SharedLockGuard {
    _client: tokio_postgres::Client,
    _conn_task: tokio::task::JoinHandle<()>,
}

async fn acquire_shared_test_lock(cfg: &ConnectConfig) -> SharedLockGuard {
    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&cfg.host);
    pg_cfg.dbname(&cfg.dbname);
    pg_cfg.user(&cfg.user);
    pg_cfg.options("-c default_transaction_read_only=on");
    let (client, connection) = pg_cfg
        .connect(NoTls)
        .await
        .expect("connect for shared advisory lock");
    let conn_task = tokio::spawn(async move {
        let _ = connection.await;
    });
    client
        .execute(
            "SELECT pg_advisory_lock_shared($1)",
            &[&PHASE0_TEST_LOCK_KEY],
        )
        .await
        .expect("acquire shared advisory lock");
    SharedLockGuard {
        _client: client,
        _conn_task: conn_task,
    }
}

async fn connect_scratch_or_skip(test_name: &str) -> Option<(Store, SharedLockGuard)> {
    let cfg = scratch_config();
    match Store::connect(cfg.clone()).await {
        Ok(store) => {
            let guard = acquire_shared_test_lock(&cfg).await;
            Some((store, guard))
        }
        Err(StoreError::CannotConnect { detail, .. }) => {
            eprintln!(
                "skipping {test_name}: could not connect to postgres (host={}, dbname={}): {detail}",
                cfg.host, cfg.dbname
            );
            None
        }
        Err(err) => panic!("{test_name}: unexpected store error: {err}"),
    }
}

#[tokio::test]
async fn store_read_matches_phase0_snapshot_and_digests() {
    let Some((store, _lock)) =
        connect_scratch_or_skip("store_read_matches_phase0_snapshot_and_digests").await
    else {
        return;
    };

    assert!(
        store.is_read_only().await.expect("check read-only session"),
        "store pool sessions must enforce transaction_read_only=on"
    );

    let snap = load_store_snapshot();

    let schema = store.schema_status().await.expect("schema_status");
    assert_eq!(schema.versions, snap.schema_migrations);
    assert_eq!(schema.max_version, EXPECTED_SCHEMA_VERSION);
    assert!(schema.is_supported());

    let counts = store.table_counts().await.expect("table_counts");
    assert_eq!(counts.tasks, snap.counts.tasks);
    assert_eq!(counts.notes, snap.counts.task_notes);
    assert_eq!(counts.plans, snap.counts.execution_plans);
    assert_eq!(counts.delegations, snap.counts.delegations);

    // Task list counts: all tasks == snapshot total, and non-closed + closed == total.
    let all_tasks = store
        .list_tasks(&TaskListFilter {
            status: None,
            include_closed: true,
            limit: None,
        })
        .await
        .expect("list all tasks");
    assert_eq!(all_tasks.len() as i64, snap.counts.tasks);

    let open_tasks = store
        .list_tasks(&TaskListFilter::default())
        .await
        .expect("list non-closed tasks");
    assert!(open_tasks.iter().all(|t| t.status != "closed"));

    let closed_tasks = store
        .list_tasks(&TaskListFilter {
            status: Some("closed".to_string()),
            include_closed: true,
            limit: None,
        })
        .await
        .expect("list closed tasks");
    assert!(closed_tasks.iter().all(|t| t.status == "closed"));
    assert_eq!(
        (open_tasks.len() + closed_tasks.len()) as i64,
        snap.counts.tasks
    );

    // 10 most recent tasks match store_snapshot.json exactly.
    let recent = store
        .list_recent_tasks(10)
        .await
        .expect("list_recent_tasks");
    assert_eq!(recent.len(), snap.recent_tasks.len());
    for (got, want) in recent.iter().zip(snap.recent_tasks.iter()) {
        assert_eq!(got.id, want.id);
        assert_eq!(got.status, want.status);
        assert_eq!(got.title, want.title);
    }

    // Execution plan digest spot-check: all 32 live plans match.
    let fixture_plans = load_plan_fixtures();
    let digest_check = store
        .verify_execution_plan_digests()
        .await
        .expect("verify_execution_plan_digests");
    assert_eq!(digest_check.total, fixture_plans.len());
    assert_eq!(digest_check.total, 32);
    assert_eq!(digest_check.matched, 32);
    assert!(
        digest_check.ok(),
        "digest mismatches: {:?}",
        digest_check.mismatches
    );
}

#[tokio::test]
async fn store_read_task_detail_catchup_and_schedules() {
    let Some((store, _lock)) =
        connect_scratch_or_skip("store_read_task_detail_catchup_and_schedules").await
    else {
        return;
    };

    let catchup = store.catchup().await.expect("catchup");
    let non_closed = store
        .list_tasks(&TaskListFilter::default())
        .await
        .expect("list non-closed tasks");
    assert_eq!(catchup.total_non_closed, non_closed.len() as i64);
    assert_eq!(
        catchup.status_counts.values().sum::<i64>(),
        catchup.total_non_closed
    );
    assert_eq!(catchup.needs_you_count, catchup.needs_you.len());
    let needs_me_from_counts = catchup.status_counts.get("needs_me").copied().unwrap_or(0);
    assert_eq!(catchup.needs_you_count as i64, needs_me_from_counts);
    assert_eq!(catchup.recently_closed.len(), 10);
    assert!(catchup
        .recently_closed
        .iter()
        .all(|t| t.status == "closed" && t.closed_at.is_some()));

    // Inspect detail of a known task with notes, verifying newest-first order and limit.
    let target_id = catchup
        .needs_you
        .first()
        .map(|t| t.id.as_str())
        .or_else(|| non_closed.first().map(|t| t.id.as_str()))
        .expect("clone should contain at least one open task");
    let detail = store.task_detail(target_id, 5).await.expect("task_detail");
    assert_eq!(detail.id, target_id);
    assert!(detail.notes.len() <= 5);
    for pair in detail.notes.windows(2) {
        assert!(
            pair[0].seq > pair[1].seq,
            "notes must be ordered newest first (seq descending)"
        );
    }

    let missing = store
        .task_detail("nonexistent-task-id-phase1b", 5)
        .await
        .expect_err("missing task must return TaskNotFound");
    assert!(matches!(missing, StoreError::TaskNotFound(_)));

    let runs = store.schedule_runs().await.expect("schedule_runs");
    assert!(!runs.is_empty(), "clone should contain schedule_runs rows");
}

#[tokio::test]
async fn connect_reports_clear_error_when_socket_missing() {
    let cfg = ConnectConfig::new("/nonexistent/qm-pg-socket", "quartermaster_phase0", "tj");
    let err = Store::connect(cfg)
        .await
        .err()
        .expect("missing socket must fail");
    let msg = err.to_string();
    assert!(
        msg.contains("cannot connect"),
        "expected plain 'cannot connect' error, got: {msg}"
    );
}

#[test]
fn store_snapshot_fixture_is_well_formed() {
    let snap = load_store_snapshot();

    assert_eq!(
        snap.schema_migrations,
        (1..=EXPECTED_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert!(snap.counts.tasks > 0);
    assert!(snap.counts.task_notes > 0);
    assert!(snap.counts.delegations >= 0);
    assert!(snap.counts.review_loops >= 0);
    assert!(snap.counts.resource_leases >= 0);
    assert!(snap.counts.memories >= 0);

    let fixture_plans = load_plan_fixtures();
    assert_eq!(snap.counts.execution_plans as usize, fixture_plans.len());

    assert_eq!(snap.recent_tasks.len(), 10);
    for task in &snap.recent_tasks {
        assert!(!task.id.is_empty());
        assert!(!task.status.is_empty());
        assert!(!task.title.is_empty());
    }
}
