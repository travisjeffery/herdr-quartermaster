use std::fs;
use std::path::Path;

use serde::Deserialize;

const EXPECTED_SCHEMA_VERSION: i32 = 16;
const DEFAULT_SCRATCH_DB: &str = "quartermaster_phase0";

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

#[tokio::test]
async fn store_read_schema_and_execution_plans() {
    let host =
        std::env::var("QM_PG_SOCKET").unwrap_or_else(|_| qm_store::DEFAULT_PG_SOCKET.to_string());
    let dbname = std::env::var("QM_PG_DB").unwrap_or_else(|_| DEFAULT_SCRATCH_DB.to_string());

    let client = match qm_store::connect(&host, qm_store::DEFAULT_PG_USER, &dbname).await {
        Ok(client) => client,
        Err(err) => {
            eprintln!(
                "skipping store_read: could not connect to postgres (host={host}, dbname={dbname}): {err}"
            );
            return;
        }
    };

    let row = client
        .query_one(
            "SELECT COALESCE(MAX(version), 0) FROM qm_core.schema_migrations",
            &[],
        )
        .await
        .expect("query qm_core.schema_migrations max(version)");
    let max_version: i32 = row.get(0);
    assert_eq!(
        max_version, EXPECTED_SCHEMA_VERSION,
        "unexpected qm_core.schema_migrations max(version)"
    );

    let fixture_plans = load_plan_fixtures();
    assert!(
        !fixture_plans.is_empty(),
        "plans.json fixture must not be empty"
    );

    let row = client
        .query_one("SELECT COUNT(*) FROM qm_core.execution_plans", &[])
        .await
        .expect("query qm_core.execution_plans count");
    let db_plan_count: i64 = row.get(0);
    assert_eq!(
        db_plan_count as usize,
        fixture_plans.len(),
        "qm_core.execution_plans count does not match plans.json fixture"
    );
}

#[test]
fn store_snapshot_fixture_is_well_formed() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/store_snapshot.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    let snap: StoreSnapshot = serde_json::from_str(&raw)
        .unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()));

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
