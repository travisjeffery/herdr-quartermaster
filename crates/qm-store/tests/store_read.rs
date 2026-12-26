use std::fs;
use std::path::Path;

use qm_store::{
    clean_posix_path, ConnectConfig, Store, StoreError, TaskListFilter, WriteStore,
    CURRENT_SCHEMA_VERSION, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
};
use serde::Deserialize;
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_READ_TEST_DB: &str = "quartermaster_v1_read_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const READ_TEST_LOCK_KEY: i64 = 0x514d_5631_5245_4144;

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

fn load_store_snapshot() -> StoreSnapshot {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/store_snapshot.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    serde_json::from_str(&raw).unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()))
}

fn scratch_socket_or_skip(test_name: &str) -> Option<(String, String)> {
    let host = match std::env::var("QM_PG_SOCKET") {
        Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
        _ => {
            eprintln!(
                "skipping {test_name}: QM_PG_SOCKET not set (refusing default live socket {DEFAULT_PG_SOCKET})"
            );
            return None;
        }
    };
    assert_ne!(
        clean_posix_path(&host),
        clean_posix_path(DEFAULT_PG_SOCKET),
        "integration tests must never target the live postgres socket {DEFAULT_PG_SOCKET}"
    );
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    Some((host, user))
}

async fn ensure_database(host: &str, user: &str, dbname: &str) -> Result<bool, String> {
    assert_ne!(dbname, DEFAULT_PG_DB);
    assert_ne!(dbname, LEGACY_FIXTURE_DB);
    assert!(
        dbname
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_'),
        "unsafe test database name {dbname:?}"
    );

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(host);
    pg_cfg.dbname("postgres");
    pg_cfg.user(user);
    let (client, conn) = match pg_cfg.connect(NoTls).await {
        Ok(pair) => pair,
        Err(_) => return Ok(false),
    };
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    client
        .execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
        .await
        .map_err(|e| e.to_string())?;

    let exists = client
        .query_opt("SELECT 1 FROM pg_database WHERE datname = $1", &[&dbname])
        .await
        .map_err(|e| e.to_string())?;
    if exists.is_none() {
        client
            .batch_execute(&format!("CREATE DATABASE \"{dbname}\""))
            .await
            .map_err(|e| e.to_string())?;
    }

    let _ = client
        .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
        .await;
    drop(client);
    let _ = driver.await;
    Ok(true)
}

async fn setup_imported_v1_store(
    test_name: &str,
) -> Option<(Store, tokio_postgres::Client, tokio::task::JoinHandle<()>)> {
    let (host, user) = scratch_socket_or_skip(test_name)?;
    if !ensure_database(&host, &user, DEFAULT_READ_TEST_DB)
        .await
        .expect("ensure read test database")
    {
        eprintln!("skipping {test_name}: could not connect to scratch postgres at {host}");
        return None;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_READ_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect test admin");
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&READ_TEST_LOCK_KEY])
        .await
        .expect("acquire read test lock");

    let cfg = ConnectConfig::new(host.clone(), DEFAULT_READ_TEST_DB, user.clone());
    let legacy_cfg = ConnectConfig::new(host, LEGACY_FIXTURE_DB, user);

    // Initialize and import once if the scratch read DB has not yet been seeded.
    let needs_seed = Store::connect(cfg.clone()).await.is_err();
    if needs_seed {
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .expect("drop qm schema");
        let writer = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect unchecked writer");
        writer.migrate().await.expect("migrate v1 schema");
        writer
            .import_from_legacy(&legacy_cfg)
            .await
            .expect("import legacy fixture");
    }

    let store = Store::connect(cfg).await.expect("connect read-only Store");
    Some((store, admin, driver))
}

#[tokio::test]
async fn store_read_over_imported_v1_matches_legacy_snapshot() {
    let Some((store, admin, _driver)) =
        setup_imported_v1_store("store_read_over_imported_v1_matches_legacy_snapshot").await
    else {
        return;
    };

    assert!(
        store.is_read_only().await.expect("check read-only session"),
        "Store pool sessions must enforce default_transaction_read_only=on"
    );

    let snap = load_store_snapshot();

    let schema = store.schema_status().await.expect("schema_status");
    assert_eq!(
        schema.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(schema.max_version, CURRENT_SCHEMA_VERSION);
    assert!(schema.is_supported());

    let counts = store.table_counts().await.expect("table_counts");
    assert_eq!(counts.tasks, snap.counts.tasks);
    assert_eq!(counts.notes, snap.counts.task_notes);
    assert_eq!(counts.review_loops, snap.counts.review_loops);
    assert_eq!(counts.leases, snap.counts.resource_leases);
    assert_eq!(counts.events, 1, "expected single store.imported event");

    let all_tasks = store
        .list_tasks(&TaskListFilter {
            status: None,
            repo: None,
            include_closed: true,
            limit: None,
        })
        .await
        .expect("list all tasks");
    assert_eq!(all_tasks.len() as i64, snap.counts.tasks);

    let non_closed = store
        .list_tasks(&TaskListFilter::default())
        .await
        .expect("list non-closed tasks");
    assert!(non_closed.iter().all(|t| t.status != "closed"));
    assert!(
        non_closed.iter().all(|t| t.status != "paused"),
        "legacy paused tasks must be imported as open + held"
    );

    let closed_tasks = store
        .list_tasks(&TaskListFilter {
            status: Some("closed".to_string()),
            repo: None,
            include_closed: true,
            limit: None,
        })
        .await
        .expect("list closed tasks");
    assert_eq!(closed_tasks.len() as i64, counts.close_verdicts);
    assert_eq!(
        (non_closed.len() + closed_tasks.len()) as i64,
        snap.counts.tasks
    );

    // Every closed task carries a structural close_verdict_id.
    let closed_sample = store
        .task_detail(&closed_tasks[0].id, 5)
        .await
        .expect("closed task detail");
    assert!(closed_sample
        .close_verdict_id
        .as_deref()
        .is_some_and(|v| v.starts_with("vrd-")));

    // First-class repo column filter works directly without repo:* label scans.
    let with_repo = all_tasks
        .iter()
        .find(|t| t.repo.is_some())
        .expect("imported dataset should have tasks with repo");
    let repo_key = with_repo.repo.clone().unwrap();
    let repo_filtered = store
        .list_tasks(&TaskListFilter {
            status: None,
            repo: Some(repo_key.clone()),
            include_closed: true,
            limit: None,
        })
        .await
        .expect("filter by repo");
    assert!(!repo_filtered.is_empty());
    assert!(repo_filtered
        .iter()
        .all(|t| t.repo.as_deref() == Some(repo_key.as_str())));

    // 10 most recent tasks match snapshot IDs and titles (paused mapped to open).
    let recent = store
        .list_recent_tasks(10)
        .await
        .expect("list_recent_tasks");
    assert_eq!(recent.len(), snap.recent_tasks.len());
    for (got, want) in recent.iter().zip(snap.recent_tasks.iter()) {
        assert_eq!(got.id, want.id);
        let expected_status = if want.status == "paused" {
            "open"
        } else {
            want.status.as_str()
        };
        assert_eq!(got.status, expected_status);
        assert_eq!(got.title, want.title);
    }

    // Legacy lease decoded into pure relational qm.leases (pre-B2 legacy holder key decoded).
    let lease = store
        .show_lease("ci:r1a-scratch")
        .await
        .expect("imported ci:r1a-scratch lease");
    assert_eq!(lease.lease_id, "lse-b953cff02aa0");
    assert_eq!(lease.holder_task_id, "backend-pplrz.50.1");
    assert_eq!(lease.fencing, 1);
    assert_eq!(lease.state, "released");
    assert_eq!(lease.ttl_seconds, 300);

    // Events stream records the import cutover event.
    let events = store
        .list_events(0, Some("store"), None, 10)
        .await
        .expect("list_events");
    assert_eq!(events.len(), 1);
    assert_eq!(events[0].kind, "store.imported");

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&READ_TEST_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn store_read_task_detail_catchup_holds_ready_and_schedules() {
    let Some((store, admin, _driver)) =
        setup_imported_v1_store("store_read_task_detail_catchup_holds_ready_and_schedules").await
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
    assert!(
        catchup.held_count >= 3,
        "expected at least the 3 imported paused tasks to be held, got {}",
        catchup.held_count
    );
    assert_eq!(catchup.needs_you_count, catchup.needs_you.len());
    assert_eq!(
        catchup.needs_you_count as i64,
        catchup.status_counts.get("needs_me").copied().unwrap_or(0)
    );
    assert_eq!(catchup.recently_closed.len(), 10);

    // Ready tasks exclude held tasks.
    let ready = store.list_ready_tasks(500).await.expect("list_ready_tasks");
    assert!(ready.iter().all(|t| t.status == "open" && !t.held));

    // Holds include the migrated paused + deferred + explicit holds.
    let holds = store.list_holds().await.expect("list_holds");
    assert!(holds.len() >= 5, "expected >= 5 holds, got {}", holds.len());

    // Inspect a task with notes, verifying newest-first order and zero parent-child deps.
    let target_id = catchup
        .needs_you
        .first()
        .map(|t| t.id.as_str())
        .or_else(|| non_closed.first().map(|t| t.id.as_str()))
        .expect("imported store should contain open tasks");
    let detail = store.task_detail(target_id, 5).await.expect("task_detail");
    assert_eq!(detail.id, target_id);
    assert!(detail.notes.len() <= 5);
    assert!(
        detail
            .dependencies
            .iter()
            .all(|d| d.dep_type != "parent-child"),
        "parent-child dependencies must not exist in v1"
    );
    for pair in detail.notes.windows(2) {
        assert!(pair[0].seq > pair[1].seq);
    }

    let missing = store
        .task_detail("nonexistent-task-id-v1", 5)
        .await
        .expect_err("missing task must return TaskNotFound");
    assert!(matches!(missing, StoreError::TaskNotFound(_)));

    let runs = store.schedule_runs().await.expect("schedule_runs");
    assert_eq!(runs.len(), 5);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&READ_TEST_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn connect_reports_clear_error_when_socket_missing() {
    let cfg = ConnectConfig::new("/nonexistent/qm-pg-socket", DEFAULT_READ_TEST_DB, "tj");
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
    assert_eq!(snap.schema_migrations, (1..=16).collect::<Vec<_>>());
    assert!(snap.counts.tasks > 0);
    assert!(snap.counts.task_notes > 0);
    assert!(snap.counts.execution_plans >= 0);
    assert!(snap.counts.delegations >= 0);
    assert!(snap.counts.review_loops >= 0);
    assert!(snap.counts.resource_leases >= 0);
    assert!(snap.counts.memories >= 0);
    assert_eq!(snap.recent_tasks.len(), 10);
}
