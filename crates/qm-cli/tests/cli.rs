use std::collections::BTreeMap;
use std::fs;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

use qm_store::{clean_posix_path, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER};
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::UnixListener;
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_CLI_TEST_DB: &str = "quartermaster_v1_cli_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const CLI_TEST_LOCK_KEY: i64 = 0x514d_5631_434c_4954;

fn bin_path() -> &'static str {
    env!("CARGO_BIN_EXE_quartermaster-rs")
}

fn make_temp_dir(tag: &str) -> std::path::PathBuf {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!("qm-cli-{tag}-{}-{nanos}", std::process::id()));
    fs::create_dir_all(&dir).unwrap();
    dir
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
        "CLI integration tests must never target the live postgres socket {DEFAULT_PG_SOCKET}"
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

#[test]
fn missing_db_exits_nonzero_with_plain_error() {
    for args in [
        &["tasks"][..],
        &["doctor"][..],
        &["catchup"][..],
        &["events"][..],
    ] {
        let out = Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", "tj")
            .output()
            .expect("spawn quartermaster-rs");

        assert!(
            !out.status.success(),
            "expected non-zero exit for {args:?}, got success"
        );
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(
            stderr.contains("cannot connect"),
            "expected 'cannot connect' for {args:?}, got stderr: {stderr}"
        );
        assert!(
            !stderr.contains("panicked"),
            "CLI must not panic on missing DB, got stderr: {stderr}"
        );
    }
}

#[test]
fn invalid_closed_and_paused_statuses_rejected_without_connecting() {
    let bad = Command::new(bin_path())
        .args(["tasks", "--status", "not_a_real_status"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .output()
        .expect("spawn quartermaster-rs");
    assert!(!bad.status.success());
    assert!(String::from_utf8_lossy(&bad.stderr).contains("invalid task status"));

    let closed = Command::new(bin_path())
        .args(["status", "t-123456", "closed"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
        .output()
        .expect("spawn quartermaster-rs");
    assert!(!closed.status.success());
    let closed_err = String::from_utf8_lossy(&closed.stderr);
    assert!(
        closed_err.contains("close verdict") && closed_err.contains("close"),
        "expected close verdict message, got: {closed_err}"
    );

    let paused = Command::new(bin_path())
        .args(["status", "t-123456", "paused"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
        .output()
        .expect("spawn quartermaster-rs");
    assert!(!paused.status.success());
    let paused_err = String::from_utf8_lossy(&paused.stderr);
    assert!(
        paused_err.contains("hold set"),
        "expected hold set hint for paused, got: {paused_err}"
    );
}

#[test]
fn write_commands_attempt_live_db_without_guard_refusal() {
    for args in [
        &["init"][..],
        &["import", "--from-db", "quartermaster_phase0"][..],
        &["create", "Should not write"][..],
        &["note", "t-123456", "hello"][..],
        &["status", "t-123456", "blocked"][..],
        &["claim", "t-123456", "--actor", "tester"][..],
        &["unclaim", "t-123456"][..],
        &["label", "add", "t-123456", "next"][..],
        &["dep", "add", "t-123456", "t-654321"][..],
        &["hold", "set", "t-123456", "--reason", "wait"][..],
        &["lease", "acquire", "iac:x", "--task", "t-123456"][..],
        &["close", "t-123456", "--by-operator", "--reason", "test"][..],
        &["close", "t-123456", "--eval", "/nonexistent/eval.json"][..],
        &["close", "t-123456", "--attest", "/nonexistent/attest.json"][..],
        &["close", "t-123456", "--weak", "too vague"][..],
        &["dispatch", "t-123456"][..],
        &["dispatch", "t-123456", "--attach", "w1:p1"][..],
        &["cleanup", "t-123456"][..],
        &["cleanup", "--sweep"][..],
        &["review", "start", "t-123456", "--no-dispatch"][..],
        &[
            "review",
            "ask",
            "t-123456",
            "why?",
            "--flagging",
            "bug",
            "--no-doorbell",
        ][..],
        &[
            "review",
            "verdict",
            "t-123456",
            "--eval",
            "/nonexistent/eval.json",
            "--no-doorbell",
        ][..],
        &["msg", "send", "t-123456", "hi", "--no-doorbell"][..],
        &[
            "msg",
            "ask",
            "t-123456",
            "q?",
            "--default",
            "assume X",
            "--no-doorbell",
        ][..],
        &["msg", "answer", "msg-0123456789ab", "ans", "--no-doorbell"][..],
        &["msg", "ack", "msg-0123456789ab"][..],
        &["msg", "broadcast", "t-123456", "correction"][..],
        &["msg", "withdraw", "msg-0123456789ab"][..],
        &[
            "msg",
            "claim",
            "src/lib.rs",
            "--why",
            "edit",
            "--task",
            "t-123456",
        ][..],
        &["msg", "release-claim", "src/lib.rs", "--task", "t-123456"][..],
        &[
            "msg",
            "handoff",
            "t-123456",
            "wip",
            "--proven",
            "unit",
            "--unproven",
            "e2e",
            "--stopped",
            "lib.rs:10",
            "--no-doorbell",
        ][..],
        &["msg", "pickup", "msg-0123456789ab", "--task", "t-123456"][..],
        &["msg", "settle"][..],
    ] {
        let out = Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
            .env("QM_PG_DB", DEFAULT_PG_DB)
            .output()
            .expect("spawn quartermaster-rs");

        assert!(
            !out.status.success(),
            "expected failure against an unreachable socket for {args:?}, got success"
        );
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(
            !stderr.contains("QM_ALLOW_LIVE_WRITES"),
            "live-write guard must be retired, got stderr for {args:?}: {stderr}"
        );
    }
}

#[tokio::test]
async fn cli_end_to_end_init_import_reads_and_write_lifecycle() {
    let Some((host, user)) =
        scratch_socket_or_skip("cli_end_to_end_init_import_reads_and_write_lifecycle")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!("skipping cli_end_to_end_init_import_reads_and_write_lifecycle: cannot connect to {host}");
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let snap_path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../qm-store/tests/fixtures/store_snapshot.json");
    let snap: Value =
        serde_json::from_str(&fs::read_to_string(&snap_path).expect("read store_snapshot.json"))
            .expect("parse store_snapshot.json");

    let tmp = make_temp_dir("e2e");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        r#"
repo = "/tmp/my-app"

[repos]
my-app = "/tmp/my-app"
infra = "/tmp/infra"

[profiles]
default = "Be careful."

[profiles.own]
repos = ["my-app"]
text = "Personal repo."

[store]
backend = "postgres"
socket_dir = "/data/tmp/qm-pg-phase0/sock"
port = 5432
"#,
    )
    .unwrap();

    let sched_dir = tmp.join("schedules");
    fs::create_dir_all(&sched_dir).unwrap();
    fs::write(
        sched_dir.join("daily-distill.md"),
        "Automation: Daily distillation\n",
    )
    .unwrap();
    fs::write(sched_dir.join("custom-only.md"), "Custom schedule\n").unwrap();

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_SCHEDULES_DIR", &sched_dir)
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        // 1. init --json initializes qm v1 and announces target socket+db on stderr.
        let init_out = run_cli(&["init", "--json"]);
        if !init_out.status.success() {
            return Err(format!(
                "init failed: {}",
                String::from_utf8_lossy(&init_out.stderr)
            ));
        }
        let init_stderr = String::from_utf8_lossy(&init_out.stderr);
        if !init_stderr.contains(&host) || !init_stderr.contains(DEFAULT_CLI_TEST_DB) {
            return Err(format!("init did not print target notice: {init_stderr}"));
        }
        let init_json: Value =
            serde_json::from_slice(&init_out.stdout).map_err(|e| e.to_string())?;
        if init_json["max_version"] != qm_store::CURRENT_SCHEMA_VERSION {
            return Err(format!("unexpected init json: {init_json}"));
        }

        // 2. import --from-db quartermaster_phase0 --json
        let imp_out = run_cli(&["import", "--from-db", LEGACY_FIXTURE_DB, "--json"]);
        if !imp_out.status.success() {
            return Err(format!(
                "import failed: {}",
                String::from_utf8_lossy(&imp_out.stderr)
            ));
        }
        let imp_json: Value = serde_json::from_slice(&imp_out.stdout).map_err(|e| e.to_string())?;
        if imp_json["tasks"] != snap["counts"]["tasks"]
            || imp_json["notes"] != snap["counts"]["task_notes"]
        {
            return Err(format!("unexpected import report: {imp_json}"));
        }

        // 3. doctor --json verifies read-only, schema v1, exact counts, config.
        let doc_out = run_cli(&["doctor", "--json"]);
        if !doc_out.status.success() {
            return Err(format!(
                "doctor failed: {}",
                String::from_utf8_lossy(&doc_out.stderr)
            ));
        }
        let doc: Value = serde_json::from_slice(&doc_out.stdout).map_err(|e| e.to_string())?;
        if doc["ok"] != true
            || doc["connection"]["read_only"] != true
            || doc["schema"]["max_version"] != qm_store::CURRENT_SCHEMA_VERSION
            || doc["counts"]["tasks"] != snap["counts"]["tasks"]
            || doc["counts"]["notes"] != snap["counts"]["task_notes"]
        {
            return Err(format!("unexpected doctor json: {doc}"));
        }

        // 4. catchup + schedules + tasks reads
        let catchup_out = run_cli(&["catchup", "--json"]);
        if !catchup_out.status.success() {
            return Err("catchup failed".to_string());
        }
        let catchup: Value =
            serde_json::from_slice(&catchup_out.stdout).map_err(|e| e.to_string())?;
        if catchup["held_count"].as_i64().unwrap_or(0) < 3 {
            return Err(format!("expected held_count >= 3: {catchup}"));
        }
        let sched_out = run_cli(&["schedules", "--json"]);
        if !sched_out.status.success() {
            return Err("schedules failed".to_string());
        }
        let schedules: Vec<Value> =
            serde_json::from_slice(&sched_out.stdout).map_err(|e| e.to_string())?;
        if !schedules
            .iter()
            .any(|s| s["name"] == "daily-distill" && s["configured"] == true)
        {
            return Err(format!("daily-distill missing in {schedules:?}"));
        }

        // 5. create parent with flat t-<6> ID and first-class repo, then child inheriting repo
        let create_out = run_cli(&[
            "create",
            "CLI v1 parent",
            "--repo",
            "infra",
            "-p",
            "P1",
            "-t",
            "feature",
            "-d",
            "- bullet description",
            "--acceptance",
            "- works end to end",
            "-l",
            "next,smoke",
            "--actor",
            "tj",
            "--json",
        ]);
        if !create_out.status.success() {
            return Err(format!(
                "create failed: {}",
                String::from_utf8_lossy(&create_out.stderr)
            ));
        }
        let parent: Value =
            serde_json::from_slice(&create_out.stdout).map_err(|e| e.to_string())?;
        let parent_id = parent["id"]
            .as_str()
            .ok_or("missing parent id")?
            .to_string();
        if !parent_id.starts_with("t-") || parent_id.len() != 8 {
            return Err(format!("expected flat t-<6> id, got {parent_id}"));
        }
        if parent["repo"] != "infra"
            || parent["description"] != "- bullet description"
            || parent["acceptance_criteria"] != "- works end to end"
        {
            return Err(format!("unexpected parent json: {parent}"));
        }

        let child_out = run_cli(&["create", "CLI v1 child", "--parent", &parent_id, "--json"]);
        if !child_out.status.success() {
            return Err(format!(
                "create child failed: {}",
                String::from_utf8_lossy(&child_out.stderr)
            ));
        }
        let child: Value = serde_json::from_slice(&child_out.stdout).map_err(|e| e.to_string())?;
        let child_id = child["id"].as_str().ok_or("missing child id")?.to_string();
        if !child_id.starts_with("t-")
            || child["parent_id"] != parent_id
            || child["repo"] != "infra"
            || !child["dependencies"].as_array().unwrap().is_empty()
        {
            return Err(format!("unexpected child json: {child}"));
        }

        // Filter tasks by --repo infra finds our new tasks.
        let infra_tasks_out = run_cli(&["tasks", "--repo", "infra", "--json"]);
        let infra_tasks: Vec<Value> =
            serde_json::from_slice(&infra_tasks_out.stdout).map_err(|e| e.to_string())?;
        if !infra_tasks.iter().any(|t| t["id"] == parent_id) {
            return Err(format!("--repo infra missing {parent_id}"));
        }

        // 6. Notes (newest-first)
        let n1 = run_cli(&[
            "note", &parent_id, "first", "note", "--actor", "cli-a", "--json",
        ]);
        let n2 = run_cli(&["note", &parent_id, "second note", "--actor", "cli-b"]);
        if !n1.status.success() || !n2.status.success() {
            return Err("note command failed".to_string());
        }
        let show_out = run_cli(&["task", &parent_id, "--json"]);
        let shown: Value = serde_json::from_slice(&show_out.stdout).map_err(|e| e.to_string())?;
        let notes = shown["notes"].as_array().ok_or("missing notes")?;
        if notes.len() != 2 || notes[0]["seq"] != 2 || notes[0]["body"] != "second note" {
            return Err(format!("unexpected notes: {notes:?}"));
        }

        // 7. Fenced claim + TTL + double-claim refusal + fencing-guarded unclaim
        let cl1 = run_cli(&[
            "claim", &parent_id, "--actor", "worker-1", "--ttl", "30m", "--json",
        ]);
        if !cl1.status.success() {
            return Err(format!(
                "claim failed: {}",
                String::from_utf8_lossy(&cl1.stderr)
            ));
        }
        let cl1_json: Value = serde_json::from_slice(&cl1.stdout).map_err(|e| e.to_string())?;
        if cl1_json["status"] != "in_progress"
            || cl1_json["claimed_by"] != "worker-1"
            || cl1_json["fencing"] != 1
            || cl1_json["expires_at"].is_null()
        {
            return Err(format!("unexpected claim json: {cl1_json}"));
        }

        let cl2 = run_cli(&["claim", &parent_id, "--actor", "worker-2"]);
        if cl2.status.success() {
            return Err("double claim unexpectedly succeeded".to_string());
        }

        let bad_uncl = run_cli(&["unclaim", &parent_id, "--fencing", "99"]);
        if bad_uncl.status.success() {
            return Err("wrong fencing unclaim unexpectedly succeeded".to_string());
        }

        let uncl = run_cli(&["unclaim", &parent_id, "--fencing", "1", "--json"]);
        if !uncl.status.success() {
            return Err(format!(
                "unclaim failed: {}",
                String::from_utf8_lossy(&uncl.stderr)
            ));
        }
        let uncl_json: Value = serde_json::from_slice(&uncl.stdout).map_err(|e| e.to_string())?;
        if uncl_json["status"] != "open" || uncl_json["fencing"] != 1 {
            return Err(format!("unexpected unclaim json: {uncl_json}"));
        }

        // 8. Labels + Deps (rejecting parent-child)
        let lbl_add = run_cli(&["label", "add", &parent_id, "urgent", "--json"]);
        let lbl_rm = run_cli(&["label", "rm", &parent_id, "urgent", "--json"]);
        if !lbl_add.status.success() || !lbl_rm.status.success() {
            return Err("label commands failed".to_string());
        }
        let bad_dep = run_cli(&["dep", "add", &child_id, &parent_id, "-t", "parent-child"]);
        if bad_dep.status.success() {
            return Err("parent-child dep unexpectedly succeeded".to_string());
        }
        let dep_add = run_cli(&[
            "dep", "add", &child_id, &parent_id, "-t", "blocks", "--json",
        ]);
        let dep_rm = run_cli(&["dep", "rm", &child_id, &parent_id, "-t", "blocks", "--json"]);
        if !dep_add.status.success() || !dep_rm.status.success() {
            return Err("dep commands failed".to_string());
        }

        // 9. Unified Hold with --until duration
        let hold_set = run_cli(&[
            "hold",
            "set",
            &parent_id,
            "--reason",
            "freeze window",
            "--until",
            "2h",
            "--actor",
            "tj",
            "--json",
        ]);
        if !hold_set.status.success() {
            return Err(format!(
                "hold set failed: {}",
                String::from_utf8_lossy(&hold_set.stderr)
            ));
        }
        let hold_val: Value =
            serde_json::from_slice(&hold_set.stdout).map_err(|e| e.to_string())?;
        if hold_val["task_id"] != parent_id || hold_val["until"].is_null() {
            return Err(format!("unexpected hold set json: {hold_val}"));
        }
        let hold_clear = run_cli(&["hold", "clear", &parent_id, "--json"]);
        let clear_val: Value =
            serde_json::from_slice(&hold_clear.stdout).map_err(|e| e.to_string())?;
        if clear_val["cleared"] != true {
            return Err(format!("unexpected hold clear json: {clear_val}"));
        }

        // 10. Relational Leases + versioned idempotency key
        let res_name = "iac:cli-v1-stack";
        let acq1 = run_cli(&[
            "lease",
            "acquire",
            res_name,
            "--task",
            &parent_id,
            "--ttl",
            "15m",
            "--purpose",
            "apply stage 1",
            "--key",
            "cli-key-1",
            "--json",
        ]);
        if !acq1.status.success() {
            return Err(format!(
                "lease acquire failed: {}",
                String::from_utf8_lossy(&acq1.stderr)
            ));
        }
        let acq1_json: Value = serde_json::from_slice(&acq1.stdout).map_err(|e| e.to_string())?;
        let lease_id = acq1_json["lease_id"]
            .as_str()
            .ok_or("missing lease_id")?
            .to_string();
        if acq1_json["outcome"] != "acquired" || acq1_json["fencing"] != 1 {
            return Err(format!("unexpected lease acquire json: {acq1_json}"));
        }

        // Idempotent replay -> deduped = true
        let acq_dup = run_cli(&[
            "lease",
            "acquire",
            res_name,
            "--task",
            &parent_id,
            "--ttl",
            "15m",
            "--purpose",
            "apply stage 1",
            "--key",
            "cli-key-1",
            "--json",
        ]);
        let acq_dup_json: Value =
            serde_json::from_slice(&acq_dup.stdout).map_err(|e| e.to_string())?;
        if acq_dup_json["deduped"] != true || acq_dup_json["lease_id"] != lease_id {
            return Err(format!("expected deduped replay: {acq_dup_json}"));
        }

        let renew = run_cli(&[
            "lease", "renew", &lease_id, "--task", &parent_id, "--ttl", "30m", "--json",
        ]);
        if !renew.status.success() {
            return Err("lease renew failed".to_string());
        }
        let rel = run_cli(&[
            "lease", "release", &lease_id, "--task", &parent_id, "--json",
        ]);
        if !rel.status.success() {
            return Err("lease release failed".to_string());
        }
        let acq2 = run_cli(&["lease", "acquire", res_name, "--task", &child_id, "--json"]);
        let acq2_json: Value = serde_json::from_slice(&acq2.stdout).map_err(|e| e.to_string())?;
        if acq2_json["fencing"] != 2 {
            return Err(format!("expected fencing 2: {acq2_json}"));
        }

        // 11. Inspect canonical qm.events for parent_id via CLI `events`.
        let evs_out = run_cli(&[
            "events",
            "--entity-type",
            "task",
            "--entity-id",
            &parent_id,
            "--json",
        ]);
        if !evs_out.status.success() {
            return Err("events command failed".to_string());
        }
        let evs: Vec<Value> = serde_json::from_slice(&evs_out.stdout).map_err(|e| e.to_string())?;
        let kinds: Vec<&str> = evs.iter().filter_map(|e| e["kind"].as_str()).collect();
        for want in [
            "task.created",
            "task.note_added",
            "task.claimed",
            "task.unclaimed",
            "task.label_added",
            "task.label_removed",
            "task.held",
            "task.hold_cleared",
        ] {
            if !kinds.contains(&want) {
                return Err(format!("missing {want} in CLI events: {kinds:?}"));
            }
        }

        // 12. Phase 3 CLI close flows: verified, failed, weak, unverifiable -> attested (with
        //     QUARTERMASTER_TASK refusal and stdin `-`), operator close, verdicts, and catchup.
        let eval_fail_path = tmp.join("eval-fail.json");
        fs::write(
            &eval_fail_path,
            r#"{"criteria":[{"criterion":"works end to end","status":"failed","evidence":"returned 500","source":"curl"}]}"#,
        )
        .unwrap();
        let fail_close = run_cli(&[
            "close",
            &parent_id,
            "--eval",
            eval_fail_path.to_str().unwrap(),
            "--actor",
            "verifier",
            "--json",
        ]);
        if fail_close.status.success() {
            return Err("failed evaluation close unexpectedly exited 0".to_string());
        }
        let fail_json: Value =
            serde_json::from_slice(&fail_close.stdout).map_err(|e| e.to_string())?;
        if fail_json["closed"] != false || fail_json["outcome"] != "failed" {
            return Err(format!("unexpected failed close json: {fail_json}"));
        }

        // Verified close on parent_id succeeds.
        let eval_pass_path = tmp.join("eval-pass.json");
        fs::write(
            &eval_pass_path,
            r#"{"criteria":[{"criterion":"works end to end","status":"passed","evidence":"returned 200","source":"curl"}]}"#,
        )
        .unwrap();
        let pass_close = run_cli(&[
            "close",
            &parent_id,
            "--eval",
            eval_pass_path.to_str().unwrap(),
            "--actor",
            "verifier",
            "--reason",
            "verified end to end",
            "--json",
        ]);
        if !pass_close.status.success() {
            return Err(format!(
                "verified close failed: {}",
                String::from_utf8_lossy(&pass_close.stderr)
            ));
        }
        let pass_json: Value =
            serde_json::from_slice(&pass_close.stdout).map_err(|e| e.to_string())?;
        if pass_json["closed"] != true
            || pass_json["outcome"] != "verified"
            || pass_json["verdict"]["kind"] != "verified"
        {
            return Err(format!("unexpected verified close json: {pass_json}"));
        }

        // Weak -> unverifiable -> attested close (via stdin `-`) + worker fence check.
        let att_task_out = run_cli(&[
            "create",
            "Attested CLI task",
            "--acceptance",
            "- Code compiles\n- Live pod ready",
            "--json",
        ]);
        let att_task: Value =
            serde_json::from_slice(&att_task_out.stdout).map_err(|e| e.to_string())?;
        let att_id = att_task["id"].as_str().ok_or("missing att_id")?.to_string();

        let weak_out = run_cli(&[
            "close",
            &att_id,
            "--weak",
            "example weak note",
            "--suggest",
            "check readiness probe",
            "--json",
        ]);
        if weak_out.status.success() {
            return Err("weak close unexpectedly exited 0".to_string());
        }
        let weak_json: Value =
            serde_json::from_slice(&weak_out.stdout).map_err(|e| e.to_string())?;
        if weak_json["outcome"] != "weak" {
            return Err(format!("unexpected weak json: {weak_json}"));
        }

        let eval_unv_path = tmp.join("eval-unv.json");
        fs::write(
            &eval_unv_path,
            r#"{"criteria":[{"criterion":"Code compiles","status":"passed","evidence":"compiled","source":"cargo check"},{"criterion":"Live pod ready","status":"blocked","blocked_by":"no kube access"}]}"#,
        )
        .unwrap();
        let unv_out = run_cli(&[
            "close",
            &att_id,
            "--eval",
            eval_unv_path.to_str().unwrap(),
            "--actor",
            "verifier",
            "--json",
        ]);
        if unv_out.status.success() {
            return Err("unverifiable close unexpectedly exited 0".to_string());
        }
        let unv_json: Value = serde_json::from_slice(&unv_out.stdout).map_err(|e| e.to_string())?;
        if unv_json["outcome"] != "unverifiable" || unv_json["pending_attestation"].is_null() {
            return Err(format!("unexpected unverifiable json: {unv_json}"));
        }

        // Worker-context refusal via QUARTERMASTER_TASK env var.
        let attest_payload = r#"{"criteria":[{"criterion":"Live pod ready","evidence":"1/1 Running","source":"kubectl get pods"}]}"#;
        let mut worker_child = Command::new(bin_path())
            .args([
                "close",
                &att_id,
                "--attest",
                "-",
                "--actor",
                "coordinator",
                "--json",
            ])
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QUARTERMASTER_TASK", &att_id)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .expect("spawn worker attest");
        worker_child
            .stdin
            .as_mut()
            .unwrap()
            .write_all(attest_payload.as_bytes())
            .unwrap();
        let worker_out = worker_child.wait_with_output().unwrap();
        if worker_out.status.success() {
            return Err("worker-context attestation unexpectedly succeeded".to_string());
        }
        let worker_err = String::from_utf8_lossy(&worker_out.stderr);
        if !worker_err.contains("QUARTERMASTER_TASK") {
            return Err(format!("expected worker fence error, got: {worker_err}"));
        }

        // Coordinator attestation via stdin `-` succeeds when QUARTERMASTER_TASK is unset.
        let mut att_child = Command::new(bin_path())
            .args([
                "close",
                &att_id,
                "--attest",
                "-",
                "--actor",
                "coordinator",
                "--reason",
                "observed live pod",
                "--json",
            ])
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env_remove("QUARTERMASTER_TASK")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .expect("spawn coordinator attest");
        att_child
            .stdin
            .as_mut()
            .unwrap()
            .write_all(attest_payload.as_bytes())
            .unwrap();
        let att_out = att_child.wait_with_output().unwrap();
        if !att_out.status.success() {
            return Err(format!(
                "attested close failed: {}",
                String::from_utf8_lossy(&att_out.stderr)
            ));
        }
        let att_json: Value = serde_json::from_slice(&att_out.stdout).map_err(|e| e.to_string())?;
        if att_json["closed"] != true
            || att_json["outcome"] != "attested"
            || att_json["verdict"]["kind"] != "attested"
        {
            return Err(format!("unexpected attested close json: {att_json}"));
        }

        // Operator close on child_id works without evaluation.
        let op_out = run_cli(&[
            "close",
            &child_id,
            "--by-operator",
            "--actor",
            "tj",
            "--reason",
            "superseded by parent",
            "--json",
        ]);
        if !op_out.status.success() {
            return Err(format!(
                "operator close failed: {}",
                String::from_utf8_lossy(&op_out.stderr)
            ));
        }
        let op_json: Value = serde_json::from_slice(&op_out.stdout).map_err(|e| e.to_string())?;
        if op_json["closed"] != true || op_json["verdict"]["kind"] != "operator" {
            return Err(format!("unexpected operator close json: {op_json}"));
        }

        // Already-closed task refused.
        let dup_close = run_cli(&[
            "close",
            &child_id,
            "--by-operator",
            "--actor",
            "tj",
            "--reason",
            "again",
        ]);
        if dup_close.status.success() {
            return Err("closing an already-closed task unexpectedly succeeded".to_string());
        }

        // `verdicts` command reads verdicts + evaluation history (JSON + human text).
        let vrd_out = run_cli(&["verdicts", &att_id, "--json"]);
        if !vrd_out.status.success() {
            return Err(format!(
                "verdicts command failed: {}",
                String::from_utf8_lossy(&vrd_out.stderr)
            ));
        }
        let vrd_json: Value = serde_json::from_slice(&vrd_out.stdout).map_err(|e| e.to_string())?;
        if vrd_json["close_verdict"]["kind"] != "attested"
            || vrd_json["evaluation_history"].as_array().unwrap().len() != 2
        {
            return Err(format!("unexpected verdicts json: {vrd_json}"));
        }
        let vrd_text_out = run_cli(&["verdicts", &att_id]);
        if !vrd_text_out.status.success() {
            return Err("verdicts text command failed".to_string());
        }
        let vrd_text = String::from_utf8_lossy(&vrd_text_out.stdout);
        if !vrd_text.contains("closed on attestation") || !vrd_text.contains("Live pod ready") {
            return Err(format!("unexpected verdicts text:\n{vrd_text}"));
        }

        // `task` show includes close verdict details.
        let att_show = run_cli(&["task", &att_id]);
        if !att_show.status.success() {
            return Err("task show failed for attested task".to_string());
        }
        let att_show_text = String::from_utf8_lossy(&att_show.stdout);
        if !att_show_text.contains("closed on attestation") {
            return Err(format!(
                "task show did not display close verdict kind:\n{att_show_text}"
            ));
        }

        // `catchup` visibly distinguishes attested closes as "closed on attestation".
        let catchup_text_out = run_cli(&["catchup"]);
        if !catchup_text_out.status.success() {
            return Err("catchup text failed".to_string());
        }
        let catchup_text = String::from_utf8_lossy(&catchup_text_out.stdout);
        if !catchup_text.contains("[closed on attestation]")
            || !catchup_text.contains(&att_id)
            || !catchup_text.contains("[verified]")
            || !catchup_text.contains("[operator]")
        {
            return Err(format!(
                "catchup output did not distinguish close kinds:\n{catchup_text}"
            ));
        }

        Ok(())
    })();

    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("cli_end_to_end_init_import_reads_and_write_lifecycle failed: {msg}");
    }
}

fn init_scratch_git_repo(dir: &Path) {
    let run = |args: &[&str]| {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git {args:?} failed: {}",
            String::from_utf8_lossy(&out.stderr)
        );
    };
    fs::create_dir_all(dir).unwrap();
    run(&["init", "-b", "main"]);
    run(&["config", "user.email", "test@example.com"]);
    run(&["config", "user.name", "Test User"]);
    fs::write(dir.join("README.md"), "phase4 scratch repo\n").unwrap();
    run(&["add", "README.md"]);
    run(&["commit", "-m", "initial"]);
}

#[derive(Default)]
struct CliFakeHerdrState {
    next_ws: usize,
    agents: BTreeMap<String, Value>,
    workspaces: Vec<Value>,
    requests: Vec<(String, Value)>,
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn prime_verify_dispatch_and_focus_end_to_end() {
    let Some((host, user)) = scratch_socket_or_skip("prime_verify_dispatch_and_focus_end_to_end")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!("skipping prime_verify_dispatch_and_focus_end_to_end: cannot connect to {host}");
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("phase4");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo_dir);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"
base_branch = "main"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"

[agents.claude]
args = ["--model", "claude-default"]
env = ["AGENT_TAG=claude"]

[agents.codex]
args = ["--model", "codex-default"]
"#,
            repo = repo_dir.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    // Start an in-process fake Herdr Unix socket server.
    let sock_path = tmp.join("fake-herdr.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state = Arc::new(Mutex::new(CliFakeHerdrState::default()));
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                let mut line = String::new();
                if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let result = {
                    let mut guard = st.lock().unwrap();
                    guard.requests.push((method.clone(), params.clone()));
                    match method.as_str() {
                        "agent.list" => json!({
                            "type": "agent_list",
                            "agents": guard.agents.values().cloned().collect::<Vec<_>>(),
                        }),
                        "workspace.list" => json!({
                            "type": "workspace_list",
                            "workspaces": guard.workspaces,
                        }),
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("{ws_id}:t1");
                            let pane_id = format!("{ws_id}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_info = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": {
                                    "repo_key": "sample-repo",
                                    "repo_name": "sample-repo",
                                    "repo_root": cwd,
                                    "checkout_path": cwd,
                                    "is_linked_worktree": true
                                }
                            });
                            guard.workspaces.push(ws_info.clone());
                            json!({
                                "type": "workspace_created",
                                "workspace": ws_info,
                                "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                            })
                        }
                        "tab.create" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws_id}:t2");
                            let pane_id = format!("{ws_id}:p2");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            json!({
                                "type": "tab_created",
                                "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": "tab" },
                                "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                            })
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let cwd = guard
                                .workspaces
                                .iter()
                                .find(|w| w["workspace_id"] == ws_id)
                                .and_then(|w| w["worktree"]["checkout_path"].as_str())
                                .unwrap_or("")
                                .to_string();
                            let agent = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "idle",
                                "pane_id": pane_id,
                                "tab_id": format!("{ws_id}:t1"),
                                "workspace_id": ws_id,
                                "cwd": cwd
                            });
                            guard.agents.insert(name, agent.clone());
                            json!({
                                "type": "agent_started",
                                "agent": agent,
                                "argv": params["args"]
                            })
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent = guard.agents.get(target).cloned().unwrap_or_else(
                                || json!({ "name": target, "agent_status": "working" }),
                            );
                            json!({ "type": "agent_prompted", "agent": agent })
                        }
                        "tab.rename" | "agent.focus" | "pane.focus" | "workspace.focus" => {
                            json!({})
                        }
                        _ => json!({}),
                    }
                };
                let mut out = serde_json::to_vec(&json!({ "id": id, "result": result })).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str], worker_task: Option<&str>| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_SESSION");
        if let Some(wt) = worker_task {
            cmd.env("QUARTERMASTER_TASK", wt);
        } else {
            cmd.env_remove("QUARTERMASTER_TASK");
        }
        cmd.output().expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        // Initialize scratch DB.
        let init_out = run_cli(&["init"], None);
        if !init_out.status.success() {
            return Err(format!(
                "init failed: {}",
                String::from_utf8_lossy(&init_out.stderr)
            ));
        }

        // 1. `prime` without ID and without QUARTERMASTER_TASK prints workflow primer.
        let wf_out = run_cli(&["prime"], None);
        if !wf_out.status.success() {
            return Err(format!(
                "workflow prime failed: {}",
                String::from_utf8_lossy(&wf_out.stderr)
            ));
        }
        let wf_text = String::from_utf8_lossy(&wf_out.stdout);
        if !wf_text.contains("no active task") || !wf_text.contains("QUARTERMASTER_TASK") {
            return Err(format!("unexpected workflow prime:\n{wf_text}"));
        }

        // Create tasks: blocker, target, and skeleton-roundtrip task.
        let blk_out = run_cli(
            &["create", "Blocking task", "--repo", "sample-repo", "--json"],
            None,
        );
        let blk: Value = serde_json::from_slice(&blk_out.stdout).map_err(|e| e.to_string())?;
        let blk_id = blk["id"].as_str().ok_or("missing blk_id")?.to_string();

        let t_out = run_cli(
            &[
                "create",
                "Phase 4 CLI task",
                "--repo",
                "sample-repo",
                "-d",
                "Ship prime, dispatch, and focus",
                "--acceptance",
                "- Prime renders cleanly\n- Dispatch works end to end",
                "--dep",
                &blk_id,
                "--json",
            ],
            None,
        );
        let task: Value = serde_json::from_slice(&t_out.stdout).map_err(|e| e.to_string())?;
        let task_id = task["id"].as_str().ok_or("missing task_id")?.to_string();

        for i in 1..=4 {
            let note_text = if i == 1 {
                "PR: https://github.com/travisjeffery/herdr-quartermaster/pull/544\nRAN: cargo test -> ok".to_string()
            } else {
                format!("note body {i}")
            };
            let n = run_cli(&["note", &task_id, &note_text], None);
            if !n.status.success() {
                return Err("note failed".to_string());
            }
        }

        // 2. `prime` via QUARTERMASTER_TASK env with --notes-limit 2 checks truncation + fence.
        let p_out = run_cli(&["prime", "--notes-limit", "2"], Some(&task_id));
        if !p_out.status.success() {
            return Err(format!(
                "prime failed: {}",
                String::from_utf8_lossy(&p_out.stderr)
            ));
        }
        let p_text = String::from_utf8_lossy(&p_out.stdout);
        for needle in [
            &task_id,
            "Prime renders cleanly",
            "Dispatch works end to end",
            "showing 2 of 4; 2 older note(s) omitted, limit=2",
            "[UNRESOLVED BLOCKER]",
            "cannot attest any task close",
            "https://github.com/travisjeffery/herdr-quartermaster/pull/544",
            "RAN: cargo test -> ok",
        ] {
            if !p_text.contains(needle) {
                return Err(format!("prime output missing {needle:?}:\n{p_text}"));
            }
        }

        // 3. `prime --verify --skeleton` -> fill all-passed -> `close --eval` round-trip.
        let sk_task_out = run_cli(
            &[
                "create",
                "Verify skeleton CLI task",
                "--repo",
                "sample-repo",
                "--acceptance",
                "- Criterion one\n- Criterion two",
                "--json",
            ],
            None,
        );
        let sk_task: Value =
            serde_json::from_slice(&sk_task_out.stdout).map_err(|e| e.to_string())?;
        let sk_id = sk_task["id"].as_str().ok_or("missing sk_id")?.to_string();

        let sk_out = run_cli(&["prime", &sk_id, "--verify", "--skeleton"], None);
        if !sk_out.status.success() {
            return Err(format!(
                "prime --verify --skeleton failed: {}",
                String::from_utf8_lossy(&sk_out.stderr)
            ));
        }
        let mut sk_val: Value =
            serde_json::from_slice(&sk_out.stdout).map_err(|e| e.to_string())?;
        let arr = sk_val["criteria"]
            .as_array_mut()
            .ok_or("skeleton missing criteria array")?;
        if arr.len() != 2 {
            return Err(format!("expected 2 skeleton criteria, got {}", arr.len()));
        }
        for item in arr.iter_mut() {
            item["status"] = json!("passed");
            item["evidence"] = json!("observed green");
            item["source"] = json!("cargo test");
        }
        let eval_file = tmp.join("filled-eval.json");
        fs::write(&eval_file, serde_json::to_string_pretty(&sk_val).unwrap()).unwrap();

        let close_out = run_cli(
            &[
                "close",
                &sk_id,
                "--eval",
                eval_file.to_str().unwrap(),
                "--actor",
                "verifier",
                "--json",
            ],
            None,
        );
        if !close_out.status.success() {
            return Err(format!(
                "close --eval from skeleton failed: {}",
                String::from_utf8_lossy(&close_out.stderr)
            ));
        }
        let close_json: Value =
            serde_json::from_slice(&close_out.stdout).map_err(|e| e.to_string())?;
        if close_json["closed"] != true || close_json["verdict"]["kind"] != "verified" {
            return Err(format!("unexpected close json: {close_json}"));
        }

        // 4. `dispatch` refuses blocked task until blocker closes.
        let blocked_disp = run_cli(&["dispatch", &task_id], None);
        if blocked_disp.status.success() {
            return Err("dispatch of blocked task unexpectedly succeeded".to_string());
        }
        let blocked_err = String::from_utf8_lossy(&blocked_disp.stderr);
        if !blocked_err.contains(&blk_id) {
            return Err(format!("expected blocker id in error: {blocked_err}"));
        }

        // Close blocker so task_id becomes dispatchable.
        let close_blk = run_cli(
            &[
                "close",
                &blk_id,
                "--by-operator",
                "--actor",
                "tj",
                "--reason",
                "unblocked",
            ],
            None,
        );
        if !close_blk.status.success() {
            return Err("failed to close blocker".to_string());
        }

        // 5. `focus` on undispatched task reports plainly (human non-zero, --json dispatched=false).
        let focus_missing_text = run_cli(&["focus", &task_id], None);
        if focus_missing_text.status.success() {
            return Err("focus on undispatched task should exit non-zero".to_string());
        }
        if !String::from_utf8_lossy(&focus_missing_text.stdout).contains("No dispatch recorded") {
            return Err("focus did not report missing dispatch plainly".to_string());
        }
        let focus_missing_json = run_cli(&["focus", &task_id, "--json"], None);
        if !focus_missing_json.status.success() {
            return Err("focus --json on undispatched task should exit 0".to_string());
        }
        let fm_val: Value =
            serde_json::from_slice(&focus_missing_json.stdout).map_err(|e| e.to_string())?;
        if fm_val["dispatched"] != false {
            return Err(format!("expected dispatched=false: {fm_val}"));
        }

        // 6. `dispatch` creates real scratch worktree, calls fake Herdr socket with QUARTERMASTER_TASK,
        //    records event+note, and surfaces in `task` and `catchup`.
        let disp_out = run_cli(
            &[
                "dispatch",
                &task_id,
                "--agent",
                "claude",
                "--model",
                "claude-test",
                "--json",
            ],
            None,
        );
        if !disp_out.status.success() {
            return Err(format!(
                "dispatch failed: {}",
                String::from_utf8_lossy(&disp_out.stderr)
            ));
        }
        let disp: Value = serde_json::from_slice(&disp_out.stdout).map_err(|e| e.to_string())?;
        if disp["already_running"] != false
            || disp["agent_kind"] != "claude"
            || disp["model"] != "claude-test"
            || disp["claim_fencing"] != 1
        {
            return Err(format!("unexpected dispatch json: {disp}"));
        }
        let wt_path = disp["worktree_path"]
            .as_str()
            .ok_or("missing worktree_path")?;
        if !Path::new(wt_path).is_dir() {
            return Err(format!("expected worktree dir to exist at {wt_path}"));
        }

        // Verify fake Herdr saw workspace.create with QUARTERMASTER_TASK=<task_id> and agent.prompt with prime.
        {
            let guard = state.lock().unwrap();
            let ws_create = guard
                .requests
                .iter()
                .find(|(m, _)| m == "workspace.create")
                .ok_or("missing workspace.create RPC")?;
            if ws_create.1["env"]["QUARTERMASTER_TASK"] != task_id {
                return Err(format!(
                    "QUARTERMASTER_TASK missing from workspace.create env: {}",
                    ws_create.1
                ));
            }
            let prompt = guard
                .requests
                .iter()
                .find(|(m, _)| m == "agent.prompt")
                .ok_or("missing agent.prompt RPC")?;
            let prompt_text = prompt.1["text"].as_str().unwrap_or("");
            if !prompt_text.contains("Prime renders cleanly")
                || !prompt_text.contains("cannot attest")
            {
                return Err(format!(
                    "dispatch prompt missing prime/fence:\n{prompt_text}"
                ));
            }
        }

        // Re-running dispatch is idempotent.
        let disp2_out = run_cli(&["dispatch", &task_id, "--json"], None);
        if !disp2_out.status.success() {
            return Err("re-dispatch failed".to_string());
        }
        let disp2: Value = serde_json::from_slice(&disp2_out.stdout).map_err(|e| e.to_string())?;
        if disp2["already_running"] != true || disp2["pane_id"] != disp["pane_id"] {
            return Err(format!("expected idempotent already_running: {disp2}"));
        }

        // `task` and `catchup` surface the recorded dispatch.
        let show_text =
            String::from_utf8_lossy(&run_cli(&["task", &task_id], None).stdout).to_string();
        if !show_text.contains("Dispatch:")
            || !show_text.contains(disp["pane_id"].as_str().unwrap())
        {
            return Err(format!("task show missing dispatch info:\n{show_text}"));
        }
        let catchup_text = String::from_utf8_lossy(&run_cli(&["catchup"], None).stdout).to_string();
        if !catchup_text.contains("Active dispatches") || !catchup_text.contains(&task_id) {
            return Err(format!("catchup missing active dispatch:\n{catchup_text}"));
        }

        // 7. `focus --json` reports without calling Herdr; `focus` calls agent.focus on fake Herdr.
        let focus_reqs_before = state
            .lock()
            .unwrap()
            .requests
            .iter()
            .filter(|(m, _)| m == "agent.focus")
            .count();
        let focus_json_out = run_cli(&["focus", &task_id, "--json"], None);
        if !focus_json_out.status.success() {
            return Err("focus --json failed".to_string());
        }
        let focus_json: Value =
            serde_json::from_slice(&focus_json_out.stdout).map_err(|e| e.to_string())?;
        if focus_json["dispatched"] != true || focus_json["focused"] != false {
            return Err(format!("unexpected focus --json: {focus_json}"));
        }
        let focus_reqs_after_json = state
            .lock()
            .unwrap()
            .requests
            .iter()
            .filter(|(m, _)| m == "agent.focus")
            .count();
        if focus_reqs_after_json != focus_reqs_before {
            return Err("focus --json must not invoke Herdr focus".to_string());
        }

        let focus_live = run_cli(&["focus", &task_id], None);
        if !focus_live.status.success() {
            return Err(format!(
                "focus failed: {}",
                String::from_utf8_lossy(&focus_live.stderr)
            ));
        }
        let focus_reqs_after_live = state
            .lock()
            .unwrap()
            .requests
            .iter()
            .filter(|(m, _)| m == "agent.focus")
            .count();
        if focus_reqs_after_live != focus_reqs_before + 1 {
            return Err("focus did not send agent.focus RPC".to_string());
        }

        // 8. `dispatch --verify` primes a verification pane with skeleton + worker fence.
        let vtask_out = run_cli(
            &[
                "create",
                "Verify dispatch target",
                "--repo",
                "sample-repo",
                "--acceptance",
                "- Endpoint returns 200",
                "--json",
            ],
            None,
        );
        let vtask: Value = serde_json::from_slice(&vtask_out.stdout).map_err(|e| e.to_string())?;
        let vtask_id = vtask["id"].as_str().ok_or("missing vtask_id")?.to_string();
        let vdisp_out = run_cli(
            &[
                "dispatch", &vtask_id, "--verify", "--agent", "codex", "--json",
            ],
            None,
        );
        if !vdisp_out.status.success() {
            return Err(format!(
                "dispatch --verify failed: {}",
                String::from_utf8_lossy(&vdisp_out.stderr)
            ));
        }
        let vdisp: Value = serde_json::from_slice(&vdisp_out.stdout).map_err(|e| e.to_string())?;
        if vdisp["mode"] != "verify" || vdisp["agent_kind"] != "codex" {
            return Err(format!("unexpected verify dispatch json: {vdisp}"));
        }
        {
            let guard = state.lock().unwrap();
            let last_prompt = guard
                .requests
                .iter()
                .rev()
                .find(|(m, _)| m == "agent.prompt")
                .ok_or("missing verify agent.prompt")?;
            let text = last_prompt.1["text"].as_str().unwrap_or("");
            if !text.contains("Evaluation skeleton")
                || !text.contains("Endpoint returns 200")
                || !text.contains("never `close --attest`")
            {
                return Err(format!(
                    "verify dispatch prompt missing expected sections:\n{text}"
                ));
            }
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("prime_verify_dispatch_and_focus_end_to_end failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn phase5_review_loop_live_worker_observation_doorbell_and_sibling_messaging_e2e() {
    let Some((host, user)) = scratch_socket_or_skip(
        "phase5_review_loop_live_worker_observation_doorbell_and_sibling_messaging_e2e",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping phase5_review_loop_live_worker_observation_doorbell_and_sibling_messaging_e2e: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("phase5-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&repo_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&state_dir).unwrap();

    for args in [
        &["init", "-b", "main"][..],
        &["config", "user.email", "test@example.com"][..],
        &["config", "user.name", "Test User"][..],
    ] {
        let st = Command::new("git")
            .current_dir(&repo_dir)
            .args(args)
            .status()
            .expect("git init");
        assert!(st.success());
    }
    fs::write(repo_dir.join("README.md"), "phase5 test repo\n").unwrap();
    let st = Command::new("git")
        .current_dir(&repo_dir)
        .args(["add", "README.md"])
        .status()
        .unwrap();
    assert!(st.success());
    let st = Command::new("git")
        .current_dir(&repo_dir)
        .args(["commit", "-m", "init"])
        .status()
        .unwrap();
    assert!(st.success());

    let sock_path = tmp.join("fake-herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
base_branch = "main"
branch_prefix = "tj/"
herdr_socket = "{sock}"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            sock = sock_path.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct FakeServerState {
        requests: Vec<(String, Value)>,
        agents: BTreeMap<String, Value>,
        workspaces: Vec<Value>,
        next_ws: usize,
    }
    let state = Arc::new(Mutex::new(FakeServerState::default()));
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let srv_state = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st_ref = Arc::clone(&srv_state);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(&line).unwrap_or_else(|_| json!({}));
                let id = req["id"].as_str().unwrap_or("quartermaster").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let result = {
                    let mut guard = st_ref.lock().unwrap();
                    guard.requests.push((method.clone(), params.clone()));
                    match method.as_str() {
                        "agent.list" => json!({
                            "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                        }),
                        "workspace.list" => json!({ "workspaces": guard.workspaces }),
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("w{n}:t1");
                            let pane_id = format!("w{n}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_val = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": {
                                    "repo_key": "sample-repo",
                                    "repo_name": "sample-repo",
                                    "repo_root": cwd,
                                    "checkout_path": cwd,
                                    "is_linked_worktree": true,
                                }
                            });
                            guard.workspaces.push(ws_val.clone());
                            json!({
                                "workspace": ws_val,
                                "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                            })
                        }
                        "tab.create" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws_id}:t2");
                            let pane_id = format!("{ws_id}:p2");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            json!({
                                "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                            })
                        }
                        "tab.rename" | "agent.focus" | "pane.focus" | "workspace.focus" => {
                            json!({})
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let cwd = guard
                                .workspaces
                                .iter()
                                .find(|ws| ws["workspace_id"] == ws_id)
                                .and_then(|ws| ws["worktree"]["checkout_path"].as_str())
                                .unwrap_or("")
                                .to_string();
                            let agent_val = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "idle",
                                "pane_id": pane_id,
                                "tab_id": format!("{ws_id}:t1"),
                                "workspace_id": ws_id,
                                "cwd": cwd,
                                "focused": false,
                                "state_change_seq": 1
                            });
                            guard.agents.insert(name, agent_val.clone());
                            json!({
                                "agent": agent_val,
                                "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                            })
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent_val = guard.agents.get(target).cloned().unwrap_or_else(
                                || json!({ "name": target, "agent_status": "working" }),
                            );
                            json!({ "agent": agent_val })
                        }
                        _ => json!({}),
                    }
                };
                let resp = json!({ "id": id, "result": result });
                let mut bytes = serde_json::to_vec(&resp).unwrap();
                bytes.push(b'\n');
                let _ = w.write_all(&bytes).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str], worker_env: Option<&str>| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("QM_STATE_DIR", &state_dir)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_SESSION");
        match worker_env {
            Some(v) => {
                cmd.env("QUARTERMASTER_TASK", v);
            }
            None => {
                cmd.env_remove("QUARTERMASTER_TASK");
            }
        }
        cmd.output().expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        // 1. Init v2 schema.
        let init_out = run_cli(&["init", "--json"], None);
        if !init_out.status.success() {
            return Err(format!(
                "init failed: {}",
                String::from_utf8_lossy(&init_out.stderr)
            ));
        }

        // 2. Create plan + child task, dispatch child worker into fake Herdr.
        let plan_json: Value = serde_json::from_slice(
            &run_cli(
                &["create", "Phase 5 Plan", "--repo", "sample-repo", "--json"],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let plan_id = plan_json["id"]
            .as_str()
            .ok_or("missing plan_id")?
            .to_string();

        let task_json: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "create",
                    "Implement review circuit",
                    "--parent",
                    &plan_id,
                    "--acceptance",
                    "- Tests pass\n- Prod endpoint reachable",
                    "--json",
                ],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let task_id = task_json["id"]
            .as_str()
            .ok_or("missing task_id")?
            .to_string();

        let disp_out = run_cli(&["dispatch", &task_id, "--agent", "claude", "--json"], None);
        if !disp_out.status.success() {
            return Err(format!(
                "dispatch failed: {}",
                String::from_utf8_lossy(&disp_out.stderr)
            ));
        }

        // 3. Requesting review WHILE the worker is live observes and reports cleanly (NO intervention!).
        let obs_out = run_cli(&["review", "start", &task_id, "--json"], None);
        if !obs_out.status.success() {
            return Err(format!(
                "review start while worker live should exit 0, got stderr: {}",
                String::from_utf8_lossy(&obs_out.stderr)
            ));
        }
        let obs: Value = serde_json::from_slice(&obs_out.stdout).map_err(|e| e.to_string())?;
        if obs["outcome"] != "worker_running" || obs["live_worker"]["name"] != task_id {
            return Err(format!("expected worker_running observation, got: {obs}"));
        }
        let td_after_obs: Value =
            serde_json::from_slice(&run_cli(&["task", &task_id, "--json"], None).stdout)
                .map_err(|e| e.to_string())?;
        if td_after_obs["claim"]["claimed_by"] != "claude" {
            return Err(format!("live worker claim was altered: {td_after_obs}"));
        }

        // 4. Test one-line Herdr doorbell on `msg send`: payload MUST NOT appear in agent.prompt!
        let secret_payload = "PAYLOAD_BODY_SHOULD_STAY_ONLY_IN_STORE_99123";
        let send_out = run_cli(
            &[
                "msg",
                "send",
                &task_id,
                secret_payload,
                "--from-task",
                &plan_id,
                "--actor",
                "coord",
                "--json",
            ],
            None,
        );
        if !send_out.status.success() {
            return Err(format!(
                "msg send failed: {}",
                String::from_utf8_lossy(&send_out.stderr)
            ));
        }
        let send_json: Value =
            serde_json::from_slice(&send_out.stdout).map_err(|e| e.to_string())?;
        let tell_id = send_json["message"]["id"]
            .as_str()
            .ok_or("missing tell_id")?
            .to_string();
        if send_json["doorbell"]["rung"] != true {
            return Err(format!(
                "expected doorbell rung on live idle pane: {send_json}"
            ));
        }
        {
            let guard = state.lock().unwrap();
            let last_prompt = guard
                .requests
                .iter()
                .rev()
                .find(|(m, _)| m == "agent.prompt")
                .ok_or("missing doorbell agent.prompt")?;
            let text = last_prompt.1["text"].as_str().unwrap_or("");
            if text.contains('\n')
                || text.contains(secret_payload)
                || !text.contains(&tell_id)
                || !text.contains("quartermaster-rs msg show")
            {
                return Err(format!("bad doorbell pointer: {text:?}"));
            }
        }

        // Blocked pane MUST skip doorbell cleanly without failing the store write.
        {
            let mut guard = state.lock().unwrap();
            if let Some(a) = guard.agents.get_mut(&task_id) {
                a["agent_status"] = json!("blocked");
            }
        }
        let blocked_send: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "msg",
                    "send",
                    &task_id,
                    "while blocked",
                    "--actor",
                    "coord",
                    "--json",
                ],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if blocked_send["doorbell"]["rung"] != false {
            return Err(format!("blocked pane must not be prompted: {blocked_send}"));
        }

        // 5. Worker exits (removed from fake Herdr live agents, while claim stays in DB).
        //    `review start` now dispatches a FRESH reviewing session (`rev-<id>-r1`).
        state.lock().unwrap().agents.remove(&task_id);
        let rev_start_out = run_cli(
            &["review", "start", &task_id, "--agent", "codex", "--json"],
            None,
        );
        if !rev_start_out.status.success() {
            return Err(format!(
                "review start failed: {}",
                String::from_utf8_lossy(&rev_start_out.stderr)
            ));
        }
        let rev_start: Value =
            serde_json::from_slice(&rev_start_out.stdout).map_err(|e| e.to_string())?;
        if rev_start["outcome"] != "dispatched" {
            return Err(format!("expected dispatched review, got: {rev_start}"));
        }
        let rev_agent = rev_start["agent_name"]
            .as_str()
            .ok_or("missing reviewer agent_name")?
            .to_string();
        if rev_agent == task_id || !rev_agent.starts_with("rev-") {
            return Err(format!(
                "reviewer session must have distinct rev-* name, got {rev_agent}"
            ));
        }
        let rev_actor = rev_start["reviewer_actor"]
            .as_str()
            .ok_or("missing reviewer_actor")?
            .to_string();
        {
            let guard = state.lock().unwrap();
            let rev_open = guard
                .requests
                .iter()
                .rev()
                .find(|(m, _)| m == "tab.create" || m == "workspace.create")
                .ok_or("missing reviewer pane open")?;
            if rev_open.1["env"]["QUARTERMASTER_TASK"] != task_id
                || rev_open.1["env"]["QUARTERMASTER_ACTOR"] != rev_actor
            {
                return Err(format!(
                    "reviewer pane env missing fence/actor: {}",
                    rev_open.1
                ));
            }
            let rev_prompt = guard
                .requests
                .iter()
                .rev()
                .find(|(m, _)| m == "agent.prompt")
                .ok_or("missing reviewer brief prompt")?;
            let prompt_text = rev_prompt.1["text"].as_str().unwrap_or("");
            if !prompt_text.contains("Evaluation skeleton")
                || !prompt_text.contains("review ask")
                || !prompt_text.contains("operator-only")
            {
                return Err(format!(
                    "reviewer brief missing key instructions:\n{prompt_text}"
                ));
            }
        }

        // 6. Reviewer asks one question before flagging -> worker answers -> doorbell rings reviewer pane!
        let ask_out = run_cli(
            &[
                "review",
                "ask",
                &task_id,
                "Was timeout set to 5s deliberately?",
                "--flagging",
                "timeout 5s is tight",
                "--actor",
                &rev_actor,
                "--json",
            ],
            Some(&task_id),
        );
        if !ask_out.status.success() {
            return Err(format!(
                "review ask failed: {}",
                String::from_utf8_lossy(&ask_out.stderr)
            ));
        }
        let ask_json: Value = serde_json::from_slice(&ask_out.stdout).map_err(|e| e.to_string())?;
        let rq_id = ask_json["ask"]["message"]["id"]
            .as_str()
            .ok_or("missing review question id")?
            .to_string();

        let ans_out = run_cli(
            &[
                "msg",
                "answer",
                &rq_id,
                "Yes, upstream gateway enforces a 5s SLA.",
                "--actor",
                "claude",
                "--json",
            ],
            Some(&task_id),
        );
        if !ans_out.status.success() {
            return Err(format!(
                "msg answer failed: {}",
                String::from_utf8_lossy(&ans_out.stderr)
            ));
        }
        let ans_json: Value = serde_json::from_slice(&ans_out.stdout).map_err(|e| e.to_string())?;
        if ans_json["doorbell"]["rung"] != true || ans_json["doorbell"]["target"] != rev_agent {
            return Err(format!(
                "expected answering review question to ring live reviewer pane {rev_agent}: {ans_json}"
            ));
        }

        // 7. Self-review verdict by worker actor "claude" MUST be refused!
        let eval_unv = tmp.join("eval-unv.json");
        fs::write(
            &eval_unv,
            serde_json::to_string_pretty(&json!({
                "criteria": [
                    {
                        "criterion": "Tests pass",
                        "status": "passed",
                        "evidence": "cargo test green",
                        "source": "cargo test"
                    },
                    {
                        "criterion": "Prod endpoint reachable",
                        "status": "blocked",
                        "blocked_by": "no prod access in reviewer"
                    }
                ]
            }))
            .unwrap(),
        )
        .unwrap();

        let self_rev = run_cli(
            &[
                "review",
                "verdict",
                &task_id,
                "--eval",
                eval_unv.to_str().unwrap(),
                "--actor",
                "claude",
                "--json",
            ],
            Some(&task_id),
        );
        if self_rev.status.success() {
            return Err("self-review verdict by worker actor should have failed".to_string());
        }
        if !String::from_utf8_lossy(&self_rev.stderr).contains("self-review refused") {
            return Err(format!(
                "expected self-review refused error, got: {}",
                String::from_utf8_lossy(&self_rev.stderr)
            ));
        }

        // 8. Fresh reviewer submits unverifiable verdict -> exits non-zero (not closed),
        //    routes to OPERATOR (`catchup` awaiting_attestation), NEVER to worker, NEVER auto-attested!
        let unv_out = run_cli(
            &[
                "review",
                "verdict",
                &task_id,
                "--eval",
                eval_unv.to_str().unwrap(),
                "--actor",
                &rev_actor,
                "--summary",
                "tests verified; prod check needs operator",
                "--json",
            ],
            Some(&task_id),
        );
        if unv_out.status.success() {
            return Err(
                "unverifiable verdict must not close task (expected non-zero exit)".to_string(),
            );
        }
        let unv_json: Value = serde_json::from_slice(&unv_out.stdout).map_err(|e| e.to_string())?;
        if unv_json["verdict"]["routed_to_operator"] != true
            || unv_json["verdict"]["close"]["closed"] != false
            || unv_json["verdict"]["question"]["id"] != rq_id
        {
            return Err(format!(
                "unexpected unverifiable verdict output: {unv_json}"
            ));
        }

        let cu_json: Value = serde_json::from_slice(&run_cli(&["catchup", "--json"], None).stdout)
            .map_err(|e| e.to_string())?;
        if !cu_json["awaiting_attestation"]
            .as_array()
            .is_some_and(|arr| arr.iter().any(|x| x["task_id"] == task_id))
        {
            return Err(format!("catchup missing awaiting_attestation: {cu_json}"));
        }

        // Attestation refused from worker env, succeeds from operator env!
        let attest_file = tmp.join("attest.json");
        fs::write(
            &attest_file,
            serde_json::to_string_pretty(&json!({
                "criteria": [
                    {
                        "criterion": "Prod endpoint reachable",
                        "evidence": "HTTP 200 observed",
                        "source": "operator curl"
                    }
                ]
            }))
            .unwrap(),
        )
        .unwrap();

        let worker_att = run_cli(
            &[
                "close",
                &task_id,
                "--attest",
                attest_file.to_str().unwrap(),
                "--actor",
                &rev_actor,
            ],
            Some(&task_id),
        );
        if worker_att.status.success() {
            return Err("worker env must not be allowed to attest close".to_string());
        }

        let op_att = run_cli(
            &[
                "close",
                &task_id,
                "--attest",
                attest_file.to_str().unwrap(),
                "--actor",
                "tj",
                "--reason",
                "operator verified prod",
                "--json",
            ],
            None,
        );
        if !op_att.status.success() {
            return Err(format!(
                "operator close --attest failed: {}",
                String::from_utf8_lossy(&op_att.stderr)
            ));
        }

        let rstat_out = run_cli(&["review", "status", &task_id], None);
        if !rstat_out.status.success() {
            return Err("review status failed".to_string());
        }
        let rstat_text = String::from_utf8_lossy(&rstat_out.stdout);
        if !rstat_text.contains("attested_closed") || !rstat_text.contains(&rq_id) {
            return Err(format!(
                "review status missing attested_closed or question:\n{rstat_text}"
            ));
        }

        // 9. Broadcast + file claim + handoff CLI verbs + prime delivery check!
        let sib_json: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "create",
                    "Sibling worker task",
                    "--parent",
                    &plan_id,
                    "--json",
                ],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let sib_id = sib_json["id"].as_str().ok_or("missing sib_id")?.to_string();

        assert!(run_cli(
            &[
                "msg",
                "broadcast",
                &plan_id,
                "Pin TLS 1.3 everywhere",
                "--actor",
                "tj"
            ],
            None
        )
        .status
        .success());
        assert!(run_cli(
            &[
                "msg",
                "claim",
                "crates/net/src/tls.rs",
                "--why",
                "updating cipher suite",
                "--task",
                &plan_id,
                "--actor",
                "tj"
            ],
            None
        )
        .status
        .success());
        let ho_json: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "msg",
                    "handoff",
                    &plan_id,
                    "Half-migrated TLS config",
                    "--proven",
                    "unit tests green",
                    "--unproven",
                    "live handshake untested",
                    "--stopped",
                    "tls.rs:88",
                    "--no-doorbell",
                    "--json",
                ],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let ho_id = ho_json["message"]["id"]
            .as_str()
            .ok_or("missing handoff id")?
            .to_string();

        let prime_sib =
            String::from_utf8_lossy(&run_cli(&["prime", &sib_id], None).stdout).to_string();
        for needle in [
            "Pin TLS 1.3 everywhere",
            "crates/net/src/tls.rs",
            "Half-migrated TLS config",
            &ho_id,
        ] {
            if !prime_sib.contains(needle) {
                return Err(format!("sibling prime missing {needle:?}:\n{prime_sib}"));
            }
        }

        assert!(run_cli(&["msg", "pickup", &ho_id, "--task", &sib_id], None)
            .status
            .success());
        assert!(run_cli(&["msg", "show", &ho_id], None).status.success());
        assert!(run_cli(&["msg", "list", "--all"], None).status.success());
        assert!(run_cli(&["msg", "settle"], None).status.success());
        assert!(run_cli(
            &[
                "msg",
                "release-claim",
                "crates/net/src/tls.rs",
                "--task",
                &plan_id
            ],
            None
        )
        .status
        .success());

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("phase5_review_loop_live_worker_observation_doorbell_and_sibling_messaging_e2e failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn dispatch_readiness_retry_and_loud_failure_visible_in_cli_catchup() {
    let Some((host, user)) =
        scratch_socket_or_skip("dispatch_readiness_retry_and_loud_failure_visible_in_cli_catchup")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping dispatch_readiness_retry_and_loud_failure_visible_in_cli_catchup: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("dispatch-readiness-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo_dir);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"
base_branch = "main"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct ReadinessFakeState {
        next_ws: usize,
        agents: BTreeMap<String, Value>,
        workspaces: Vec<Value>,
        not_ready_polls_left: usize,
        never_ready: bool,
        prompt_not_ready_left: usize,
        prompts_delivered: Vec<(String, String)>,
    }

    let sock_path = tmp.join("fake-herdr-ready.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state = Arc::new(Mutex::new(ReadinessFakeState::default()));
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                let mut line = String::new();
                if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let resp = {
                    let mut guard = st.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "id": id,
                            "result": {
                                "type": "agent_list",
                                "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                            }
                        }),
                        "workspace.list" => json!({
                            "id": id,
                            "result": {
                                "type": "workspace_list",
                                "workspaces": guard.workspaces
                            }
                        }),
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("{ws_id}:t1");
                            let pane_id = format!("{ws_id}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_info = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": {
                                    "repo_key": "sample-repo",
                                    "repo_name": "sample-repo",
                                    "repo_root": cwd,
                                    "checkout_path": cwd,
                                    "is_linked_worktree": true
                                }
                            });
                            guard.workspaces.push(ws_info.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "workspace": ws_info,
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                    "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                }
                            })
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let agent = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "unknown",
                                "pane_id": pane_id,
                                "tab_id": format!("{ws_id}:t1"),
                                "workspace_id": ws_id,
                                "interactive_ready": false
                            });
                            guard.agents.insert(name, agent.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "agent": agent,
                                    "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                }
                            })
                        }
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            if let Some(agent) = guard.agents.get(target).cloned() {
                                let ready = if guard.never_ready {
                                    false
                                } else if guard.not_ready_polls_left > 0 {
                                    guard.not_ready_polls_left -= 1;
                                    false
                                } else {
                                    true
                                };
                                let mut a = agent;
                                a["interactive_ready"] = json!(ready);
                                a["agent_status"] = json!(if ready { "idle" } else { "unknown" });
                                guard.agents.insert(target.to_string(), a.clone());
                                json!({ "id": id, "result": { "agent": a } })
                            } else {
                                json!({
                                    "id": id,
                                    "error": { "code": "agent_not_found", "message": "not found" }
                                })
                            }
                        }
                        "agent.prompt" => {
                            if guard.prompt_not_ready_left > 0 {
                                guard.prompt_not_ready_left -= 1;
                                json!({
                                    "id": id,
                                    "error": { "code": "agent_not_ready", "message": "pane still initializing" }
                                })
                            } else {
                                let target = params["target"].as_str().unwrap_or("").to_string();
                                let text = params["text"].as_str().unwrap_or("").to_string();
                                guard.prompts_delivered.push((target.clone(), text));
                                json!({
                                    "id": id,
                                    "result": { "agent": { "name": target, "agent_status": "working" } }
                                })
                            }
                        }
                        _ => json!({ "id": id, "result": {} }),
                    }
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env("QM_DISPATCH_READY_TIMEOUT_MS", "120")
            .env("QM_DISPATCH_READY_BACKOFF_MS", "15")
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"]).status.success() {
            return Err("init failed".to_string());
        }

        // 1. Transient not-ready -> ready + transient prompt agent_not_ready -> succeeds without rollback.
        let t1_json: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Transient ready CLI task",
                "--repo",
                "sample-repo",
                "--acceptance",
                "- Transient startup race succeeds",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t1_id = t1_json["id"].as_str().ok_or("missing t1 id")?.to_string();
        {
            let mut guard = state.lock().unwrap();
            guard.not_ready_polls_left = 2;
            guard.prompt_not_ready_left = 1;
        }

        let d1_out = run_cli(&["dispatch", &t1_id, "--json"]);
        if !d1_out.status.success() {
            return Err(format!(
                "transient dispatch should succeed: {}",
                String::from_utf8_lossy(&d1_out.stderr)
            ));
        }
        let d1: Value = serde_json::from_slice(&d1_out.stdout).map_err(|e| e.to_string())?;
        if d1["claim_fencing"] != 1 || d1["already_running"] != false {
            return Err(format!("unexpected transient dispatch result: {d1}"));
        }
        let t1_events: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t1_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if t1_events
            .as_array()
            .unwrap()
            .iter()
            .any(|e| e["kind"] == "task.unclaimed")
        {
            return Err(format!(
                "transient not-ready rolled back claim: {t1_events}"
            ));
        }

        // 2. Never-ready pane fails loudly: event + note + visible in catchup + claim released after record.
        let t2_json: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Never ready CLI task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t2_id = t2_json["id"].as_str().ok_or("missing t2 id")?.to_string();
        state.lock().unwrap().never_ready = true;

        let d2_out = run_cli(&["dispatch", &t2_id]);
        if d2_out.status.success() {
            return Err("never-ready dispatch unexpectedly succeeded".to_string());
        }
        let d2_stderr = String::from_utf8_lossy(&d2_out.stderr);
        if !d2_stderr.contains("prime was never delivered") {
            return Err(format!("expected loud stderr message, got: {d2_stderr}"));
        }

        let t2_detail: Value = serde_json::from_slice(&run_cli(&["task", &t2_id, "--json"]).stdout)
            .map_err(|e| e.to_string())?;
        if t2_detail["status"] != "needs_me"
            || t2_detail["claim"]["claimed_by"] != ""
            || t2_detail["claim"]["fencing"] != 1
        {
            return Err(format!(
                "unexpected task state after loud failure: {t2_detail}"
            ));
        }
        let has_failure_projection = t2_detail["latest_dispatch_failure"]["stage"] == "readiness"
            && t2_detail["latest_dispatch_failure"]["error"]
                .as_str()
                .is_some_and(|e| !e.is_empty());
        if !has_failure_projection {
            return Err(format!(
                "missing latest_dispatch_failure projection on task: {t2_detail}"
            ));
        }
        if t2_detail["notes"].as_array().is_some_and(|n| !n.is_empty()) {
            return Err(format!(
                "operational dispatch failure leaked into task notes: {t2_detail}"
            ));
        }

        let t2_events: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t2_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let evs = t2_events.as_array().ok_or("events not array")?;
        let fail_seq = evs
            .iter()
            .find(|e| e["kind"] == "task.dispatch_failed")
            .and_then(|e| e["seq"].as_i64())
            .ok_or("missing task.dispatch_failed event")?;
        let unclaim_seq = evs
            .iter()
            .find(|e| e["kind"] == "task.unclaimed")
            .and_then(|e| e["seq"].as_i64())
            .ok_or("missing task.unclaimed event")?;
        if !(fail_seq < unclaim_seq) {
            return Err(format!(
                "claim released before failure record existed: fail={fail_seq}, unclaim={unclaim_seq}"
            ));
        }

        let catchup_text = String::from_utf8_lossy(&run_cli(&["catchup"]).stdout).to_string();
        if !catchup_text.contains("Needs you (1):")
            || !catchup_text.contains(&t2_id)
            || !catchup_text.contains("dispatch failed: prime was never delivered")
        {
            return Err(format!(
                "catchup output does not visibly show loud dispatch failure:\n{catchup_text}"
            ));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("dispatch_readiness_retry_and_loud_failure_visible_in_cli_catchup failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn dispatch_agy_folder_trust_seeding_end_to_end_via_cli() {
    let Some((host, user)) =
        scratch_socket_or_skip("dispatch_agy_folder_trust_seeding_end_to_end_via_cli")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping dispatch_agy_folder_trust_seeding_end_to_end_via_cli: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("dispatch-agy-trust-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let agy_settings_path = tmp.join("fake-home/.gemini/antigravity-cli/settings.json");
    init_scratch_git_repo(&repo_dir);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"
base_branch = "main"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct TrustCheckFakeHerdr {
        next_ws: usize,
        agents: BTreeMap<String, Value>,
        workspaces: Vec<Value>,
        agy_start_checks: Vec<(String, bool)>,
    }

    let sock_path = tmp.join("fake-herdr-trust.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state = Arc::new(Mutex::new(TrustCheckFakeHerdr::default()));
    let state_srv = Arc::clone(&state);
    let settings_srv = agy_settings_path.clone();
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st = Arc::clone(&state_srv);
            let settings_check = settings_srv.clone();
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                let mut line = String::new();
                if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let resp = {
                    let mut guard = st.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "id": id,
                            "result": {
                                "type": "agent_list",
                                "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                            }
                        }),
                        "workspace.list" => json!({
                            "id": id,
                            "result": {
                                "type": "workspace_list",
                                "workspaces": guard.workspaces
                            }
                        }),
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("{ws_id}:t1");
                            let pane_id = format!("{ws_id}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_info = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": {
                                    "repo_key": "sample-repo",
                                    "repo_name": "sample-repo",
                                    "repo_root": cwd,
                                    "checkout_path": cwd,
                                    "is_linked_worktree": true
                                }
                            });
                            guard.workspaces.push(ws_info.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "workspace": ws_info,
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                    "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                }
                            })
                        }
                        "tab.create" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws_id}:t2");
                            let pane_id = format!("{ws_id}:p2");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            json!({
                                "id": id,
                                "result": {
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": "tab" },
                                    "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                }
                            })
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let cwd = guard
                                .workspaces
                                .iter()
                                .find(|w| w["workspace_id"] == ws_id)
                                .and_then(|w| w["worktree"]["checkout_path"].as_str())
                                .unwrap_or("")
                                .to_string();

                            // Simulate agy checking trustedWorkspaces at startup time.
                            if kind == "agy" {
                                let trusted = fs::read_to_string(&settings_check)
                                    .ok()
                                    .and_then(|raw| serde_json::from_str::<Value>(&raw).ok())
                                    .and_then(|v| v["trustedWorkspaces"].as_array().cloned())
                                    .is_some_and(|arr| {
                                        arr.iter().any(|entry| entry.as_str() == Some(cwd.as_str()))
                                    });
                                guard.agy_start_checks.push((cwd.clone(), trusted));
                                if !trusted {
                                    json!({
                                        "id": id,
                                        "error": {
                                            "code": "agent_not_ready",
                                            "message": "blocked on folder-trust prompt"
                                        }
                                    })
                                } else {
                                    let agent = json!({
                                        "name": name,
                                        "agent": kind,
                                        "agent_status": "idle",
                                        "pane_id": pane_id,
                                        "tab_id": format!("{ws_id}:t1"),
                                        "workspace_id": ws_id,
                                        "cwd": cwd,
                                        "interactive_ready": true
                                    });
                                    guard.agents.insert(name, agent.clone());
                                    json!({
                                        "id": id,
                                        "result": {
                                            "agent": agent,
                                            "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                        }
                                    })
                                }
                            } else {
                                let agent = json!({
                                    "name": name,
                                    "agent": kind,
                                    "agent_status": "idle",
                                    "pane_id": pane_id,
                                    "tab_id": format!("{ws_id}:t1"),
                                    "workspace_id": ws_id,
                                    "cwd": cwd,
                                    "interactive_ready": true
                                });
                                guard.agents.insert(name, agent.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "agent": agent,
                                        "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                    }
                                })
                            }
                        }
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            if let Some(agent) = guard.agents.get(target).cloned() {
                                json!({ "id": id, "result": { "agent": agent } })
                            } else {
                                json!({
                                    "id": id,
                                    "error": { "code": "agent_not_found", "message": "not found" }
                                })
                            }
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            json!({
                                "id": id,
                                "result": { "agent": { "name": target, "agent_status": "working" } }
                            })
                        }
                        _ => json!({ "id": id, "result": {} }),
                    }
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("QM_AGY_SETTINGS_PATH", &agy_settings_path)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env("QM_DISPATCH_READY_TIMEOUT_MS", "200")
            .env("QM_DISPATCH_READY_BACKOFF_MS", "20")
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"]).status.success() {
            return Err("init failed".to_string());
        }

        // 1. Non-agy dispatch (`claude`) writes nothing to agy settings.
        let t_claude: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Claude dispatch task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_claude_id = t_claude["id"].as_str().ok_or("missing id")?.to_string();
        let d_claude = run_cli(&["dispatch", &t_claude_id, "--agent", "claude", "--json"]);
        if !d_claude.status.success() {
            return Err(format!(
                "claude dispatch failed: {}",
                String::from_utf8_lossy(&d_claude.stderr)
            ));
        }
        if agy_settings_path.exists() {
            return Err("non-agy dispatch must not create agy settings file".to_string());
        }

        // 2. First agy dispatch creates real git worktree and seeds settings before agent.start.
        let t_agy1: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "First agy dispatch",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_agy1_id = t_agy1["id"].as_str().ok_or("missing id")?.to_string();
        let d_agy1 = run_cli(&["dispatch", &t_agy1_id, "--agent", "agy", "--json"]);
        if !d_agy1.status.success() {
            return Err(format!(
                "first agy dispatch failed: {}",
                String::from_utf8_lossy(&d_agy1.stderr)
            ));
        }
        let d_agy1_json: Value =
            serde_json::from_slice(&d_agy1.stdout).map_err(|e| e.to_string())?;
        let wt1 = d_agy1_json["worktree_path"]
            .as_str()
            .ok_or("missing worktree_path")?
            .to_string();
        if !Path::new(&wt1).is_dir() {
            return Err(format!("expected real worktree dir at {wt1}"));
        }
        let raw1 = fs::read_to_string(&agy_settings_path).map_err(|e| e.to_string())?;
        let val1: Value = serde_json::from_str(&raw1).map_err(|e| e.to_string())?;
        if val1["trustedWorkspaces"] != json!([wt1]) {
            return Err(format!(
                "unexpected trustedWorkspaces after first seed: {val1}"
            ));
        }

        // 3. Preserve unrelated settings byte-for-byte on append, and no duplicate on worktree reuse.
        let custom_settings = concat!(
            "{\n",
            "  \"zeta\": \"keep\",\n",
            "  \"alpha\": [1, 2],\n",
            "  \"trustedWorkspaces\": [\n",
            "    \"/home/tj/Existing\"\n",
            "  ]\n",
            "}"
        );
        fs::write(&agy_settings_path, custom_settings).map_err(|e| e.to_string())?;

        let t_agy2: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Reuse agy worktree",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_agy2_id = t_agy2["id"].as_str().ok_or("missing id")?.to_string();
        let d_agy2a = run_cli(&["dispatch", &t_agy2_id, "--agent", "agy", "--json"]);
        if !d_agy2a.status.success() {
            return Err(format!(
                "second agy dispatch failed: {}",
                String::from_utf8_lossy(&d_agy2a.stderr)
            ));
        }
        let d_agy2a_json: Value =
            serde_json::from_slice(&d_agy2a.stdout).map_err(|e| e.to_string())?;
        let wt2 = d_agy2a_json["worktree_path"]
            .as_str()
            .ok_or("missing wt2")?
            .to_string();
        let after_2a = fs::read_to_string(&agy_settings_path).map_err(|e| e.to_string())?;
        let expected_2a = custom_settings.replacen(
            "    \"/home/tj/Existing\"\n",
            &format!("    \"/home/tj/Existing\",\n    \"{wt2}\"\n"),
            1,
        );
        if after_2a != expected_2a {
            return Err(format!(
                "settings not preserved byte-for-byte:\ngot:\n{after_2a}\nexpected:\n{expected_2a}"
            ));
        }

        // Simulate stopped pane so re-dispatch reuses the existing git worktree.
        state.lock().unwrap().agents.clear();
        let d_agy2b = run_cli(&["dispatch", &t_agy2_id, "--agent", "agy", "--json"]);
        if !d_agy2b.status.success() {
            return Err(format!(
                "re-dispatch reusing worktree failed: {}",
                String::from_utf8_lossy(&d_agy2b.stderr)
            ));
        }
        let d_agy2b_json: Value =
            serde_json::from_slice(&d_agy2b.stdout).map_err(|e| e.to_string())?;
        if d_agy2b_json["worktree_reused"] != true {
            return Err(format!("expected worktree_reused=true: {d_agy2b_json}"));
        }
        let after_2b = fs::read_to_string(&agy_settings_path).map_err(|e| e.to_string())?;
        if after_2b != after_2a {
            return Err("idempotent re-dispatch altered settings file".to_string());
        }

        // Confirm every fake agy agent.start saw the worktree already trusted.
        {
            let guard = state.lock().unwrap();
            if guard.agy_start_checks.len() != 3
                || !guard.agy_start_checks.iter().all(|(_, ok)| *ok)
            {
                return Err(format!(
                    "expected all 3 agy starts to see trusted worktree, got: {:?}",
                    guard.agy_start_checks
                ));
            }
        }

        // 4. Unparseable existing settings file fails dispatch loudly and leaves file untouched.
        let broken = "{ unparseable json !!!";
        fs::write(&agy_settings_path, broken).map_err(|e| e.to_string())?;
        let t_agy3: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Broken settings agy task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_agy3_id = t_agy3["id"].as_str().ok_or("missing id")?.to_string();
        let d_agy3 = run_cli(&["dispatch", &t_agy3_id, "--agent", "agy"]);
        if d_agy3.status.success() {
            return Err(
                "dispatch with unparseable settings file unexpectedly succeeded".to_string(),
            );
        }
        let stderr3 = String::from_utf8_lossy(&d_agy3.stderr);
        if !stderr3.contains(&agy_settings_path.display().to_string())
            || !stderr3.contains("invalid JSON")
        {
            return Err(format!(
                "expected error naming settings file and JSON parse issue, got: {stderr3}"
            ));
        }
        let still_broken = fs::read_to_string(&agy_settings_path).map_err(|e| e.to_string())?;
        if still_broken != broken {
            return Err("unparseable settings file was modified".to_string());
        }
        let t_agy3_detail: Value =
            serde_json::from_slice(&run_cli(&["task", &t_agy3_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if t_agy3_detail["status"] != "open" || t_agy3_detail["claim"]["claimed_by"] != "" {
            return Err(format!(
                "expected claim rollback on trust-seed failure, got: {t_agy3_detail}"
            ));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("dispatch_agy_folder_trust_seeding_end_to_end_via_cli failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn dispatch_attach_recovery_end_to_end_via_cli() {
    use std::collections::BTreeSet;

    let Some((host, user)) = scratch_socket_or_skip("dispatch_attach_recovery_end_to_end_via_cli")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!("skipping dispatch_attach_recovery_end_to_end_via_cli: cannot connect to {host}");
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    struct ChildGuard(std::process::Child);
    impl Drop for ChildGuard {
        fn drop(&mut self) {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }

    let tmp = make_temp_dir("dispatch-attach-e2e");
    let repo_dir = tmp.join("sample-repo");
    let other_repo_dir = tmp.join("other-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo_dir);
    init_scratch_git_repo(&other_repo_dir);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"
base_branch = "main"

[repos]
sample-repo = "{repo}"
other-repo = "{other}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            other = other_repo_dir.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct AttachFakeHerdr {
        next_ws: usize,
        never_ready: bool,
        agents: BTreeMap<String, Value>,
        panes: BTreeMap<String, Value>,
        workspaces: BTreeMap<String, Value>,
        process_info: BTreeMap<String, Value>,
    }

    let sock_path = tmp.join("fake-herdr-attach.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state = Arc::new(Mutex::new(AttachFakeHerdr::default()));
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                let mut line = String::new();
                if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let resp = {
                    let mut guard = st.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "id": id,
                            "result": {
                                "type": "agent_list",
                                "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                            }
                        }),
                        "workspace.list" => json!({
                            "id": id,
                            "result": {
                                "type": "workspace_list",
                                "workspaces": guard.workspaces.values().cloned().collect::<Vec<_>>()
                            }
                        }),
                        "workspace.get" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("");
                            if let Some(ws) = guard.workspaces.get(ws_id).cloned() {
                                json!({ "id": id, "result": { "type": "workspace_info", "workspace": ws } })
                            } else {
                                json!({ "id": id, "error": { "code": "workspace_not_found", "message": "not found" } })
                            }
                        }
                        "pane.get" => {
                            let pid = params["pane_id"].as_str().unwrap_or("");
                            if let Some(pane) = guard.panes.get(pid).cloned() {
                                json!({ "id": id, "result": { "type": "pane_info", "pane": pane } })
                            } else {
                                json!({ "id": id, "error": { "code": "pane_not_found", "message": "pane does not exist" } })
                            }
                        }
                        "pane.process_info" => {
                            let pid = params["pane_id"].as_str().unwrap_or("");
                            if let Some(pinfo) = guard.process_info.get(pid).cloned() {
                                json!({ "id": id, "result": { "type": "pane_process_info", "process_info": pinfo } })
                            } else {
                                json!({ "id": id, "error": { "code": "unknown_method", "message": "no process info" } })
                            }
                        }
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("{ws_id}:t1");
                            let pane_id = format!("{ws_id}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_info = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": null
                            });
                            let pane_info = json!({
                                "pane_id": pane_id,
                                "workspace_id": ws_id,
                                "tab_id": tab_id,
                                "cwd": cwd,
                                "foreground_cwd": cwd,
                                "focused": false
                            });
                            guard.workspaces.insert(ws_id.clone(), ws_info.clone());
                            guard.panes.insert(pane_id.clone(), pane_info.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "workspace": ws_info,
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                    "root_pane": pane_info
                                }
                            })
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let cwd = guard
                                .panes
                                .get(&pane_id)
                                .and_then(|p| p["cwd"].as_str())
                                .unwrap_or("")
                                .to_string();
                            let never_ready = guard.never_ready;
                            if let Some(pane) = guard.panes.get_mut(&pane_id) {
                                pane["agent"] = json!(kind);
                                pane["agent_status"] =
                                    json!(if never_ready { "blocked" } else { "idle" });
                            }
                            let agent = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": if guard.never_ready { "blocked" } else { "idle" },
                                "pane_id": pane_id,
                                "tab_id": format!("{ws_id}:t1"),
                                "workspace_id": ws_id,
                                "cwd": cwd,
                                "interactive_ready": !guard.never_ready
                            });
                            guard.agents.insert(name, agent.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "agent": agent,
                                    "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                }
                            })
                        }
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            if let Some(agent) = guard.agents.get(target).cloned() {
                                json!({ "id": id, "result": { "agent": agent } })
                            } else {
                                json!({ "id": id, "error": { "code": "agent_not_found", "message": "not found" } })
                            }
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            json!({ "id": id, "result": { "agent": { "name": target, "agent_status": "working" } } })
                        }
                        _ => json!({ "id": id, "result": {} }),
                    }
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env("QM_DISPATCH_READY_TIMEOUT_MS", "80")
            .env("QM_DISPATCH_READY_BACKOFF_MS", "15")
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let mut _child_guards: Vec<ChildGuard> = Vec::new();

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"]).status.success() {
            return Err("init failed".to_string());
        }

        // 1. Clean baseline dispatch to compare shape against.
        let t_clean: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Clean baseline CLI task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_clean_id = t_clean["id"]
            .as_str()
            .ok_or("missing t_clean_id")?
            .to_string();
        let d_clean = run_cli(&[
            "dispatch",
            &t_clean_id,
            "--agent",
            "claude",
            "--model",
            "model-x",
            "--json",
        ]);
        if !d_clean.status.success() {
            return Err(format!(
                "clean dispatch failed: {}",
                String::from_utf8_lossy(&d_clean.stderr)
            ));
        }
        let clean_focus: Value =
            serde_json::from_slice(&run_cli(&["focus", &t_clean_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        let clean_events: Vec<Value> = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t_clean_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let clean_disp_ev = clean_events
            .iter()
            .find(|e| e["kind"] == "task.dispatched")
            .ok_or("missing clean task.dispatched")?;

        // 2. Simulated failed dispatch -> needs_me + dispatched: false -> attach recovery
        //    against a real armed child process -> focus --json now reports dispatched: true
        //    with exact clean-dispatch record shape.
        let t_fail: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Simulated failed dispatch task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_fail_id = t_fail["id"]
            .as_str()
            .ok_or("missing t_fail_id")?
            .to_string();
        state.lock().unwrap().never_ready = true;
        let fail_run = run_cli(&[
            "dispatch", &t_fail_id, "--agent", "claude", "--model", "model-x",
        ]);
        if fail_run.status.success() {
            return Err("simulated failed dispatch unexpectedly succeeded".to_string());
        }
        state.lock().unwrap().never_ready = false;

        let focus_before: Value =
            serde_json::from_slice(&run_cli(&["focus", &t_fail_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if focus_before["dispatched"] != false {
            return Err(format!(
                "expected dispatched=false after failed dispatch, got: {focus_before}"
            ));
        }

        // Spawn a real armed subprocess carrying QUARTERMASTER_TASK=<t_fail_id> so
        // SocketHerdrBackend's /proc/<pid>/environ check is exercised end-to-end.
        let armed_child = ChildGuard(
            Command::new("sleep")
                .arg("30")
                .env("QUARTERMASTER_TASK", &t_fail_id)
                .spawn()
                .map_err(|e| format!("spawn armed helper: {e}"))?,
        );
        let armed_pid = armed_child.0.id();
        _child_guards.push(armed_child);
        {
            let mut guard = state.lock().unwrap();
            let cwd = guard.panes["w2:p1"]["cwd"]
                .as_str()
                .unwrap_or("")
                .to_string();
            guard.process_info.insert(
                "w2:p1".to_string(),
                json!({
                    "pane_id": "w2:p1",
                    "shell_pid": armed_pid,
                    "foreground_process_group_id": armed_pid,
                    "foreground_processes": [{
                        "pid": armed_pid,
                        "name": "claude",
                        "cmdline": "claude --model model-x",
                        "argv": ["claude", "--model", "model-x"],
                        "cwd": cwd
                    }]
                }),
            );
        }

        let attach_fail = run_cli(&["dispatch", &t_fail_id, "--attach", "w2:p1", "--json"]);
        if !attach_fail.status.success() {
            return Err(format!(
                "dispatch --attach after failed dispatch failed: {}",
                String::from_utf8_lossy(&attach_fail.stderr)
            ));
        }
        let attach_fail_json: Value =
            serde_json::from_slice(&attach_fail.stdout).map_err(|e| e.to_string())?;
        if attach_fail_json["attached"] != true
            || attach_fail_json["claim_fencing"] != 2
            || attach_fail_json["pane_id"] != "w2:p1"
            || attach_fail_json["model"] != "model-x"
        {
            return Err(format!("unexpected attach json: {attach_fail_json}"));
        }
        #[cfg(target_os = "linux")]
        if attach_fail_json["fence"]["status"] != "armed"
            || attach_fail_json["fence"]["armed"] != true
        {
            return Err(format!(
                "expected verified armed fence on Linux: {attach_fail_json}"
            ));
        }

        let focus_after: Value =
            serde_json::from_slice(&run_cli(&["focus", &t_fail_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if focus_after["dispatched"] != true
            || focus_after["dispatch"]["pane_id"] != "w2:p1"
            || focus_after["dispatch"]["workspace_id"] != "w2"
            || focus_after["dispatch"]["claim_fencing"] != 2
        {
            return Err(format!(
                "focus --json did not report attached dispatch: {focus_after}"
            ));
        }
        let clean_disp_keys: BTreeSet<&str> = clean_focus["dispatch"]
            .as_object()
            .ok_or("clean dispatch object")?
            .keys()
            .map(String::as_str)
            .collect();
        let attach_disp_keys: BTreeSet<&str> = focus_after["dispatch"]
            .as_object()
            .ok_or("attach dispatch object")?
            .keys()
            .map(String::as_str)
            .collect();
        if clean_disp_keys != attach_disp_keys {
            return Err(format!(
                "dispatch record shape mismatch: clean={clean_disp_keys:?} attach={attach_disp_keys:?}"
            ));
        }

        let fail_events: Vec<Value> = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t_fail_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let attach_disp_ev = fail_events
            .iter()
            .find(|e| e["kind"] == "task.dispatched")
            .ok_or("missing attached task.dispatched")?;
        let clean_ev_keys: BTreeSet<&str> = clean_disp_ev["payload"]
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        let attach_ev_keys: BTreeSet<&str> = attach_disp_ev["payload"]
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        if clean_ev_keys != attach_ev_keys {
            return Err(format!(
                "task.dispatched payload keys mismatch: clean={clean_ev_keys:?} attach={attach_ev_keys:?}"
            ));
        }

        // 3. Bare manual claim recovery on an already-running pane WITHOUT QUARTERMASTER_TASK
        //    (and with a worker-created neutral `tj/manual-recovery` branch inside the worktree):
        //    preserves claim fencing=1, records unarmed fence explicitly in output & task record.
        let t_manual: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Manual recovery task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_manual_id = t_manual["id"]
            .as_str()
            .ok_or("missing t_manual_id")?
            .to_string();
        if !run_cli(&["claim", &t_manual_id, "--actor", "claude"])
            .status
            .success()
        {
            return Err("manual claim failed".to_string());
        }
        let manual_wt = qm_herdr::prepare_task_worktree(
            &repo_dir,
            &wt_root,
            "tj/",
            "main",
            &t_manual_id,
            "Manual recovery task",
        )
        .map_err(|e| e.to_string())?;
        // Switch the worktree onto a neutral `tj/` PR branch (matching real personal-repo workflow).
        let co = Command::new("git")
            .arg("-C")
            .arg(&manual_wt.path)
            .args(["checkout", "-b", "tj/manual-recovery"])
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .map_err(|e| e.to_string())?;
        if !co.status.success() {
            return Err(format!(
                "git checkout failed: {}",
                String::from_utf8_lossy(&co.stderr)
            ));
        }

        let unarmed_child = ChildGuard(
            Command::new("sleep")
                .arg("30")
                .env_remove("QUARTERMASTER_TASK")
                .spawn()
                .map_err(|e| format!("spawn unarmed helper: {e}"))?,
        );
        let unarmed_pid = unarmed_child.0.id();
        _child_guards.push(unarmed_child);
        {
            let mut guard = state.lock().unwrap();
            let wt_str = manual_wt.path.to_string_lossy().to_string();
            guard.workspaces.insert(
                "w5".to_string(),
                json!({
                    "workspace_id": "w5",
                    "label": t_manual_id,
                    "focused": false,
                    "pane_count": 1,
                    "tab_count": 1,
                    "active_tab_id": "w5:t1",
                    "worktree": null
                }),
            );
            guard.panes.insert(
                "w5:p1".to_string(),
                json!({
                    "pane_id": "w5:p1",
                    "workspace_id": "w5",
                    "tab_id": "w5:t1",
                    "agent": "claude",
                    "agent_status": "working",
                    "cwd": wt_str,
                    "foreground_cwd": wt_str,
                    "focused": false
                }),
            );
            guard.process_info.insert(
                "w5:p1".to_string(),
                json!({
                    "pane_id": "w5:p1",
                    "shell_pid": unarmed_pid,
                    "foreground_process_group_id": unarmed_pid,
                    "foreground_processes": [{
                        "pid": unarmed_pid,
                        "name": "claude",
                        "cmdline": "claude",
                        "argv": ["claude"],
                        "cwd": wt_str
                    }]
                }),
            );
        }

        let manual_attach = run_cli(&["dispatch", &t_manual_id, "--attach", "w5:p1"]);
        if !manual_attach.status.success() {
            return Err(format!(
                "manual attach failed: {}",
                String::from_utf8_lossy(&manual_attach.stderr)
            ));
        }
        let manual_stdout = String::from_utf8_lossy(&manual_attach.stdout);
        if !manual_stdout.contains("Attached")
            || !manual_stdout.contains("WARNING:")
            || !manual_stdout.contains("QUARTERMASTER_TASK could not be armed")
        {
            return Err(format!(
                "expected explicit unarmed fence warning in attach output, got:\n{manual_stdout}"
            ));
        }

        let manual_focus: Value =
            serde_json::from_slice(&run_cli(&["focus", &t_manual_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if manual_focus["dispatched"] != true
            || manual_focus["dispatch"]["pane_id"] != "w5:p1"
            || manual_focus["dispatch"]["claim_fencing"] != 1
            || manual_focus["dispatch"]["branch"] != "tj/manual-recovery"
        {
            return Err(format!("unexpected manual focus json: {manual_focus}"));
        }

        let manual_detail: Value =
            serde_json::from_slice(&run_cli(&["task", &t_manual_id, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if manual_detail["latest_dispatch"]["pane_id"] != "w5:p1" {
            return Err(format!(
                "missing latest_dispatch pane w5:p1 on task record: {manual_detail}"
            ));
        }
        if manual_detail["notes"]
            .as_array()
            .is_some_and(|notes| !notes.is_empty())
        {
            return Err(format!(
                "operational attach record leaked into task notes: {manual_detail}"
            ));
        }
        let manual_events: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t_manual_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let has_unarmed_event = manual_events.as_array().is_some_and(|evs| {
            evs.iter().any(|e| {
                e["kind"] == "task.dispatch_attached"
                    && e["payload"]["fence_state"] == "unarmed"
                    && e["payload"]["fence_detail"]
                        .as_str()
                        .is_some_and(|d| d.contains("QUARTERMASTER_TASK could not be armed"))
            })
        });
        if !has_unarmed_event {
            return Err(format!(
                "missing explicit unarmed fence event on task record: {manual_events}"
            ));
        }

        // 4. Refusals: missing pane and mismatched worktree (different task's worktree
        //    AND different repository) both refuse cleanly with non-zero exit.
        let t_refuse: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Refusal CLI task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_refuse_id = t_refuse["id"]
            .as_str()
            .ok_or("missing t_refuse_id")?
            .to_string();

        let missing_out = run_cli(&["dispatch", &t_refuse_id, "--attach", "w404:p1"]);
        if missing_out.status.success() {
            return Err("attach to missing pane unexpectedly succeeded".to_string());
        }
        let missing_err = String::from_utf8_lossy(&missing_out.stderr);
        if !missing_err.contains("does not exist") {
            return Err(format!(
                "expected clear missing-pane error, got: {missing_err}"
            ));
        }

        // Pane pointing at a different task's git worktree.
        let other_task_wt = qm_herdr::prepare_task_worktree(
            &repo_dir,
            &wt_root,
            "tj/",
            "main",
            "t-other9",
            "Different task worktree",
        )
        .map_err(|e| e.to_string())?;
        {
            let mut guard = state.lock().unwrap();
            let other_str = other_task_wt.path.to_string_lossy().to_string();
            guard.panes.insert(
                "w8:p1".to_string(),
                json!({
                    "pane_id": "w8:p1",
                    "workspace_id": "w8",
                    "tab_id": "w8:t1",
                    "agent": "claude",
                    "cwd": other_str,
                    "foreground_cwd": other_str,
                    "focused": false
                }),
            );
        }
        let mismatch_out = run_cli(&["dispatch", &t_refuse_id, "--attach", "w8:p1"]);
        if mismatch_out.status.success() {
            return Err("attach to different task worktree unexpectedly succeeded".to_string());
        }
        let mismatch_err = String::from_utf8_lossy(&mismatch_out.stderr);
        if !mismatch_err.contains("t-other9") {
            return Err(format!(
                "expected foreign task ID mismatch error, got: {mismatch_err}"
            ));
        }

        // Pane pointing at a completely different git repository.
        {
            let mut guard = state.lock().unwrap();
            let other_repo_str = other_repo_dir.to_string_lossy().to_string();
            guard.panes.insert(
                "w9:p1".to_string(),
                json!({
                    "pane_id": "w9:p1",
                    "workspace_id": "w9",
                    "tab_id": "w9:t1",
                    "agent": "claude",
                    "cwd": other_repo_str,
                    "foreground_cwd": other_repo_str,
                    "focused": false
                }),
            );
        }
        let repo_mismatch = run_cli(&["dispatch", &t_refuse_id, "--attach", "w9:p1"]);
        if repo_mismatch.status.success() {
            return Err("attach to different git repo unexpectedly succeeded".to_string());
        }
        let repo_err = String::from_utf8_lossy(&repo_mismatch.stderr);
        if !repo_err.contains("different git repository") {
            return Err(format!("expected repo mismatch error, got: {repo_err}"));
        }

        Ok(())
    })();

    drop(_child_guards);
    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("dispatch_attach_recovery_end_to_end_via_cli failed: {msg}");
    }
}

#[test]
fn cleanup_cli_validates_target_flags_without_connecting() {
    let neither = Command::new(bin_path())
        .args(["cleanup"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .output()
        .expect("spawn quartermaster-rs");
    assert!(!neither.status.success());
    assert!(
        String::from_utf8_lossy(&neither.stderr).contains("requires either <task-id> or --sweep")
    );

    let both = Command::new(bin_path())
        .args(["cleanup", "t-123456", "--sweep"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .output()
        .expect("spawn quartermaster-rs");
    assert!(!both.status.success());
    assert!(String::from_utf8_lossy(&both.stderr).contains("not both"));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cleanup_end_to_end_via_cli_covers_post_close_rails_retry_idempotency_and_sweep() {
    let Some((host, user)) = scratch_socket_or_skip(
        "cleanup_end_to_end_via_cli_covers_post_close_rails_retry_idempotency_and_sweep",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!("skipping cleanup_end_to_end_via_cli: cannot connect to {host}");
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("cleanup-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    fs::create_dir_all(&repo_dir).unwrap();

    let run_git = |cwd: &Path, args: &[&str]| {
        let out = Command::new("git")
            .arg("-C")
            .arg(cwd)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git -C {} {args:?} failed: {}",
            cwd.display(),
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run_git(&repo_dir, &["init", "-b", "main"]);
    run_git(&repo_dir, &["config", "user.email", "test@example.com"]);
    run_git(&repo_dir, &["config", "user.name", "Test User"]);
    fs::write(repo_dir.join("README.md"), "hello\n").unwrap();
    run_git(&repo_dir, &["add", "README.md"]);
    run_git(&repo_dir, &["commit", "-m", "initial"]);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            "worker_agent = \"claude\"\nbase_branch = \"main\"\nbranch_prefix = \"tj/\"\n\n[repos]\nsample-repo = \"{}\"\n",
            repo_dir.display()
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct CleanupHerdrState {
        next_ws: usize,
        workspaces: Vec<Value>,
        panes: Vec<Value>,
        agents: BTreeMap<String, Value>,
        closed_workspaces: Vec<String>,
        closed_panes: Vec<String>,
        fail_all: bool,
    }

    let state = Arc::new(Mutex::new(CleanupHerdrState::default()));
    let sock_path = tmp.join("herdr.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let state = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("");
                let params = &req["params"];

                let resp = {
                    let mut guard = state.lock().unwrap();
                    if guard.fail_all {
                        json!({
                            "id": id,
                            "error": { "code": "server_unavailable", "message": "herdr temporarily down" }
                        })
                    } else {
                        match method {
                            "agent.list" => json!({
                                "id": id,
                                "result": {
                                    "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                                }
                            }),
                            "agent.get" => {
                                let target = params["target"].as_str().unwrap_or("");
                                if let Some(a) = guard.agents.values().find(|a| {
                                    a["name"].as_str() == Some(target)
                                        || a["pane_id"].as_str() == Some(target)
                                }) {
                                    json!({ "id": id, "result": { "agent": a.clone() } })
                                } else {
                                    json!({
                                        "id": id,
                                        "error": { "code": "agent_not_found", "message": "not found" }
                                    })
                                }
                            }
                            "workspace.list" => json!({
                                "id": id,
                                "result": { "workspaces": guard.workspaces.clone() }
                            }),
                            "workspace.get" => {
                                let ws_id = params["workspace_id"].as_str().unwrap_or("");
                                if let Some(ws) = guard
                                    .workspaces
                                    .iter()
                                    .find(|w| w["workspace_id"].as_str() == Some(ws_id))
                                {
                                    json!({ "id": id, "result": { "workspace": ws.clone() } })
                                } else {
                                    json!({
                                        "id": id,
                                        "error": { "code": "workspace_not_found", "message": "not found" }
                                    })
                                }
                            }
                            "workspace.create" => {
                                guard.next_ws += 1;
                                let ws_id = format!("w{}", guard.next_ws);
                                let tab_id = format!("{ws_id}:t1");
                                let pane_id = format!("{ws_id}:p1");
                                let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                                let label = params["label"].as_str().unwrap_or("").to_string();
                                let ws_val = json!({
                                    "workspace_id": ws_id,
                                    "label": label,
                                    "focused": false,
                                    "pane_count": 1,
                                    "tab_count": 1,
                                    "active_tab_id": tab_id,
                                    "worktree": {
                                        "repo_key": "sample-repo",
                                        "repo_name": "sample-repo",
                                        "repo_root": cwd,
                                        "checkout_path": cwd,
                                        "is_linked_worktree": true,
                                    }
                                });
                                let pane_val = json!({
                                    "pane_id": pane_id,
                                    "workspace_id": ws_id,
                                    "tab_id": tab_id,
                                    "cwd": cwd,
                                    "focused": false
                                });
                                guard.workspaces.push(ws_val.clone());
                                guard.panes.push(pane_val.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "workspace": ws_val,
                                        "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                        "root_pane": pane_val
                                    }
                                })
                            }
                            "pane.list" => {
                                let ws_filter = params["workspace_id"].as_str();
                                if let Some(ws_id) = ws_filter {
                                    if !guard
                                        .workspaces
                                        .iter()
                                        .any(|w| w["workspace_id"].as_str() == Some(ws_id))
                                    {
                                        json!({
                                            "id": id,
                                            "error": { "code": "workspace_not_found", "message": "not found" }
                                        })
                                    } else {
                                        let panes: Vec<Value> = guard
                                            .panes
                                            .iter()
                                            .filter(|p| p["workspace_id"].as_str() == Some(ws_id))
                                            .cloned()
                                            .collect();
                                        json!({ "id": id, "result": { "panes": panes } })
                                    }
                                } else {
                                    json!({ "id": id, "result": { "panes": guard.panes.clone() } })
                                }
                            }
                            "agent.start" => {
                                let name = params["name"].as_str().unwrap_or("").to_string();
                                let kind = params["kind"].as_str().unwrap_or("").to_string();
                                let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                                let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                                let agent_val = json!({
                                    "name": name,
                                    "agent": kind,
                                    "agent_status": "idle",
                                    "pane_id": pane_id,
                                    "tab_id": format!("{ws_id}:t1"),
                                    "workspace_id": ws_id,
                                    "interactive_ready": true
                                });
                                guard.agents.insert(name, agent_val.clone());
                                json!({
                                    "id": id,
                                    "result": { "agent": agent_val, "argv": [] }
                                })
                            }
                            "agent.prompt" => {
                                let target = params["target"].as_str().unwrap_or("");
                                if let Some(a) = guard.agents.get_mut(target) {
                                    a["agent_status"] = json!("working");
                                    json!({ "id": id, "result": { "agent": a.clone() } })
                                } else {
                                    json!({ "id": id, "result": { "agent": { "name": target, "agent_status": "working" } } })
                                }
                            }
                            "workspace.close" => {
                                let ws_id =
                                    params["workspace_id"].as_str().unwrap_or("").to_string();
                                let before = guard.workspaces.len();
                                guard
                                    .workspaces
                                    .retain(|w| w["workspace_id"].as_str() != Some(ws_id.as_str()));
                                if guard.workspaces.len() == before {
                                    json!({
                                        "id": id,
                                        "error": { "code": "workspace_not_found", "message": "already gone" }
                                    })
                                } else {
                                    guard.panes.retain(|p| {
                                        p["workspace_id"].as_str() != Some(ws_id.as_str())
                                    });
                                    guard.agents.retain(|_, a| {
                                        a["workspace_id"].as_str() != Some(ws_id.as_str())
                                    });
                                    guard.closed_workspaces.push(ws_id);
                                    json!({ "id": id, "result": {} })
                                }
                            }
                            "pane.close" => {
                                let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                                let before = guard.panes.len();
                                guard
                                    .panes
                                    .retain(|p| p["pane_id"].as_str() != Some(pane_id.as_str()));
                                if guard.panes.len() == before {
                                    json!({
                                        "id": id,
                                        "error": { "code": "pane_not_found", "message": "already gone" }
                                    })
                                } else {
                                    guard.agents.retain(|_, a| {
                                        a["pane_id"].as_str() != Some(pane_id.as_str())
                                    });
                                    guard.closed_panes.push(pane_id);
                                    json!({ "id": id, "result": {} })
                                }
                            }
                            "tab.rename" | "agent.focus" | "pane.focus" | "workspace.focus" => {
                                json!({ "id": id, "result": {} })
                            }
                            _ => json!({
                                "id": id,
                                "error": { "code": "unknown_method", "message": "unsupported" }
                            }),
                        }
                    }
                };
                let mut bytes = serde_json::to_vec(&resp).unwrap();
                bytes.push(b'\n');
                let _ = w.write_all(&bytes).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        // Init schema.
        let init = run_cli(&["init", "--json"]);
        if !init.status.success() {
            return Err(format!(
                "init failed: {}",
                String::from_utf8_lossy(&init.stderr)
            ));
        }

        // Helper to create + dispatch a task.
        let create_and_dispatch =
            |title: &str, acceptance: &str| -> Result<(String, Value), String> {
                let created_out = run_cli(&[
                    "create",
                    title,
                    "--repo",
                    "sample-repo",
                    "--acceptance",
                    acceptance,
                    "--json",
                ]);
                if !created_out.status.success() {
                    return Err(format!(
                        "create failed: {}",
                        String::from_utf8_lossy(&created_out.stderr)
                    ));
                }
                let created: Value =
                    serde_json::from_slice(&created_out.stdout).map_err(|e| e.to_string())?;
                let id = created["id"].as_str().ok_or("missing task id")?.to_string();

                let disp_out = run_cli(&["dispatch", &id, "--agent", "claude", "--json"]);
                if !disp_out.status.success() {
                    return Err(format!(
                        "dispatch failed: {}",
                        String::from_utf8_lossy(&disp_out.stderr)
                    ));
                }
                let disp: Value =
                    serde_json::from_slice(&disp_out.stdout).map_err(|e| e.to_string())?;
                Ok((id, disp))
            };

        // -----------------------------------------------------------------
        // 1. Clean merged worktree + verified close (`close --eval`):
        //    automatically closes exclusive workspace, removes worktree,
        //    deletes branch, preserves store task/notes/events/verdict/dispatch,
        //    and a second `cleanup <id>` is a clean no-op!
        // -----------------------------------------------------------------
        let (t_clean, d_clean) = create_and_dispatch("Clean merged task", "- Ships cleanly")?;
        let clean_wt = PathBuf::from(d_clean["worktree_path"].as_str().unwrap());
        let clean_ws = d_clean["workspace_id"].as_str().unwrap().to_string();
        let clean_branch = d_clean["branch"].as_str().unwrap().to_string();
        let clean_disp_evt = d_clean["event_id"].as_str().unwrap().to_string();

        // Non-closed task refused by standalone cleanup.
        let open_cleanup = run_cli(&["cleanup", &t_clean]);
        if open_cleanup.status.success() {
            return Err("cleanup on non-closed task unexpectedly succeeded".to_string());
        }

        // Commit on branch & merge to main, then stop the worker agent.
        fs::write(clean_wt.join("shipped.txt"), "ok\n").unwrap();
        run_git(&clean_wt, &["add", "shipped.txt"]);
        run_git(&clean_wt, &["commit", "-m", "ship feature"]);
        run_git(
            &repo_dir,
            &["merge", "--no-ff", &clean_branch, "-m", "merge clean"],
        );
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_clean);
        }

        let eval_pass = tmp.join("eval-pass.json");
        fs::write(
            &eval_pass,
            r#"{"criteria":[{"criterion":"Ships cleanly","status":"passed","evidence":"merged","source":"git"}]}"#,
        )
        .unwrap();
        let close_clean = run_cli(&[
            "close",
            &t_clean,
            "--eval",
            eval_pass.to_str().unwrap(),
            "--actor",
            "verifier",
            "--json",
        ]);
        if !close_clean.status.success() {
            return Err(format!(
                "verified close failed: {}",
                String::from_utf8_lossy(&close_clean.stderr)
            ));
        }
        let close_clean_json: Value =
            serde_json::from_slice(&close_clean.stdout).map_err(|e| e.to_string())?;
        if close_clean_json["closed"] != true
            || close_clean_json["verdict"]["kind"] != "verified"
            || close_clean_json["cleanup"]["outcome"] != "cleaned"
            || close_clean_json["cleanup"]["herdr"][0]["action"] != "workspace_closed"
            || close_clean_json["cleanup"]["worktree"]["action"] != "removed"
            || close_clean_json["cleanup"]["branch"]["action"] != "deleted"
        {
            return Err(format!("unexpected clean close json: {close_clean_json}"));
        }
        if clean_wt.exists() {
            return Err("clean merged worktree was not removed".to_string());
        }
        if !state.lock().unwrap().closed_workspaces.contains(&clean_ws) {
            return Err("exclusive workspace was not closed".to_string());
        }

        // Verify store record, verdict, and dispatch record remain intact.
        let clean_detail: Value =
            serde_json::from_slice(&run_cli(&["task", &t_clean, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if clean_detail["status"] != "closed"
            || clean_detail["close_verdict"]["kind"] != "verified"
            || clean_detail["latest_dispatch"]["event_id"] != clean_disp_evt
        {
            return Err(format!("store record altered by cleanup: {clean_detail}"));
        }
        let notes_before_noop = clean_detail["total_notes"].as_i64().unwrap_or(0);

        // Second cleanup run is a clean idempotent no-op (no duplicate notes, no extra close calls).
        let closed_ws_before = state.lock().unwrap().closed_workspaces.len();
        let second_clean = run_cli(&["cleanup", &t_clean, "--json"]);
        if !second_clean.status.success() {
            return Err(format!(
                "second cleanup failed: {}",
                String::from_utf8_lossy(&second_clean.stderr)
            ));
        }
        let second_json: Value =
            serde_json::from_slice(&second_clean.stdout).map_err(|e| e.to_string())?;
        if second_json["noop"] != true || second_json["outcome"] != "already_clean" {
            return Err(format!(
                "expected idempotent noop on second run: {second_json}"
            ));
        }
        if state.lock().unwrap().closed_workspaces.len() != closed_ws_before {
            return Err("second cleanup unexpectedly re-closed workspace".to_string());
        }
        let clean_detail_after: Value =
            serde_json::from_slice(&run_cli(&["task", &t_clean, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if clean_detail_after["total_notes"].as_i64().unwrap_or(0) != notes_before_noop {
            return Err("idempotent second cleanup appended duplicate notes".to_string());
        }

        // -----------------------------------------------------------------
        // 2. Live worker rail + attested close (`close --attest`):
        //    live worker skips pane/workspace AND worktree, records reason;
        //    once worker exits, standalone `cleanup <id>` cleans it up.
        // -----------------------------------------------------------------
        let (t_live, d_live) = create_and_dispatch("Live worker task", "- Verified live")?;
        let live_wt = PathBuf::from(d_live["worktree_path"].as_str().unwrap());
        let live_ws = d_live["workspace_id"].as_str().unwrap().to_string();

        // Mark unverifiable first, then attest close while worker is STILL LIVE ("working").
        let eval_unv = tmp.join("eval-unv.json");
        fs::write(
            &eval_unv,
            r#"{"criteria":[{"criterion":"Verified live","status":"blocked","blocked_by":"needs operator"}]}"#,
        )
        .unwrap();
        let unv_res = run_cli(&[
            "close",
            &t_live,
            "--eval",
            eval_unv.to_str().unwrap(),
            "--actor",
            "verifier",
            "--json",
        ]);
        if unv_res.status.success() {
            return Err("unverifiable close should exit non-zero".to_string());
        }

        let att_file = tmp.join("att.json");
        fs::write(
            &att_file,
            r#"{"criteria":[{"criterion":"Verified live","evidence":"observed","source":"operator"}]}"#,
        )
        .unwrap();
        let att_close = run_cli(&[
            "close",
            &t_live,
            "--attest",
            att_file.to_str().unwrap(),
            "--actor",
            "tj",
            "--reason",
            "attested live",
            "--json",
        ]);
        if !att_close.status.success() {
            return Err(format!(
                "attested close failed: {}",
                String::from_utf8_lossy(&att_close.stderr)
            ));
        }
        let att_json: Value =
            serde_json::from_slice(&att_close.stdout).map_err(|e| e.to_string())?;
        if att_json["closed"] != true
            || att_json["verdict"]["kind"] != "attested"
            || att_json["cleanup"]["outcome"] != "skipped_live_worker"
            || att_json["cleanup"]["herdr"][0]["action"] != "skipped_live_worker"
            || att_json["cleanup"]["worktree"]["action"] != "skipped_live_worker"
        {
            return Err(format!(
                "expected live-worker skip on attested close: {att_json}"
            ));
        }
        if !live_wt.exists() {
            return Err("worktree removed while worker was live!".to_string());
        }
        if state.lock().unwrap().closed_workspaces.contains(&live_ws) {
            return Err("workspace closed while worker was live!".to_string());
        }

        // Worker exits -> standalone `cleanup` now completes teardown.
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_live);
        }
        let live_retry = run_cli(&["cleanup", &t_live, "--json"]);
        if !live_retry.status.success() {
            return Err(format!(
                "cleanup after worker exit failed: {}",
                String::from_utf8_lossy(&live_retry.stderr)
            ));
        }
        let live_retry_json: Value =
            serde_json::from_slice(&live_retry.stdout).map_err(|e| e.to_string())?;
        if live_retry_json["outcome"] != "cleaned" || live_wt.exists() {
            return Err(format!(
                "expected cleaned after worker exited: {live_retry_json}"
            ));
        }

        // -----------------------------------------------------------------
        // 3. Dirty worktree + operator close (`close --by-operator`):
        //    workspace closes, dirty worktree & branch preserved in place,
        //    note/event record path & dirty reason.
        // -----------------------------------------------------------------
        let (t_dirty, d_dirty) = create_and_dispatch("Dirty worktree task", "- Done")?;
        let dirty_wt = PathBuf::from(d_dirty["worktree_path"].as_str().unwrap());
        let dirty_ws = d_dirty["workspace_id"].as_str().unwrap().to_string();
        fs::write(dirty_wt.join("untracked-notes.txt"), "do not delete\n").unwrap();
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_dirty);
        }

        let op_dirty = run_cli(&[
            "close",
            &t_dirty,
            "--by-operator",
            "--reason",
            "closing with wip",
            "--actor",
            "tj",
            "--json",
        ]);
        if !op_dirty.status.success() {
            return Err(format!(
                "operator close failed: {}",
                String::from_utf8_lossy(&op_dirty.stderr)
            ));
        }
        let op_dirty_json: Value =
            serde_json::from_slice(&op_dirty.stdout).map_err(|e| e.to_string())?;
        if op_dirty_json["closed"] != true
            || op_dirty_json["cleanup"]["outcome"] != "preserved"
            || op_dirty_json["cleanup"]["herdr"][0]["action"] != "workspace_closed"
            || op_dirty_json["cleanup"]["worktree"]["action"] != "preserved"
            || op_dirty_json["cleanup"]["worktree"]["preserve_reason"] != "dirty"
            || op_dirty_json["cleanup"]["branch"]["action"] != "preserved"
        {
            return Err(format!("unexpected dirty close json: {op_dirty_json}"));
        }
        if !dirty_wt.exists() || !state.lock().unwrap().closed_workspaces.contains(&dirty_ws) {
            return Err("dirty worktree must be preserved while workspace closes".to_string());
        }

        let dirty_detail: Value =
            serde_json::from_slice(&run_cli(&["task", &t_dirty, "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if dirty_detail["latest_cleanup"]["outcome"] != "preserved"
            || dirty_detail["latest_cleanup"]["fingerprint"]["worktree"]["preserve_reason"]
                != "dirty"
            || dirty_detail["latest_cleanup"]["fingerprint"]["worktree"]["path"]
                != dirty_wt.to_str().unwrap()
        {
            return Err(format!(
                "missing latest_cleanup preserved dirty projection: {dirty_detail}"
            ));
        }
        if dirty_detail["notes"].as_array().is_some_and(|notes| {
            notes.iter().any(|n| {
                n["body"]
                    .as_str()
                    .is_some_and(|b| b.starts_with("CLEANUP:"))
            })
        }) {
            return Err(format!(
                "operational CLEANUP record leaked into task notes: {dirty_detail}"
            ));
        }

        // -----------------------------------------------------------------
        // 4. Unmerged branch + shared workspace:
        //    only the task's pane closes (shared workspace stays open!),
        //    unmerged worktree & branch are preserved.
        // -----------------------------------------------------------------
        let (t_unm, d_unm) = create_and_dispatch("Unmerged shared task", "- Done")?;
        let unm_wt = PathBuf::from(d_unm["worktree_path"].as_str().unwrap());
        let unm_ws = d_unm["workspace_id"].as_str().unwrap().to_string();
        let unm_pane = d_unm["pane_id"].as_str().unwrap().to_string();
        fs::write(unm_wt.join("unmerged.rs"), "// wip\n").unwrap();
        run_git(&unm_wt, &["add", "unmerged.rs"]);
        run_git(&unm_wt, &["commit", "-m", "unmerged commit"]);
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_unm);
            // Add a second pane belonging to another task/session in the same workspace.
            g.panes.push(json!({
                "pane_id": format!("{unm_ws}:p2"),
                "workspace_id": unm_ws,
                "tab_id": format!("{unm_ws}:t2"),
                "cwd": repo_dir.to_string_lossy()
            }));
        }

        let op_unm = run_cli(&[
            "close",
            &t_unm,
            "--by-operator",
            "--reason",
            "closing unmerged",
            "--actor",
            "tj",
            "--json",
        ]);
        if !op_unm.status.success() {
            return Err(format!(
                "operator close unmerged failed: {}",
                String::from_utf8_lossy(&op_unm.stderr)
            ));
        }
        let op_unm_json: Value =
            serde_json::from_slice(&op_unm.stdout).map_err(|e| e.to_string())?;
        if op_unm_json["cleanup"]["herdr"][0]["action"] != "pane_closed"
            || op_unm_json["cleanup"]["herdr"][0]["shared_workspace"] != true
            || op_unm_json["cleanup"]["worktree"]["action"] != "preserved"
            || op_unm_json["cleanup"]["worktree"]["preserve_reason"] != "unmerged"
            || op_unm_json["cleanup"]["branch"]["action"] != "preserved"
        {
            return Err(format!(
                "unexpected unmerged+shared close json: {op_unm_json}"
            ));
        }
        if !unm_wt.exists() {
            return Err("unmerged worktree must be preserved".to_string());
        }
        {
            let g = state.lock().unwrap();
            if g.closed_workspaces.contains(&unm_ws) {
                return Err("shared workspace must NEVER be closed".to_string());
            }
            if !g.closed_panes.contains(&unm_pane) {
                return Err("task pane in shared workspace should have been closed".to_string());
            }
        }

        // -----------------------------------------------------------------
        // 5. Cleanup failure leaves close standing + retryable + sweep dry-run & apply:
        //    simulate Herdr unavailable during close -> close STILL succeeds (exit 0),
        //    failure recorded; then Herdr recovers -> `--sweep --dry-run` lists it
        //    without mutating, and `--sweep` cleans it!
        // -----------------------------------------------------------------
        let (t_fail, d_fail) = create_and_dispatch("Retryable cleanup task", "- Done")?;
        let fail_wt = PathBuf::from(d_fail["worktree_path"].as_str().unwrap());
        let fail_ws = d_fail["workspace_id"].as_str().unwrap().to_string();
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_fail);
            g.fail_all = true;
        }

        let op_fail = run_cli(&[
            "close",
            &t_fail,
            "--by-operator",
            "--reason",
            "close while herdr down",
            "--actor",
            "tj",
            "--json",
        ]);
        if !op_fail.status.success() {
            return Err(format!(
                "cleanup failure MUST NOT fail close: {}",
                String::from_utf8_lossy(&op_fail.stderr)
            ));
        }
        let op_fail_json: Value =
            serde_json::from_slice(&op_fail.stdout).map_err(|e| e.to_string())?;
        if op_fail_json["closed"] != true
            || op_fail_json["status"] != "closed"
            || op_fail_json["cleanup"]["outcome"] != "failed"
            || op_fail_json["cleanup"]["herdr"][0]["action"] != "failed"
        {
            return Err(format!(
                "expected close standing with recorded cleanup failure: {op_fail_json}"
            ));
        }
        if !fail_wt.exists() {
            return Err("worktree should remain untouched while Herdr liveness failed".to_string());
        }

        // Bring Herdr back online.
        {
            let mut g = state.lock().unwrap();
            g.fail_all = false;
        }

        // `--sweep --dry-run` reports candidates (t_fail, t_dirty, t_unm) WITHOUT mutating anything!
        let dry_sweep_out = run_cli(&["cleanup", "--sweep", "--dry-run", "--json"]);
        if !dry_sweep_out.status.success() {
            return Err(format!(
                "sweep dry-run failed: {}",
                String::from_utf8_lossy(&dry_sweep_out.stderr)
            ));
        }
        let dry_sweep: Value =
            serde_json::from_slice(&dry_sweep_out.stdout).map_err(|e| e.to_string())?;
        if dry_sweep["dry_run"] != true {
            return Err(format!("expected dry_run=true: {dry_sweep}"));
        }
        let dry_tasks = dry_sweep["tasks"].as_array().ok_or("missing sweep tasks")?;
        let t_fail_dry = dry_tasks
            .iter()
            .find(|t| t["task_id"] == t_fail)
            .ok_or_else(|| format!("t_fail missing from sweep dry-run: {dry_sweep}"))?;
        if t_fail_dry["herdr"][0]["action"] != "would_close_workspace"
            || t_fail_dry["worktree"]["action"] != "would_remove"
            || t_fail_dry["branch"]["action"] != "would_delete"
        {
            return Err(format!(
                "unexpected dry-run preview for t_fail: {t_fail_dry}"
            ));
        }
        // Clean tasks (t_clean, t_live) must NOT be listed as candidates needing cleanup.
        if dry_tasks
            .iter()
            .any(|t| t["task_id"] == t_clean || t["task_id"] == t_live)
        {
            return Err(format!(
                "already-clean tasks should not appear as sweep candidates: {dry_sweep}"
            ));
        }
        if !fail_wt.exists() || state.lock().unwrap().closed_workspaces.contains(&fail_ws) {
            return Err("sweep --dry-run mutated Herdr or worktree!".to_string());
        }

        // Live `--sweep` cleans t_fail while continuing to preserve t_dirty and t_unm!
        let live_sweep_out = run_cli(&["cleanup", "--sweep", "--json"]);
        if !live_sweep_out.status.success() {
            return Err(format!(
                "live sweep failed: {}",
                String::from_utf8_lossy(&live_sweep_out.stderr)
            ));
        }
        let live_sweep: Value =
            serde_json::from_slice(&live_sweep_out.stdout).map_err(|e| e.to_string())?;
        if live_sweep["cleaned"].as_u64().unwrap_or(0) != 1
            || live_sweep["preserved"].as_u64().unwrap_or(0) != 2
            || live_sweep["failed"].as_u64().unwrap_or(0) != 0
        {
            return Err(format!("unexpected live sweep counts: {live_sweep}"));
        }
        if fail_wt.exists() || !state.lock().unwrap().closed_workspaces.contains(&fail_ws) {
            return Err("live sweep did not clean t_fail".to_string());
        }
        if !dirty_wt.exists() || !unm_wt.exists() {
            return Err("live sweep deleted preserved dirty/unmerged worktrees!".to_string());
        }

        // -----------------------------------------------------------------
        // 6. `review verdict` closing a task (`verified`) also invokes the
        //    CLI post-close cleanup hook!
        // -----------------------------------------------------------------
        let (t_rev, d_rev) = create_and_dispatch("Review verdict close task", "- Reviewed clean")?;
        let rev_wt = PathBuf::from(d_rev["worktree_path"].as_str().unwrap());
        let rev_ws = d_rev["workspace_id"].as_str().unwrap().to_string();
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_rev);
        }
        let rev_start = run_cli(&[
            "review",
            "start",
            &t_rev,
            "--no-dispatch",
            "--reviewer-actor",
            "reviewer:codex:r1",
            "--json",
        ]);
        if !rev_start.status.success() {
            return Err(format!(
                "review start failed: {}",
                String::from_utf8_lossy(&rev_start.stderr)
            ));
        }
        let eval_rev = tmp.join("eval-rev.json");
        fs::write(
            &eval_rev,
            r#"{"criteria":[{"criterion":"Reviewed clean","status":"passed","evidence":"verified","source":"test"}]}"#,
        )
        .unwrap();
        let rev_verdict = run_cli(&[
            "review",
            "verdict",
            &t_rev,
            "--eval",
            eval_rev.to_str().unwrap(),
            "--actor",
            "reviewer:codex:r1",
            "--no-doorbell",
            "--json",
        ]);
        if !rev_verdict.status.success() {
            return Err(format!(
                "review verdict failed: {}",
                String::from_utf8_lossy(&rev_verdict.stderr)
            ));
        }
        let rev_json: Value =
            serde_json::from_slice(&rev_verdict.stdout).map_err(|e| e.to_string())?;
        if rev_json["verdict"]["close"]["closed"] != true
            || rev_json["cleanup"]["outcome"] != "cleaned"
            || rev_json["cleanup"]["herdr"][0]["action"] != "workspace_closed"
            || rev_json["cleanup"]["worktree"]["action"] != "removed"
            || rev_json["cleanup"]["branch"]["action"] != "deleted"
        {
            return Err(format!(
                "expected post-close cleanup on review verdict close: {rev_json}"
            ));
        }
        if rev_wt.exists() || !state.lock().unwrap().closed_workspaces.contains(&rev_ws) {
            return Err("review verdict close did not clean workspace/worktree".to_string());
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("cleanup_end_to_end_via_cli failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cleanup_sweep_retries_deferred_suppresses_duplicates_and_surfaces_in_catchup() {
    let Some((host, user)) = scratch_socket_or_skip(
        "cleanup_sweep_retries_deferred_suppresses_duplicates_and_surfaces_in_catchup",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping cleanup_sweep_retries_deferred_suppresses_duplicates_and_surfaces_in_catchup: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("cleanup-sweep-retry");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    fs::create_dir_all(&repo_dir).unwrap();

    let run_git = |cwd: &Path, args: &[&str]| {
        let out = Command::new("git")
            .arg("-C")
            .arg(cwd)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git -C {} {args:?} failed: {}",
            cwd.display(),
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run_git(&repo_dir, &["init", "-b", "main"]);
    run_git(&repo_dir, &["config", "user.email", "test@example.com"]);
    run_git(&repo_dir, &["config", "user.name", "Test User"]);
    fs::write(repo_dir.join("README.md"), "hello\n").unwrap();
    run_git(&repo_dir, &["add", "README.md"]);
    run_git(&repo_dir, &["commit", "-m", "initial"]);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            "worker_agent = \"claude\"\nbase_branch = \"main\"\nbranch_prefix = \"tj/\"\n\n[repos]\nsample-repo = \"{}\"\n",
            repo_dir.display()
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct SweepHerdrState {
        next_ws: usize,
        workspaces: Vec<Value>,
        panes: Vec<Value>,
        agents: BTreeMap<String, Value>,
        closed_workspaces: Vec<String>,
        fail_message: Option<String>,
    }

    let state = Arc::new(Mutex::new(SweepHerdrState {
        workspaces: vec![json!({
            "workspace_id": "w-legacy-undispatched",
            "label": "legacy-dead-shell",
            "focused": false,
            "pane_count": 1,
            "tab_count": 1,
        })],
        panes: vec![json!({
            "pane_id": "w-legacy-undispatched:p1",
            "workspace_id": "w-legacy-undispatched",
            "tab_id": "w-legacy-undispatched:t1",
            "cwd": "/tmp",
            "focused": false,
        })],
        ..Default::default()
    }));

    let sock_path = tmp.join("herdr.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let state = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("");
                let params = &req["params"];

                let resp = {
                    let mut guard = state.lock().unwrap();
                    if let Some(ref msg) = guard.fail_message {
                        json!({
                            "id": id,
                            "error": { "code": "server_unavailable", "message": msg }
                        })
                    } else {
                        match method {
                            "agent.list" => json!({
                                "id": id,
                                "result": {
                                    "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                                }
                            }),
                            "agent.get" => {
                                let target = params["target"].as_str().unwrap_or("");
                                if let Some(a) = guard.agents.values().find(|a| {
                                    a["name"].as_str() == Some(target)
                                        || a["pane_id"].as_str() == Some(target)
                                }) {
                                    json!({ "id": id, "result": { "agent": a.clone() } })
                                } else {
                                    json!({
                                        "id": id,
                                        "error": { "code": "agent_not_found", "message": "not found" }
                                    })
                                }
                            }
                            "workspace.list" => json!({
                                "id": id,
                                "result": { "workspaces": guard.workspaces.clone() }
                            }),
                            "workspace.get" => {
                                let ws_id = params["workspace_id"].as_str().unwrap_or("");
                                if let Some(ws) = guard
                                    .workspaces
                                    .iter()
                                    .find(|w| w["workspace_id"].as_str() == Some(ws_id))
                                {
                                    json!({ "id": id, "result": { "workspace": ws.clone() } })
                                } else {
                                    json!({
                                        "id": id,
                                        "error": { "code": "workspace_not_found", "message": "not found" }
                                    })
                                }
                            }
                            "workspace.create" => {
                                guard.next_ws += 1;
                                let ws_id = format!("w{}", guard.next_ws);
                                let tab_id = format!("{ws_id}:t1");
                                let pane_id = format!("{ws_id}:p1");
                                let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                                let label = params["label"].as_str().unwrap_or("").to_string();
                                let ws_val = json!({
                                    "workspace_id": ws_id,
                                    "label": label,
                                    "focused": false,
                                    "pane_count": 1,
                                    "tab_count": 1,
                                    "active_tab_id": tab_id,
                                    "worktree": {
                                        "repo_key": "sample-repo",
                                        "repo_name": "sample-repo",
                                        "repo_root": cwd,
                                        "checkout_path": cwd,
                                        "is_linked_worktree": true,
                                    }
                                });
                                let pane_val = json!({
                                    "pane_id": pane_id,
                                    "workspace_id": ws_id,
                                    "tab_id": tab_id,
                                    "cwd": cwd,
                                    "focused": false
                                });
                                guard.workspaces.push(ws_val.clone());
                                guard.panes.push(pane_val.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "workspace": ws_val,
                                        "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                        "root_pane": pane_val
                                    }
                                })
                            }
                            "pane.list" => {
                                let ws_filter = params["workspace_id"].as_str();
                                if let Some(ws_id) = ws_filter {
                                    if !guard
                                        .workspaces
                                        .iter()
                                        .any(|w| w["workspace_id"].as_str() == Some(ws_id))
                                    {
                                        json!({
                                            "id": id,
                                            "error": { "code": "workspace_not_found", "message": "not found" }
                                        })
                                    } else {
                                        let panes: Vec<Value> = guard
                                            .panes
                                            .iter()
                                            .filter(|p| p["workspace_id"].as_str() == Some(ws_id))
                                            .cloned()
                                            .collect();
                                        json!({ "id": id, "result": { "panes": panes } })
                                    }
                                } else {
                                    json!({ "id": id, "result": { "panes": guard.panes.clone() } })
                                }
                            }
                            "agent.start" => {
                                let name = params["name"].as_str().unwrap_or("").to_string();
                                let kind = params["kind"].as_str().unwrap_or("").to_string();
                                let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                                let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                                let agent_val = json!({
                                    "name": name,
                                    "agent": kind,
                                    "agent_status": "idle",
                                    "pane_id": pane_id,
                                    "tab_id": format!("{ws_id}:t1"),
                                    "workspace_id": ws_id,
                                    "interactive_ready": true
                                });
                                guard.agents.insert(name, agent_val.clone());
                                json!({
                                    "id": id,
                                    "result": { "agent": agent_val, "argv": [] }
                                })
                            }
                            "agent.prompt" => {
                                let target = params["target"].as_str().unwrap_or("");
                                if let Some(a) = guard.agents.get_mut(target) {
                                    a["agent_status"] = json!("done");
                                    json!({ "id": id, "result": { "agent": a.clone() } })
                                } else {
                                    json!({ "id": id, "result": { "agent": { "name": target, "agent_status": "done" } } })
                                }
                            }
                            "workspace.close" => {
                                let ws_id =
                                    params["workspace_id"].as_str().unwrap_or("").to_string();
                                let before = guard.workspaces.len();
                                guard
                                    .workspaces
                                    .retain(|w| w["workspace_id"].as_str() != Some(ws_id.as_str()));
                                if guard.workspaces.len() == before {
                                    json!({
                                        "id": id,
                                        "error": { "code": "workspace_not_found", "message": "already gone" }
                                    })
                                } else {
                                    guard.panes.retain(|p| {
                                        p["workspace_id"].as_str() != Some(ws_id.as_str())
                                    });
                                    guard.agents.retain(|_, a| {
                                        a["workspace_id"].as_str() != Some(ws_id.as_str())
                                    });
                                    guard.closed_workspaces.push(ws_id);
                                    json!({ "id": id, "result": {} })
                                }
                            }
                            "tab.rename" | "agent.focus" | "pane.focus" | "workspace.focus" => {
                                json!({ "id": id, "result": {} })
                            }
                            _ => json!({
                                "id": id,
                                "error": { "code": "unknown_method", "message": "unsupported" }
                            }),
                        }
                    }
                };
                let mut bytes = serde_json::to_vec(&resp).unwrap();
                bytes.push(b'\n');
                let _ = w.write_all(&bytes).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        let init = run_cli(&["init", "--json"]);
        if !init.status.success() {
            return Err(format!(
                "init failed: {}",
                String::from_utf8_lossy(&init.stderr)
            ));
        }

        let count_cleanup_events = |task_id: &str| -> Result<usize, String> {
            let out = run_cli(&["events", "--entity-id", task_id, "--json"]);
            if !out.status.success() {
                return Err(format!(
                    "events failed: {}",
                    String::from_utf8_lossy(&out.stderr)
                ));
            }
            let evs: Vec<Value> = serde_json::from_slice(&out.stdout).map_err(|e| e.to_string())?;
            Ok(evs.iter().filter(|e| e["kind"] == "task.cleanup").count())
        };
        let count_cleanup_notes = |task_id: &str| -> Result<usize, String> {
            let out = run_cli(&["task", task_id, "--notes-limit", "100", "--json"]);
            if !out.status.success() {
                return Err(format!(
                    "task failed: {}",
                    String::from_utf8_lossy(&out.stderr)
                ));
            }
            let detail: Value = serde_json::from_slice(&out.stdout).map_err(|e| e.to_string())?;
            Ok(detail["notes"]
                .as_array()
                .map(|notes| {
                    notes
                        .iter()
                        .filter(|n| {
                            n["body"]
                                .as_str()
                                .is_some_and(|b| b.starts_with("CLEANUP:"))
                        })
                        .count()
                })
                .unwrap_or(0))
        };

        // 1. Create a closed task with NO dispatch record; sweep must ignore it and
        //    must never touch the unrecorded foreign workspace w-legacy-undispatched.
        let undispatched: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Closed without dispatch",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_nodisp = undispatched["id"].as_str().unwrap().to_string();
        let close_nodisp = run_cli(&[
            "close",
            &t_nodisp,
            "--by-operator",
            "--reason",
            "manual",
            "--actor",
            "tj",
            "--json",
        ]);
        if !close_nodisp.status.success() {
            return Err("closing undispatched task failed".to_string());
        }

        // 2. Dispatch a real task whose worker finishes (status=done), merge its branch,
        //    and close while its worker session is still sitting at its prompt (live under D4).
        let created: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Deferred self-healing task",
                "--repo",
                "sample-repo",
                "--acceptance",
                "- Ships cleanly",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_def = created["id"].as_str().unwrap().to_string();

        let disp: Value = serde_json::from_slice(
            &run_cli(&["dispatch", &t_def, "--agent", "claude", "--json"]).stdout,
        )
        .map_err(|e| e.to_string())?;
        let def_wt = PathBuf::from(disp["worktree_path"].as_str().unwrap());
        let def_ws = disp["workspace_id"].as_str().unwrap().to_string();
        let def_branch = disp["branch"].as_str().unwrap().to_string();

        // Commit & merge the branch to main while worker sits at status=done.
        fs::write(def_wt.join("feature.txt"), "shipped\n").unwrap();
        run_git(&def_wt, &["add", "feature.txt"]);
        run_git(&def_wt, &["commit", "-m", "ship deferred feature"]);
        run_git(
            &repo_dir,
            &[
                "merge",
                "--no-ff",
                &def_branch,
                "-m",
                "merge deferred feature",
            ],
        );

        let eval_file = tmp.join("eval-pass.json");
        fs::write(
            &eval_file,
            r#"{"criteria":[{"criterion":"Ships cleanly","status":"passed","evidence":"merged","source":"git"}]}"#,
        )
        .unwrap();
        let close_out = run_cli(&[
            "close",
            &t_def,
            "--eval",
            eval_file.to_str().unwrap(),
            "--actor",
            "verifier",
            "--json",
        ]);
        if !close_out.status.success() {
            return Err(format!(
                "close failed: {}",
                String::from_utf8_lossy(&close_out.stderr)
            ));
        }
        let close_json: Value =
            serde_json::from_slice(&close_out.stdout).map_err(|e| e.to_string())?;
        if close_json["closed"] != true || close_json["cleanup"]["outcome"] != "skipped_live_worker"
        {
            return Err(format!(
                "expected deferred post-close cleanup: {close_json}"
            ));
        }
        if count_cleanup_events(&t_def)? != 1 || count_cleanup_notes(&t_def)? != 0 {
            return Err(
                "expected exactly 1 cleanup event and 0 CLEANUP: notes on close".to_string(),
            );
        }

        // 3. `catchup` surfaces the deferred task in both JSON and human text output.
        let cu_json_out = run_cli(&["catchup", "--json"]);
        if !cu_json_out.status.success() {
            return Err("catchup --json failed".to_string());
        }
        let cu_json: Value =
            serde_json::from_slice(&cu_json_out.stdout).map_err(|e| e.to_string())?;
        if cu_json["pending_cleanups_count"].as_u64() != Some(1)
            || cu_json["pending_cleanups"][0]["task_id"] != t_def
            || cu_json["pending_cleanups"][0]["outcome"] != "skipped_live_worker"
        {
            return Err(format!(
                "catchup --json did not surface pending cleanup: {cu_json}"
            ));
        }

        let cu_text_out = run_cli(&["catchup"]);
        if !cu_text_out.status.success() {
            return Err("catchup text failed".to_string());
        }
        let cu_text = String::from_utf8_lossy(&cu_text_out.stdout);
        if !cu_text.contains("Pending cleanups (1):")
            || !cu_text.contains(&t_def)
            || !cu_text.contains("[skipped_live_worker]")
        {
            return Err(format!(
                "catchup text did not surface pending cleanup:\n{cu_text}"
            ));
        }

        // 4. Two consecutive sweeps while worker is still live (done, then idle) add ZERO
        //    duplicate task.cleanup events or CLEANUP: notes.
        for status in ["done", "idle"] {
            {
                let mut g = state.lock().unwrap();
                if let Some(a) = g.agents.get_mut(&t_def) {
                    a["agent_status"] = json!(status);
                }
            }
            let sweep_out = run_cli(&["cleanup", "--sweep", "--json"]);
            if !sweep_out.status.success() {
                return Err(format!(
                    "sweep failed: {}",
                    String::from_utf8_lossy(&sweep_out.stderr)
                ));
            }
            let sweep: Value =
                serde_json::from_slice(&sweep_out.stdout).map_err(|e| e.to_string())?;
            if sweep["skipped_live_worker"].as_u64() != Some(1)
                || sweep["tasks"][0]["record_suppressed"] != true
                || !sweep["tasks"][0]["event_id"].is_null()
            {
                return Err(format!(
                    "expected suppressed duplicate skip in sweep ({status}): {sweep}"
                ));
            }
        }
        if count_cleanup_events(&t_def)? != 1 || count_cleanup_notes(&t_def)? != 0 {
            return Err(format!(
                "consecutive sweeps added duplicate cleanup records or operational notes: events={}, notes={}",
                count_cleanup_events(&t_def)?,
                count_cleanup_notes(&t_def)?
            ));
        }
        if !def_wt.exists() {
            return Err("worktree was removed while worker was live!".to_string());
        }

        // 5. Worker session exits -> next sweep completes teardown and records completion ONCE.
        {
            let mut g = state.lock().unwrap();
            if let Some(a) = g.agents.get_mut(&t_def) {
                a["agent_status"] = json!("exited");
            }
        }
        let heal_out = run_cli(&["cleanup", "--sweep", "--json"]);
        if !heal_out.status.success() {
            return Err(format!(
                "healing sweep failed: {}",
                String::from_utf8_lossy(&heal_out.stderr)
            ));
        }
        let heal: Value = serde_json::from_slice(&heal_out.stdout).map_err(|e| e.to_string())?;
        if heal["cleaned"].as_u64() != Some(1)
            || heal["skipped_live_worker"].as_u64() != Some(0)
            || heal["tasks"][0]["outcome"] != "cleaned"
            || heal["tasks"][0]["herdr"][0]["action"] != "workspace_closed"
            || heal["tasks"][0]["worktree"]["action"] != "removed"
            || heal["tasks"][0]["branch"]["action"] != "deleted"
            || heal["tasks"][0]["event_id"].is_null()
        {
            return Err(format!("healing sweep did not complete teardown: {heal}"));
        }
        if def_wt.exists() {
            return Err("worktree still exists after healing sweep".to_string());
        }
        {
            let g = state.lock().unwrap();
            if !g.closed_workspaces.contains(&def_ws) {
                return Err("exclusive workspace was not closed by healing sweep".to_string());
            }
            if g.closed_workspaces
                .iter()
                .any(|w| w == "w-legacy-undispatched")
            {
                return Err("sweep touched unrecorded legacy workspace!".to_string());
            }
        }
        // Verify merged branch was deleted.
        let branch_check = Command::new("git")
            .arg("-C")
            .arg(&repo_dir)
            .args(["show-ref", "--verify", &format!("refs/heads/{def_branch}")])
            .output()
            .expect("git show-ref");
        if branch_check.status.success() {
            return Err(format!("branch {def_branch} was not deleted by sweep"));
        }
        if count_cleanup_events(&t_def)? != 2 || count_cleanup_notes(&t_def)? != 0 {
            return Err(
                "expected exactly 2 cleanup events and 0 CLEANUP: notes (deferred + cleaned)"
                    .to_string(),
            );
        }

        // 6. Catchup no longer lists t_def under pending cleanups, and a follow-up sweep is a
        //    clean already_clean no-op with zero additional records.
        let cu_after: Value = serde_json::from_slice(&run_cli(&["catchup", "--json"]).stdout)
            .map_err(|e| e.to_string())?;
        if cu_after["pending_cleanups_count"].as_u64() != Some(0) {
            return Err(format!(
                "cleaned task still listed as pending in catchup: {cu_after}"
            ));
        }
        let cu_after_text = String::from_utf8_lossy(&run_cli(&["catchup"]).stdout).to_string();
        if cu_after_text.contains("Pending cleanups") {
            return Err(format!(
                "empty Pending cleanups section should be omitted:\n{cu_after_text}"
            ));
        }

        let after_sweep: Value =
            serde_json::from_slice(&run_cli(&["cleanup", "--sweep", "--json"]).stdout)
                .map_err(|e| e.to_string())?;
        if after_sweep["candidates"].as_u64() != Some(0)
            || after_sweep["already_clean"].as_u64() != Some(1)
        {
            return Err(format!(
                "follow-up sweep should see already_clean no-op: {after_sweep}"
            ));
        }
        if count_cleanup_events(&t_def)? != 2 || count_cleanup_notes(&t_def)? != 0 {
            return Err("follow-up sweep added unexpected cleanup records or notes".to_string());
        }

        // 7. Preserved dirty worktree suppresses duplicate records across repeated sweeps and
        //    is not flagged as a pending cleanup in catchup; failed cleanup suppresses identical
        //    errors, surfaces in catchup, and records once when the failure reason changes.
        let dirty_created: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Dirty preserved sweep task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_dirty = dirty_created["id"].as_str().unwrap().to_string();
        let dirty_disp: Value = serde_json::from_slice(
            &run_cli(&["dispatch", &t_dirty, "--agent", "claude", "--json"]).stdout,
        )
        .map_err(|e| e.to_string())?;
        let dirty_wt = PathBuf::from(dirty_disp["worktree_path"].as_str().unwrap());
        fs::write(dirty_wt.join("dirty.txt"), "keep\n").unwrap();
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_dirty);
        }
        let close_dirty = run_cli(&[
            "close",
            &t_dirty,
            "--by-operator",
            "--reason",
            "preserve dirty",
            "--actor",
            "tj",
            "--json",
        ]);
        if !close_dirty.status.success() {
            return Err("close dirty task failed".to_string());
        }
        if count_cleanup_events(&t_dirty)? != 1 {
            return Err("expected 1 preserved cleanup record on close".to_string());
        }

        // Two consecutive sweeps against preserved dirty task add zero duplicate records.
        for _ in 0..2 {
            let sw = run_cli(&["cleanup", "--sweep", "--json"]);
            if !sw.status.success() {
                return Err("sweep on dirty task failed".to_string());
            }
            let sw_json: Value = serde_json::from_slice(&sw.stdout).map_err(|e| e.to_string())?;
            let entry = sw_json["tasks"]
                .as_array()
                .and_then(|arr| arr.iter().find(|t| t["task_id"] == t_dirty))
                .ok_or_else(|| format!("t_dirty missing from sweep output: {sw_json}"))?;
            if entry["outcome"] != "preserved" || entry["record_suppressed"] != true {
                return Err(format!("expected suppressed preserved entry: {entry}"));
            }
        }
        if count_cleanup_events(&t_dirty)? != 1 || count_cleanup_notes(&t_dirty)? != 0 {
            return Err(
                "repeated sweeps duplicated preserved cleanup events or wrote notes".to_string(),
            );
        }
        let cu_dirty: Value = serde_json::from_slice(&run_cli(&["catchup", "--json"]).stdout)
            .map_err(|e| e.to_string())?;
        if cu_dirty["pending_cleanups_count"].as_u64() != Some(0) {
            return Err(format!(
                "preserved dirty task should not be listed as pending cleanup: {cu_dirty}"
            ));
        }

        // Failed cleanup: same failure suppressed, new failure reason recorded once.
        let fail_created: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "Failed cleanup sweep task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t_fail = fail_created["id"].as_str().unwrap().to_string();
        let _fail_disp = run_cli(&["dispatch", &t_fail, "--agent", "claude", "--json"]);
        {
            let mut g = state.lock().unwrap();
            g.agents.remove(&t_fail);
            g.fail_message = Some("socket timeout A".to_string());
        }
        let close_fail = run_cli(&[
            "close",
            &t_fail,
            "--by-operator",
            "--reason",
            "close while herdr down",
            "--actor",
            "tj",
            "--json",
        ]);
        if !close_fail.status.success() {
            return Err("close during herdr failure should succeed".to_string());
        }
        if count_cleanup_events(&t_fail)? != 1 {
            return Err("expected 1 failed cleanup record on close".to_string());
        }
        // Same error on sweep -> suppressed (zero new records), surfaces in catchup.
        let sw_fail_same = run_cli(&["cleanup", "--sweep", "--json"]);
        if sw_fail_same.status.success() {
            return Err("sweep with failing task should exit non-zero".to_string());
        }
        if count_cleanup_events(&t_fail)? != 1 || count_cleanup_notes(&t_fail)? != 0 {
            return Err(
                "identical failure reason duplicated cleanup events or wrote notes".to_string(),
            );
        }
        let cu_fail: Value = serde_json::from_slice(&run_cli(&["catchup", "--json"]).stdout)
            .map_err(|e| e.to_string())?;
        if cu_fail["pending_cleanups_count"].as_u64() != Some(1)
            || cu_fail["pending_cleanups"][0]["task_id"] != t_fail
            || cu_fail["pending_cleanups"][0]["outcome"] != "failed"
        {
            return Err(format!(
                "failed task missing from catchup pending_cleanups: {cu_fail}"
            ));
        }

        // New error reason -> recorded exactly once (count 1 -> 2), then repeat suppressed.
        {
            let mut g = state.lock().unwrap();
            g.fail_message = Some("socket timeout B".to_string());
        }
        let _ = run_cli(&["cleanup", "--sweep", "--json"]);
        if count_cleanup_events(&t_fail)? != 2 || count_cleanup_notes(&t_fail)? != 0 {
            return Err(
                "changed failure reason should be recorded exactly once with zero notes"
                    .to_string(),
            );
        }
        let _ = run_cli(&["cleanup", "--sweep", "--json"]);
        if count_cleanup_events(&t_fail)? != 2 || count_cleanup_notes(&t_fail)? != 0 {
            return Err(
                "repeated new failure reason should be suppressed with zero notes".to_string(),
            );
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!(
            "cleanup_sweep_retries_deferred_suppresses_duplicates_and_surfaces_in_catchup failed: {msg}"
        );
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn dispatch_and_review_start_retry_agent_pane_busy_and_record_observability_via_cli() {
    let Some((host, user)) = scratch_socket_or_skip(
        "dispatch_and_review_start_retry_agent_pane_busy_and_record_observability_via_cli",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping dispatch_and_review_start_retry_agent_pane_busy_and_record_observability_via_cli: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("pane-busy");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo_dir);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"

[repos]
sample-repo = "{repo}"
"#,
            repo = repo_dir.display()
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct PaneBusyFakeState {
        next_ws: usize,
        workspaces: Vec<Value>,
        agents: BTreeMap<String, Value>,
        start_busy_left: usize,
        start_busy_forever: bool,
        prompt_busy_left: usize,
        prompts_delivered: Vec<(String, String)>,
    }

    let sock_path = tmp.join("h.sock");
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let state = Arc::new(Mutex::new(PaneBusyFakeState::default()));
    let state_srv = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st = Arc::clone(&state_srv);
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                let mut line = String::new();
                if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let Ok(req) = serde_json::from_str::<Value>(&line) else {
                    return;
                };
                let id = req["id"].as_str().unwrap_or("").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let resp = {
                    let mut guard = st.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "id": id,
                            "result": {
                                "type": "agent_list",
                                "agents": guard.agents.values().cloned().collect::<Vec<_>>()
                            }
                        }),
                        "workspace.list" => json!({
                            "id": id,
                            "result": {
                                "type": "workspace_list",
                                "workspaces": guard.workspaces
                            }
                        }),
                        "workspace.create" => {
                            guard.next_ws += 1;
                            let n = guard.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("{ws_id}:t1");
                            let pane_id = format!("{ws_id}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_info = json!({
                                "workspace_id": ws_id,
                                "label": label,
                                "focused": false,
                                "pane_count": 1,
                                "tab_count": 1,
                                "active_tab_id": tab_id,
                                "worktree": {
                                    "repo_key": "sample-repo",
                                    "repo_name": "sample-repo",
                                    "repo_root": cwd,
                                    "checkout_path": cwd,
                                    "is_linked_worktree": true
                                }
                            });
                            guard.workspaces.push(ws_info.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "workspace": ws_info,
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                    "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                }
                            })
                        }
                        "tab.create" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws_id}:t2");
                            let pane_id = format!("{ws_id}:p2");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            json!({
                                "id": id,
                                "result": {
                                    "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": "rev" },
                                    "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                }
                            })
                        }
                        "agent.start" => {
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            if guard.start_busy_forever {
                                json!({
                                    "id": id,
                                    "error": {
                                        "code": "agent_pane_busy",
                                        "message": format!("agent target pane {pane_id} is not an available shell")
                                    }
                                })
                            } else if guard.start_busy_left > 0 {
                                guard.start_busy_left -= 1;
                                json!({
                                    "id": id,
                                    "error": {
                                        "code": "agent_pane_busy",
                                        "message": format!("agent target pane {pane_id} is not an available shell")
                                    }
                                })
                            } else {
                                let name = params["name"].as_str().unwrap_or("").to_string();
                                let kind = params["kind"].as_str().unwrap_or("").to_string();
                                let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                                let agent = json!({
                                    "name": name,
                                    "agent": kind,
                                    "agent_status": "idle",
                                    "pane_id": pane_id,
                                    "tab_id": format!("{ws_id}:t1"),
                                    "workspace_id": ws_id,
                                    "interactive_ready": true
                                });
                                guard.agents.insert(name, agent.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "agent": agent,
                                        "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                    }
                                })
                            }
                        }
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            if let Some(agent) = guard.agents.get(target).cloned() {
                                json!({ "id": id, "result": { "agent": agent } })
                            } else {
                                json!({
                                    "id": id,
                                    "error": { "code": "agent_not_found", "message": "not found" }
                                })
                            }
                        }
                        "agent.prompt" => {
                            if guard.prompt_busy_left > 0 {
                                guard.prompt_busy_left -= 1;
                                json!({
                                    "id": id,
                                    "error": {
                                        "code": "agent_pane_busy",
                                        "message": "target pane busy"
                                    }
                                })
                            } else {
                                let target = params["target"].as_str().unwrap_or("").to_string();
                                let text = params["text"].as_str().unwrap_or("").to_string();
                                guard.prompts_delivered.push((target.clone(), text));
                                json!({
                                    "id": id,
                                    "result": { "agent": { "name": target, "agent_status": "working" } }
                                })
                            }
                        }
                        _ => json!({ "id": id, "result": {} }),
                    }
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env("QM_DISPATCH_READY_TIMEOUT_MS", "200")
            .env("QM_DISPATCH_READY_BACKOFF_MS", "15")
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"]).status.success() {
            return Err("init failed".to_string());
        }

        // 1. Dispatch recovers from transient agent_pane_busy (2x start + 1x prompt)
        //    and records retries in JSON output, task.dispatched event, and DISPATCH note.
        let t1_json: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "CLI transient pane_busy task",
                "--repo",
                "sample-repo",
                "--acceptance",
                "- Recovers from agent_pane_busy",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t1_id = t1_json["id"].as_str().ok_or("missing t1 id")?.to_string();
        {
            let mut guard = state.lock().unwrap();
            guard.start_busy_left = 2;
            guard.prompt_busy_left = 1;
        }

        let d1_out = run_cli(&["dispatch", &t1_id, "--json"]);
        if !d1_out.status.success() {
            return Err(format!(
                "transient agent_pane_busy dispatch should succeed: {}",
                String::from_utf8_lossy(&d1_out.stderr)
            ));
        }
        let d1: Value = serde_json::from_slice(&d1_out.stdout).map_err(|e| e.to_string())?;
        if d1["claim_fencing"] != 1
            || d1["retries"]["count"] != 3
            || d1["retries"]["by_error_kind"]["agent_pane_busy"] != 3
        {
            return Err(format!("unexpected dispatch retries output: {d1}"));
        }

        let t1_events: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t1_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t1_disp = t1_events
            .as_array()
            .ok_or("t1 events not array")?
            .iter()
            .find(|e| e["kind"] == "task.dispatched")
            .ok_or("missing task.dispatched for t1")?;
        if t1_disp["payload"]["retries"]["count"] != 3
            || t1_disp["payload"]["retries"]["by_error_kind"]["agent_pane_busy"] != 3
        {
            return Err(format!(
                "task.dispatched missing retries breakdown: {t1_disp}"
            ));
        }

        // 2. Worker finishes; `review start` ALSO recovers from transient agent_pane_busy
        //    through the shared start_and_deliver_prompt path and records retries.
        {
            let mut guard = state.lock().unwrap();
            guard.agents.remove(&t1_id);
            guard.start_busy_left = 2;
        }
        let rev_out = run_cli(&["review", "start", &t1_id, "--agent", "codex", "--json"]);
        if !rev_out.status.success() {
            return Err(format!(
                "review start should recover from transient agent_pane_busy: {}",
                String::from_utf8_lossy(&rev_out.stderr)
            ));
        }
        let rev: Value = serde_json::from_slice(&rev_out.stdout).map_err(|e| e.to_string())?;
        if rev["outcome"] != "dispatched"
            || rev["retries"]["count"] != 2
            || rev["retries"]["by_error_kind"]["agent_pane_busy"] != 2
        {
            return Err(format!("unexpected review start retries output: {rev}"));
        }
        let t1_events_after_rev: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t1_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let rev_disp = t1_events_after_rev
            .as_array()
            .ok_or("t1 review events not array")?
            .iter()
            .rfind(|e| e["kind"] == "task.dispatched")
            .ok_or("missing review task.dispatched")?;
        if rev_disp["payload"]["mode"] != "verify"
            || rev_disp["payload"]["retries"]["count"] != 2
            || rev_disp["payload"]["retries"]["by_error_kind"]["agent_pane_busy"] != 2
        {
            return Err(format!(
                "review task.dispatched missing retries breakdown: {rev_disp}"
            ));
        }

        // 3. Persistent agent_pane_busy past the bound fails loudly and releases claim AFTER recording.
        let t2_json: Value = serde_json::from_slice(
            &run_cli(&[
                "create",
                "CLI persistent pane_busy task",
                "--repo",
                "sample-repo",
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let t2_id = t2_json["id"].as_str().ok_or("missing t2 id")?.to_string();
        state.lock().unwrap().start_busy_forever = true;

        let d2_out = run_cli(&["dispatch", &t2_id]);
        if d2_out.status.success() {
            return Err("persistent agent_pane_busy dispatch unexpectedly succeeded".to_string());
        }
        let d2_stderr = String::from_utf8_lossy(&d2_out.stderr);
        if !d2_stderr.contains("prime was never delivered")
            || !d2_stderr.contains("agent_pane_busy")
        {
            return Err(format!(
                "expected loud agent_pane_busy failure stderr, got: {d2_stderr}"
            ));
        }

        let t2_detail: Value = serde_json::from_slice(&run_cli(&["task", &t2_id, "--json"]).stdout)
            .map_err(|e| e.to_string())?;
        if t2_detail["status"] != "needs_me"
            || t2_detail["claim"]["claimed_by"] != ""
            || t2_detail["claim"]["fencing"] != 1
        {
            return Err(format!("unexpected t2 task state: {t2_detail}"));
        }

        let t2_events: Value = serde_json::from_slice(
            &run_cli(&[
                "events",
                "--entity-type",
                "task",
                "--entity-id",
                &t2_id,
                "--json",
            ])
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let evs = t2_events.as_array().ok_or("t2 events not array")?;
        let fail_ev = evs
            .iter()
            .find(|e| e["kind"] == "task.dispatch_failed")
            .ok_or("missing t2 task.dispatch_failed")?;
        let fail_seq = fail_ev["seq"].as_i64().ok_or("missing fail seq")?;
        let unclaim_seq = evs
            .iter()
            .find(|e| e["kind"] == "task.unclaimed")
            .and_then(|e| e["seq"].as_i64())
            .ok_or("missing t2 task.unclaimed")?;
        if !(fail_seq < unclaim_seq) {
            return Err(format!(
                "claim released before failure recorded: fail={fail_seq} unclaim={unclaim_seq}"
            ));
        }
        if fail_ev["payload"]["retries"]["by_error_kind"]["agent_pane_busy"]
            .as_u64()
            .is_none_or(|n| n < 1)
        {
            return Err(format!(
                "task.dispatch_failed missing agent_pane_busy retries: {fail_ev}"
            ));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!(
            "dispatch_and_review_start_retry_agent_pane_busy_and_record_observability_via_cli failed: {msg}"
        );
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn hook_midturn_steering_end_to_end_across_clients_and_smart_doorbell() {
    // 1. Fast-path zero-DB and fail-open checks (run even without Postgres).
    let tmp_fast = make_temp_dir("hook-fastpath");
    let state_fast = tmp_fast.join("state");
    fs::create_dir_all(&state_fast).unwrap();

    // Unset QUARTERMASTER_TASK -> immediate no-op without touching Postgres.
    for (client, event, expected_stdout) in [
        ("claude", "pre-tool-use", ""),
        ("codex", "post-tool-use", ""),
        ("agy", "pre-invocation", "{}"),
        ("agy", "pre-tool-use", r#"{"decision":"allow"}"#),
    ] {
        let out = Command::new(bin_path())
            .args(["msg", "hook", "--client", client, "--event", event])
            .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
            .env("QM_STATE_DIR", &state_fast)
            .env_remove("QUARTERMASTER_TASK")
            .output()
            .expect("spawn msg hook");
        assert!(
            out.status.success(),
            "msg hook ({client}/{event}) should exit 0 without task env, stderr={}",
            String::from_utf8_lossy(&out.stderr)
        );
        assert_eq!(
            String::from_utf8_lossy(&out.stdout).trim(),
            expected_stdout,
            "unexpected no-op stdout for {client}/{event}"
        );
    }

    // With dirty flag armed (`urgent`) but Postgres unreachable -> fail-open (exit 0 + no-op)
    // AND keep the dirty flag intact for retry!
    let dirty_dir = state_fast.join("inbox-dirty");
    fs::create_dir_all(&dirty_dir).unwrap();
    let dirty_file = dirty_dir.join("t-failop");
    fs::write(&dirty_file, "urgent\n").unwrap();
    let fail_open = Command::new(bin_path())
        .args(["msg", "hook", "--client", "agy", "--event", "pre-tool-use"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .env("QM_STATE_DIR", &state_fast)
        .env("QUARTERMASTER_TASK", "t-failop")
        .output()
        .expect("spawn fail-open msg hook");
    assert!(fail_open.status.success());
    let parsed_fo: Value =
        serde_json::from_slice(&fail_open.stdout).expect("agy fail-open valid json");
    assert_eq!(parsed_fo["decision"], "allow");
    assert!(
        dirty_file.exists(),
        "dirty flag must stay armed when Postgres fails open"
    );
    let _ = fs::remove_dir_all(&tmp_fast);

    // 2. Full Postgres + fake Herdr E2E test.
    let Some((host, user)) = scratch_socket_or_skip(
        "hook_midturn_steering_end_to_end_across_clients_and_smart_doorbell",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("hook-steer-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&repo_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&state_dir).unwrap();

    for args in [
        &["init", "-b", "main"][..],
        &["config", "user.email", "test@example.com"][..],
        &["config", "user.name", "Test User"][..],
    ] {
        assert!(Command::new("git")
            .current_dir(&repo_dir)
            .args(args)
            .status()
            .unwrap()
            .success());
    }
    fs::write(repo_dir.join("README.md"), "hook steer e2e\n").unwrap();
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["add", "README.md"])
        .status()
        .unwrap()
        .success());
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["commit", "-m", "init"])
        .status()
        .unwrap()
        .success());

    let sock_path = tmp.join("fake-herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
base_branch = "main"
branch_prefix = "tj/"
herdr_socket = "{sock}"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            sock = sock_path.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct FakeSteerHerdr {
        agents: BTreeMap<String, Value>,
        prompt_calls: Vec<(String, String)>,
        next_ws: usize,
    }
    let herdr_state = Arc::new(Mutex::new(FakeSteerHerdr::default()));
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr");
    let srv_state = Arc::clone(&herdr_state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st_ref = Arc::clone(&srv_state);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(&line).unwrap_or_else(|_| json!({}));
                let id = req["id"].as_str().unwrap_or("quartermaster").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let result = {
                    let mut g = st_ref.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "agents": g.agents.values().cloned().collect::<Vec<_>>()
                        }),
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent = g.agents.get(target).cloned().unwrap_or_else(|| json!({}));
                            json!({ "agent": agent })
                        }
                        "workspace.list" => json!({ "workspaces": [] }),
                        "workspace.create" => {
                            g.next_ws += 1;
                            let n = g.next_ws;
                            let ws_id = format!("w{n}");
                            let tab_id = format!("w{n}:t1");
                            let pane_id = format!("w{n}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            json!({
                                "workspace": {
                                    "workspace_id": ws_id,
                                    "label": label,
                                    "focused": false,
                                    "pane_count": 1,
                                    "tab_count": 1,
                                    "active_tab_id": tab_id,
                                },
                                "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                            })
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                            let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let agent_val = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "idle",
                                "pane_id": pane_id,
                                "tab_id": format!("{ws_id}:t1"),
                                "workspace_id": ws_id,
                                "interactive_ready": true
                            });
                            g.agents.insert(name, agent_val.clone());
                            json!({ "agent": agent_val, "argv": [] })
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("").to_string();
                            let text = params["text"].as_str().unwrap_or("").to_string();
                            g.prompt_calls.push((target.clone(), text));
                            let agent_val = g.agents.get(&target).cloned().unwrap_or_else(
                                || json!({ "name": target, "agent_status": "working" }),
                            );
                            json!({ "agent": agent_val })
                        }
                        _ => json!({}),
                    }
                };
                let resp = json!({ "id": id, "result": result });
                let mut bytes = serde_json::to_vec(&resp).unwrap();
                bytes.push(b'\n');
                let _ = w.write_all(&bytes).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str], worker_env: Option<&str>| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_WORKTREES_DIR", &wt_root)
            .env("QM_STATE_DIR", &state_dir)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_SESSION");
        match worker_env {
            Some(v) => {
                cmd.env("QUARTERMASTER_TASK", v);
            }
            None => {
                cmd.env_remove("QUARTERMASTER_TASK");
            }
        }
        cmd.output().expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"], None).status.success() {
            return Err("init failed".to_string());
        }

        let plan: Value = serde_json::from_slice(
            &run_cli(
                &["create", "Steer Plan", "--repo", "sample-repo", "--json"],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let plan_id = plan["id"].as_str().ok_or("missing plan id")?.to_string();

        let task: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "create",
                    "Steer Worker Task",
                    "--parent",
                    &plan_id,
                    "--repo",
                    "sample-repo",
                    "--json",
                ],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let task_id = task["id"].as_str().ok_or("missing task id")?.to_string();

        // Pre-dispatch message gets cleared/marked delivered by dispatch so startup never double-delivers.
        assert!(run_cli(
            &[
                "msg",
                "send",
                &task_id,
                "Pre-dispatch hint",
                "--no-doorbell"
            ],
            None
        )
        .status
        .success());
        assert!(state_dir.join("inbox-dirty").join(&task_id).exists());
        assert!(
            run_cli(&["dispatch", &task_id, "--agent", "claude", "--json"], None)
                .status
                .success()
        );
        if state_dir.join("inbox-dirty").join(&task_id).exists() {
            return Err("dispatch should clear pre-dispatch dirty flag".to_string());
        }
        let post_after_disp = run_cli(
            &[
                "msg",
                "hook",
                "--client",
                "claude",
                "--event",
                "post-tool-use",
            ],
            Some(&task_id),
        );
        if !String::from_utf8_lossy(&post_after_disp.stdout)
            .trim()
            .is_empty()
        {
            return Err("post-tool-use echoed pre-dispatch message".to_string());
        }

        // Flip worker pane to `working` (claude) -> doorbell skipped in favor of hook steering.
        {
            let mut g = herdr_state.lock().unwrap();
            g.prompt_calls.clear();
            if let Some(a) = g.agents.get_mut(&task_id) {
                a["agent_status"] = json!("working");
            }
        }
        let normal_send: Value = serde_json::from_slice(
            &run_cli(
                &["msg", "send", &task_id, "Check edge case 42", "--json"],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if normal_send["doorbell"]["rung"] != json!(false) {
            return Err(format!(
                "working hook-steerable pane should skip terminal doorbell: {normal_send}"
            ));
        }
        if !herdr_state.lock().unwrap().prompt_calls.is_empty() {
            return Err("working pane should not receive agent.prompt".to_string());
        }

        // PreToolUse ignores normal message and leaves dirty flag intact.
        let pre_normal = run_cli(
            &[
                "msg",
                "hook",
                "--client",
                "claude",
                "--event",
                "pre-tool-use",
            ],
            Some(&task_id),
        );
        if !String::from_utf8_lossy(&pre_normal.stdout)
            .trim()
            .is_empty()
        {
            return Err("pre-tool-use should not deny for normal message".to_string());
        }
        if !state_dir.join("inbox-dirty").join(&task_id).exists() {
            return Err("dirty flag should stay armed for PostToolUse".to_string());
        }

        // PostToolUse injects normal message via hookSpecificOutput.additionalContext and clears flag.
        let post_normal: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "msg",
                    "hook",
                    "--client",
                    "claude",
                    "--event",
                    "post-tool-use",
                ],
                Some(&task_id),
            )
            .stdout,
        )
        .map_err(|e| format!("post-tool-use json parse: {e}"))?;
        if post_normal["hookSpecificOutput"]["hookEventName"] != "PostToolUse"
            || !post_normal["hookSpecificOutput"]["additionalContext"]
                .as_str()
                .unwrap_or("")
                .contains("Check edge case 42")
        {
            return Err(format!("unexpected PostToolUse output: {post_normal}"));
        }
        if state_dir.join("inbox-dirty").join(&task_id).exists() {
            return Err("dirty flag should be removed after full drain".to_string());
        }

        // Urgent tell while working -> agy PreToolUse denies with exact reason, then allows on retry.
        assert!(run_cli(
            &[
                "msg",
                "send",
                &task_id,
                "STOP do not apply prod",
                "--urgent"
            ],
            None,
        )
        .status
        .success());
        let agy_deny: Value = serde_json::from_slice(
            &run_cli(
                &["msg", "hook", "--client", "agy", "--event", "pre-tool-use"],
                Some(&task_id),
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if agy_deny["decision"] != "deny"
            || !agy_deny["reason"]
                .as_str()
                .unwrap_or("")
                .contains("STOP do not apply prod")
        {
            return Err(format!("unexpected agy PreToolUse deny: {agy_deny}"));
        }
        let agy_allow: Value = serde_json::from_slice(
            &run_cli(
                &["msg", "hook", "--client", "agy", "--event", "pre-tool-use"],
                Some(&task_id),
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if agy_allow["decision"] != "allow" {
            return Err(format!(
                "second PreToolUse must allow (no deadlock): {agy_allow}"
            ));
        }

        // Urgent tell -> Codex PreToolUse denies with permissionDecision=deny.
        assert!(run_cli(
            &["msg", "send", &task_id, "STOP codex redirect", "--urgent"],
            None,
        )
        .status
        .success());
        let codex_deny: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "msg",
                    "hook",
                    "--client",
                    "codex",
                    "--event",
                    "pre-tool-use",
                ],
                Some(&task_id),
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if codex_deny["hookSpecificOutput"]["permissionDecision"] != "deny"
            || !codex_deny["hookSpecificOutput"]["permissionDecisionReason"]
                .as_str()
                .unwrap_or("")
                .contains("STOP codex redirect")
        {
            return Err(format!("unexpected codex PreToolUse deny: {codex_deny}"));
        }

        // Plan broadcast arms active descendant dirty flag -> agy PreInvocation injects systemMessage.
        assert!(
            run_cli(&["msg", "broadcast", &plan_id, "Pin API header v2"], None,)
                .status
                .success()
        );
        let agy_inv: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "msg",
                    "hook",
                    "--client",
                    "agy",
                    "--event",
                    "pre-invocation",
                ],
                Some(&task_id),
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if !agy_inv["injectSteps"][0]["systemMessage"]["systemMessage"]
            .as_str()
            .unwrap_or("")
            .contains("Pin API header v2")
        {
            return Err(format!("unexpected agy PreInvocation output: {agy_inv}"));
        }

        // Flip worker pane back to `idle` -> doorbell IS rung via agent.prompt (without payload).
        {
            let mut g = herdr_state.lock().unwrap();
            g.prompt_calls.clear();
            if let Some(a) = g.agents.get_mut(&task_id) {
                a["agent_status"] = json!("idle");
            }
        }
        let idle_send: Value = serde_json::from_slice(
            &run_cli(
                &["msg", "send", &task_id, "SECRET_IDLE_BODY_77", "--json"],
                None,
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        if idle_send["doorbell"]["rung"] != json!(true) {
            return Err(format!("idle pane should ring doorbell: {idle_send}"));
        }
        let calls = herdr_state.lock().unwrap().prompt_calls.clone();
        if calls.len() != 1 || calls[0].1.contains("SECRET_IDLE_BODY_77") {
            return Err(format!("unexpected idle doorbell prompt calls: {calls:?}"));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("hook_midturn_steering_end_to_end_across_clients_and_smart_doorbell failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn pane_metadata_reporting_across_dispatch_prime_lifecycle_and_herdr_sync() {
    let Some((host, user)) = scratch_socket_or_skip(
        "pane_metadata_reporting_across_dispatch_prime_lifecycle_and_herdr_sync",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("pane-meta-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&repo_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&state_dir).unwrap();

    for args in [
        &["init", "-b", "main"][..],
        &["config", "user.email", "test@example.com"][..],
        &["config", "user.name", "Test User"][..],
    ] {
        assert!(Command::new("git")
            .current_dir(&repo_dir)
            .args(args)
            .status()
            .unwrap()
            .success());
    }
    fs::write(repo_dir.join("README.md"), "pane metadata e2e\n").unwrap();
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["add", "README.md"])
        .status()
        .unwrap()
        .success());
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["commit", "-m", "init"])
        .status()
        .unwrap()
        .success());

    let sock_path = tmp.join("fake-herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
base_branch = "main"
branch_prefix = "tj/"
herdr_socket = "{sock}"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            sock = sock_path.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct FakeMetaHerdr {
        agents: BTreeMap<String, Value>,
        scrolled_panes: std::collections::BTreeSet<String>,
        metadata_reports: Vec<Value>,
        next_ws: usize,
    }
    let herdr_state = Arc::new(Mutex::new(FakeMetaHerdr::default()));
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr");
    let srv_state = Arc::clone(&herdr_state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st_ref = Arc::clone(&srv_state);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(&line).unwrap_or_else(|_| json!({}));
                let id = req["id"].as_str().unwrap_or("quartermaster").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let result = {
                    let mut g = st_ref.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "agents": g.agents.values().cloned().collect::<Vec<_>>()
                        }),
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent = g
                                .agents
                                .values()
                                .find(|a| {
                                    a["name"].as_str() == Some(target)
                                        || a["pane_id"].as_str() == Some(target)
                                })
                                .cloned()
                                .unwrap_or_else(|| json!({}));
                            json!({ "agent": agent })
                        }
                        "pane.get" => {
                            let pid = params["pane_id"].as_str().unwrap_or("");
                            let offset = if g.scrolled_panes.contains(pid) {
                                15
                            } else {
                                0
                            };
                            json!({
                                "pane": {
                                    "pane_id": pid,
                                    "workspace_id": pid.split(':').next().unwrap_or("w1"),
                                    "tab_id": format!("{}:t1", pid.split(':').next().unwrap_or("w1")),
                                    "focused": false,
                                    "agent_status": "idle",
                                    "revision": 1,
                                    "scroll": {
                                        "offset_from_bottom": offset,
                                        "max_offset_from_bottom": offset,
                                        "viewport_rows": 50
                                    }
                                }
                            })
                        }
                        "pane.report_metadata" => {
                            g.metadata_reports.push(params.clone());
                            json!({})
                        }
                        "workspace.list" => json!({ "workspaces": [] }),
                        "workspace.create" => {
                            g.next_ws += 1;
                            let n = g.next_ws;
                            let ws = format!("w{n}");
                            let tab = format!("{ws}:t1");
                            let pane = format!("{ws}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            json!({
                                "workspace": { "workspace_id": ws, "label": params["label"] },
                                "tab": { "tab_id": tab, "workspace_id": ws, "label": "shell" },
                                "root_pane": { "pane_id": pane, "workspace_id": ws, "tab_id": tab, "cwd": cwd }
                            })
                        }
                        "tab.rename" | "workspace.close" | "pane.close" => json!({}),
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("claude").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("w1:p1").to_string();
                            let ws = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws}:t1");
                            let agent = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "working",
                                "pane_id": pane_id,
                                "tab_id": tab_id,
                                "workspace_id": ws,
                                "interactive_ready": true
                            });
                            g.agents.insert(pane_id.clone(), agent.clone());
                            json!({ "agent": agent, "argv": [kind] })
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent = g
                                .agents
                                .values()
                                .find(|a| a["name"].as_str() == Some(target))
                                .cloned()
                                .unwrap_or_else(|| json!({}));
                            json!({ "agent": agent })
                        }
                        _ => json!({}),
                    }
                };
                let resp = json!({ "id": id, "result": result });
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = w.write_all(&out).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str], task_env: Option<&str>, pane_env: Option<&str>| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_STATE_DIR", &state_dir)
            .env("HERDR_SOCKET_PATH", &sock_path);
        match task_env {
            Some(t) => {
                cmd.env("QUARTERMASTER_TASK", t);
            }
            None => {
                cmd.env_remove("QUARTERMASTER_TASK");
            }
        }
        match pane_env {
            Some(p) => {
                cmd.env("HERDR_PANE_ID", p);
            }
            None => {
                cmd.env_remove("HERDR_PANE_ID");
            }
        }
        cmd.output().expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"], None, None).status.success() {
            return Err("init failed".to_string());
        }

        // Create two tasks: one with repo and one closed task for sync coverage.
        let created_out = run_cli(
            &[
                "create",
                "Wire sidebar metadata reporting",
                "--repo",
                "sample-repo",
                "--json",
            ],
            None,
            None,
        );
        if !created_out.status.success() {
            return Err(format!(
                "create failed: {}",
                String::from_utf8_lossy(&created_out.stderr)
            ));
        }
        let created: Value =
            serde_json::from_slice(&created_out.stdout).map_err(|e| e.to_string())?;
        let task_id = created["id"].as_str().unwrap().to_string();

        // 1. Dispatch reports pane.report_metadata immediately with in_progress + sample-repo.
        let disp_out = run_cli(
            &["dispatch", &task_id, "--agent", "claude", "--json"],
            None,
            None,
        );
        if !disp_out.status.success() {
            return Err(format!(
                "dispatch failed: {}",
                String::from_utf8_lossy(&disp_out.stderr)
            ));
        }
        let disp: Value = serde_json::from_slice(&disp_out.stdout).map_err(|e| e.to_string())?;
        let pane_id = disp["pane_id"].as_str().unwrap().to_string();
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("dispatch should emit pane.report_metadata")?;
            if last["pane_id"] != pane_id
                || last["source"] != "quartermaster"
                || last["tokens"]["qm_task"] != task_id
                || last["tokens"]["qm_repo"] != "sample-repo"
                || last["tokens"]["qm_status"] != "in_progress"
                || last["tokens"]["qm_state"] != "in progress"
                || last["tokens"]["qm_mode"] != "work"
            {
                return Err(format!("unexpected dispatch metadata: {last}"));
            }
        }

        // 2. Status change -> needs_me refreshes recorded pane with "needs you".
        herdr_state.lock().unwrap().metadata_reports.clear();
        let st_out = run_cli(&["status", &task_id, "needs_me", "--json"], None, None);
        if !st_out.status.success() {
            return Err(format!(
                "status failed: {}",
                String::from_utf8_lossy(&st_out.stderr)
            ));
        }
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("status change should refresh pane metadata")?;
            if last["pane_id"] != pane_id
                || last["tokens"]["qm_status"] != "needs_me"
                || last["tokens"]["qm_state"] != "needs you"
            {
                return Err(format!("unexpected status metadata: {last}"));
            }
        }

        // 3. Move back to in_progress, then hold set -> "held", hold clear -> "in progress".
        assert!(run_cli(&["status", &task_id, "in_progress"], None, None)
            .status
            .success());
        herdr_state.lock().unwrap().metadata_reports.clear();
        assert!(run_cli(
            &["hold", "set", &task_id, "--reason", "waiting"],
            None,
            None
        )
        .status
        .success());
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("hold set should refresh pane metadata")?;
            if last["tokens"]["qm_state"] != "held" {
                return Err(format!("expected held qm_state, got: {last}"));
            }
        }
        herdr_state.lock().unwrap().metadata_reports.clear();
        assert!(run_cli(&["hold", "clear", &task_id], None, None)
            .status
            .success());
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("hold clear should refresh pane metadata")?;
            if last["tokens"]["qm_state"] != "in progress" {
                return Err(format!(
                    "expected in progress qm_state after clear, got: {last}"
                ));
            }
        }

        // 4. `prime` inside unrelated pane (QUARTERMASTER_TASK unset) must NOT tag HERDR_PANE_ID.
        herdr_state.lock().unwrap().metadata_reports.clear();
        let prime_foreign = run_cli(&["prime", &task_id, "--json"], None, Some("w99:p1"));
        if !prime_foreign.status.success() {
            return Err("prime (foreign) failed".to_string());
        }
        let _: Value = serde_json::from_slice(&prime_foreign.stdout)
            .map_err(|e| format!("prime --json corrupted: {e}"))?;
        if !herdr_state.lock().unwrap().metadata_reports.is_empty() {
            return Err(
                "prime from unrelated pane must not report metadata to HERDR_PANE_ID".to_string(),
            );
        }

        // 5. `prime` inside worker pane (QUARTERMASTER_TASK == task_id) reports to HERDR_PANE_ID without corrupting --json.
        let prime_self = run_cli(&["prime", "--json"], Some(&task_id), Some(&pane_id));
        if !prime_self.status.success() {
            return Err("prime (self) failed".to_string());
        }
        let prime_json: Value = serde_json::from_slice(&prime_self.stdout)
            .map_err(|e| format!("prime --json invalid after metadata report: {e}"))?;
        if prime_json["id"] != task_id {
            return Err(format!("unexpected prime json id: {prime_json}"));
        }
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("prime in worker pane should report metadata")?;
            if last["pane_id"] != pane_id || last["tokens"]["qm_task"] != task_id {
                return Err(format!("unexpected prime metadata: {last}"));
            }
        }

        // 6. Close task while worker pane stays live (cleanup skips live worker) -> pane refreshed to "closed".
        herdr_state.lock().unwrap().metadata_reports.clear();
        let close_out = run_cli(
            &[
                "close",
                &task_id,
                "--by-operator",
                "--reason",
                "verified manually",
                "--json",
            ],
            None,
            None,
        );
        if !close_out.status.success() {
            return Err(format!(
                "close failed: {}",
                String::from_utf8_lossy(&close_out.stderr)
            ));
        }
        {
            let g = herdr_state.lock().unwrap();
            let last = g
                .metadata_reports
                .last()
                .ok_or("close should refresh lingering pane metadata")?;
            if last["pane_id"] != pane_id
                || last["tokens"]["qm_status"] != "closed"
                || last["tokens"]["qm_state"] != "closed"
            {
                return Err(format!("unexpected close metadata: {last}"));
            }
        }

        // 7. `herdr sync`: add an active scrolled pane + a non-QM pane + the lingering closed pane.
        let active_out = run_cli(&["create", "Scrolled active task", "--json"], None, None);
        let active_json: Value =
            serde_json::from_slice(&active_out.stdout).map_err(|e| e.to_string())?;
        let active_id = active_json["id"].as_str().unwrap().to_string();
        {
            let mut g = herdr_state.lock().unwrap();
            g.agents.insert(
                "w50:p1".to_string(),
                json!({
                    "name": active_id,
                    "agent": "agy",
                    "agent_status": "idle",
                    "pane_id": "w50:p1",
                    "tab_id": "w50:t1",
                    "workspace_id": "w50"
                }),
            );
            g.scrolled_panes.insert("w50:p1".to_string());
            g.agents.insert(
                "w60:p1".to_string(),
                json!({
                    "name": "unrelated-notes",
                    "agent": "agy",
                    "agent_status": "idle",
                    "pane_id": "w60:p1",
                    "tab_id": "w60:t1",
                    "workspace_id": "w60"
                }),
            );
            g.metadata_reports.clear();
        }

        let dry_out = run_cli(&["herdr", "sync", "--dry-run", "--json"], None, None);
        if !dry_out.status.success() {
            return Err(format!(
                "herdr sync --dry-run failed: {}",
                String::from_utf8_lossy(&dry_out.stderr)
            ));
        }
        let dry: Value = serde_json::from_slice(&dry_out.stdout).map_err(|e| e.to_string())?;
        if dry["dry_run"] != json!(true)
            || dry["matched"] != json!(2)
            || dry["unmatched"] != json!(1)
            || dry["would_update"] != json!(1)
            || dry["skipped"] != json!(1)
            || !herdr_state.lock().unwrap().metadata_reports.is_empty()
        {
            return Err(format!("unexpected dry-run sync report: {dry}"));
        }

        let sync_out = run_cli(&["herdr", "sync", "--json"], None, None);
        if !sync_out.status.success() {
            return Err(format!(
                "herdr sync failed: {}",
                String::from_utf8_lossy(&sync_out.stderr)
            ));
        }
        let synced: Value = serde_json::from_slice(&sync_out.stdout).map_err(|e| e.to_string())?;
        if synced["updated"] != json!(1)
            || synced["skipped"] != json!(1)
            || synced["unmatched"] != json!(1)
            || synced["failed"] != json!(0)
        {
            return Err(format!("unexpected live sync report: {synced}"));
        }
        let reports = herdr_state.lock().unwrap().metadata_reports.clone();
        if reports.len() != 1 || reports[0]["pane_id"] != pane_id {
            return Err(format!(
                "expected exactly 1 pane metadata report for {pane_id}, got {reports:?}"
            ));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!(
            "pane_metadata_reporting_across_dispatch_prime_lifecycle_and_herdr_sync failed: {msg}"
        );
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn cleanup_sweep_tears_down_idle_and_done_panes_after_one_hour_grace_preserving_working_and_dirty(
) {
    let Some((host, user)) = scratch_socket_or_skip(
        "cleanup_sweep_tears_down_idle_and_done_panes_after_one_hour_grace_preserving_working_and_dirty",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("cleanup-idle-grace-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&repo_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&state_dir).unwrap();

    for args in [
        &["init", "-b", "main"][..],
        &["config", "user.email", "test@example.com"][..],
        &["config", "user.name", "Test User"][..],
    ] {
        assert!(Command::new("git")
            .current_dir(&repo_dir)
            .args(args)
            .status()
            .unwrap()
            .success());
    }
    fs::write(repo_dir.join("README.md"), "idle grace e2e\n").unwrap();
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["add", "README.md"])
        .status()
        .unwrap()
        .success());
    assert!(Command::new("git")
        .current_dir(&repo_dir)
        .args(["commit", "-m", "init"])
        .status()
        .unwrap()
        .success());

    let sock_path = tmp.join("fake-herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            r#"
repo = "{repo}"
worker_agent = "claude"
base_branch = "main"
branch_prefix = "tj/"
herdr_socket = "{sock}"

[repos]
sample-repo = "{repo}"

[worktrees]
directory = "{wt}"
"#,
            repo = repo_dir.display(),
            sock = sock_path.display(),
            wt = wt_root.display(),
        ),
    )
    .unwrap();

    #[derive(Default)]
    struct FakeGraceHerdr {
        agents: BTreeMap<String, Value>,
        workspaces: BTreeMap<String, Value>,
        panes: BTreeMap<String, Value>,
        closed_workspaces: Vec<String>,
        next_ws: usize,
    }
    let herdr_state = Arc::new(Mutex::new(FakeGraceHerdr::default()));
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr");
    let srv_state = Arc::clone(&herdr_state);
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let st_ref = Arc::clone(&srv_state);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(&line).unwrap_or_else(|_| json!({}));
                let id = req["id"].as_str().unwrap_or("quartermaster").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();

                let resp = {
                    let mut g = st_ref.lock().unwrap();
                    match method.as_str() {
                        "agent.list" => json!({
                            "id": id,
                            "result": { "agents": g.agents.values().cloned().collect::<Vec<_>>() }
                        }),
                        "agent.get" => {
                            let target = params["target"].as_str().unwrap_or("");
                            if let Some(a) = g.agents.values().find(|a| {
                                a["name"].as_str() == Some(target)
                                    || a["pane_id"].as_str() == Some(target)
                            }) {
                                json!({ "id": id, "result": { "agent": a } })
                            } else {
                                json!({ "id": id, "error": { "code": "agent_not_found", "message": "not found" } })
                            }
                        }
                        "workspace.list" => json!({
                            "id": id,
                            "result": { "workspaces": g.workspaces.values().cloned().collect::<Vec<_>>() }
                        }),
                        "workspace.get" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("");
                            if let Some(ws) = g.workspaces.get(ws_id) {
                                json!({ "id": id, "result": { "workspace": ws } })
                            } else {
                                json!({ "id": id, "error": { "code": "workspace_not_found", "message": "gone" } })
                            }
                        }
                        "pane.list" => {
                            let ws_filter = params["workspace_id"].as_str();
                            if let Some(ws_id) = ws_filter {
                                if !g.workspaces.contains_key(ws_id) {
                                    json!({ "id": id, "error": { "code": "workspace_not_found", "message": "gone" } })
                                } else {
                                    let ps: Vec<Value> = g
                                        .panes
                                        .values()
                                        .filter(|p| p["workspace_id"].as_str() == Some(ws_id))
                                        .cloned()
                                        .collect();
                                    json!({ "id": id, "result": { "panes": ps } })
                                }
                            } else {
                                json!({ "id": id, "result": { "panes": g.panes.values().cloned().collect::<Vec<_>>() } })
                            }
                        }
                        "workspace.create" => {
                            g.next_ws += 1;
                            let n = g.next_ws;
                            let ws = format!("w{n}");
                            let tab = format!("{ws}:t1");
                            let pane = format!("{ws}:p1");
                            let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                            let label = params["label"].as_str().unwrap_or("").to_string();
                            let ws_val = json!({
                                "workspace_id": ws,
                                "label": label,
                                "pane_count": 1,
                                "tab_count": 1
                            });
                            let pane_val = json!({
                                "pane_id": pane,
                                "workspace_id": ws,
                                "tab_id": tab,
                                "cwd": cwd
                            });
                            g.workspaces.insert(ws.clone(), ws_val.clone());
                            g.panes.insert(pane.clone(), pane_val.clone());
                            json!({
                                "id": id,
                                "result": {
                                    "workspace": ws_val,
                                    "tab": { "tab_id": tab, "workspace_id": ws, "label": "shell" },
                                    "root_pane": pane_val
                                }
                            })
                        }
                        "workspace.close" => {
                            let ws_id = params["workspace_id"].as_str().unwrap_or("").to_string();
                            if g.workspaces.remove(&ws_id).is_some() {
                                g.panes
                                    .retain(|_, p| p["workspace_id"].as_str() != Some(&ws_id));
                                g.agents
                                    .retain(|_, a| a["workspace_id"].as_str() != Some(&ws_id));
                                g.closed_workspaces.push(ws_id);
                                json!({ "id": id, "result": {} })
                            } else {
                                json!({ "id": id, "error": { "code": "workspace_not_found", "message": "gone" } })
                            }
                        }
                        "agent.start" => {
                            let name = params["name"].as_str().unwrap_or("").to_string();
                            let kind = params["kind"].as_str().unwrap_or("claude").to_string();
                            let pane_id = params["pane_id"].as_str().unwrap_or("w1:p1").to_string();
                            let ws = pane_id.split(':').next().unwrap_or("w1").to_string();
                            let tab_id = format!("{ws}:t1");
                            let agent = json!({
                                "name": name,
                                "agent": kind,
                                "agent_status": "idle",
                                "pane_id": pane_id,
                                "tab_id": tab_id,
                                "workspace_id": ws,
                                "interactive_ready": true
                            });
                            g.agents.insert(name, agent.clone());
                            json!({ "id": id, "result": { "agent": agent, "argv": [kind] } })
                        }
                        "agent.prompt" => {
                            let target = params["target"].as_str().unwrap_or("");
                            let agent = g.agents.get(target).cloned().unwrap_or_else(|| json!({}));
                            json!({ "id": id, "result": { "agent": agent } })
                        }
                        "pane.report_metadata" | "tab.rename" => json!({ "id": id, "result": {} }),
                        _ => json!({ "id": id, "result": {} }),
                    }
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = w.write_all(&out).await;
                let _ = w.flush().await;
            });
        }
    });

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_STATE_DIR", &state_dir)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("QUARTERMASTER_TASK")
            .env_remove("HERDR_PANE_ID")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = async {
        if !run_cli(&["init"]).status.success() {
            return Err("init failed".to_string());
        }

        let setup_closed_task =
            |title: &str, agent_status: &str, make_dirty: bool| -> Result<(String, String, PathBuf), String> {
                let c_out = run_cli(&["create", title, "--repo", "sample-repo", "--json"]);
                if !c_out.status.success() {
                    return Err(format!("create {title} failed"));
                }
                let cj: Value =
                    serde_json::from_slice(&c_out.stdout).map_err(|e| e.to_string())?;
                let tid = cj["id"].as_str().unwrap().to_string();

                let d_out = run_cli(&["dispatch", &tid, "--agent", "claude", "--json"]);
                if !d_out.status.success() {
                    return Err(format!(
                        "dispatch {tid} failed: {}",
                        String::from_utf8_lossy(&d_out.stderr)
                    ));
                }
                let dj: Value =
                    serde_json::from_slice(&d_out.stdout).map_err(|e| e.to_string())?;
                let ws_id = dj["workspace_id"].as_str().unwrap().to_string();
                let wt_path = PathBuf::from(dj["worktree_path"].as_str().unwrap());

                if make_dirty {
                    fs::write(wt_path.join("uncommitted.txt"), "keep dirty\n").unwrap();
                }
                {
                    let mut g = herdr_state.lock().unwrap();
                    if let Some(a) = g.agents.get_mut(&tid) {
                        a["agent_status"] = json!(agent_status);
                    }
                }

                let cl_out = run_cli(&[
                    "close",
                    &tid,
                    "--by-operator",
                    "--reason",
                    "done",
                    "--json",
                ]);
                if !cl_out.status.success() {
                    return Err(format!(
                        "close {tid} failed: {}",
                        String::from_utf8_lossy(&cl_out.stderr)
                    ));
                }
                let clj: Value =
                    serde_json::from_slice(&cl_out.stdout).map_err(|e| e.to_string())?;
                if clj["cleanup"]["outcome"] != "skipped_live_worker" {
                    return Err(format!(
                        "expected immediate post-close skip for {tid} ({agent_status}), got: {clj}"
                    ));
                }
                Ok((tid, ws_id, wt_path))
            };

        let (t_working, ws_working, wt_working) =
            setup_closed_task("Working past grace", "working", false)?;
        let (t_recent_idle, ws_recent_idle, wt_recent_idle) =
            setup_closed_task("Idle within grace", "idle", false)?;
        let (t_old_done_clean, ws_old_done_clean, wt_old_done_clean) =
            setup_closed_task("Done past grace clean", "done", false)?;
        let (t_old_idle_dirty, ws_old_idle_dirty, wt_old_idle_dirty) =
            setup_closed_task("Idle past grace dirty", "idle", true)?;

        admin
            .execute(
                "UPDATE qm.tasks SET closed_at = NOW() - INTERVAL '65 minutes' WHERE id = ANY($1)",
                &[&vec![
                    t_working.clone(),
                    t_old_done_clean.clone(),
                    t_old_idle_dirty.clone(),
                ]],
            )
            .await
            .map_err(|e| e.to_string())?;

        let sweep_out = run_cli(&["cleanup", "--sweep", "--json"]);
        if !sweep_out.status.success() {
            return Err(format!(
                "cleanup --sweep failed: {}",
                String::from_utf8_lossy(&sweep_out.stderr)
            ));
        }
        let sweep: Value = serde_json::from_slice(&sweep_out.stdout).map_err(|e| e.to_string())?;
        if sweep["cleaned"] != json!(1)
            || sweep["preserved"] != json!(1)
            || sweep["skipped_live_worker"] != json!(2)
            || sweep["failed"] != json!(0)
        {
            return Err(format!("unexpected sweep counts: {sweep}"));
        }

        if !wt_working.exists()
            || herdr_state
                .lock()
                .unwrap()
                .closed_workspaces
                .contains(&ws_working)
        {
            return Err("working agent past 1h grace must remain protected".to_string());
        }
        if !wt_recent_idle.exists()
            || herdr_state
                .lock()
                .unwrap()
                .closed_workspaces
                .contains(&ws_recent_idle)
        {
            return Err("idle agent within 1h grace must remain protected".to_string());
        }
        if wt_old_done_clean.exists()
            || !herdr_state
                .lock()
                .unwrap()
                .closed_workspaces
                .contains(&ws_old_done_clean)
        {
            return Err(
                "done agent past 1h grace with clean worktree should be fully cleaned".to_string(),
            );
        }
        if !wt_old_idle_dirty.exists()
            || !herdr_state
                .lock()
                .unwrap()
                .closed_workspaces
                .contains(&ws_old_idle_dirty)
        {
            return Err(
                "idle agent past 1h grace with dirty worktree should close workspace and preserve worktree"
                    .to_string(),
            );
        }

        let cu_out = run_cli(&["catchup", "--json"]);
        if !cu_out.status.success() {
            return Err("catchup --json failed".to_string());
        }
        let cu: Value = serde_json::from_slice(&cu_out.stdout).map_err(|e| e.to_string())?;
        let pending_ids: Vec<&str> = cu["pending_cleanups"]
            .as_array()
            .unwrap()
            .iter()
            .filter_map(|p| p["task_id"].as_str())
            .collect();
        if pending_ids.len() != 2
            || !pending_ids.contains(&t_working.as_str())
            || !pending_ids.contains(&t_recent_idle.as_str())
        {
            return Err(format!(
                "expected only working + within-grace idle in pending_cleanups, got: {cu}"
            ));
        }

        Ok(())
    }
    .await;

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("cleanup_sweep_tears_down_idle_and_done_panes_after_one_hour_grace_preserving_working_and_dirty failed: {msg}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn herdr_sort_sets_and_clears_recent_agent_view_via_cli() {
    let tmp = make_temp_dir("herdr-sort-cli");
    let sock_path = tmp.join("fake-herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!("herdr_socket = \"{}\"\n", sock_path.display()),
    )
    .unwrap();

    let calls: Arc<Mutex<Vec<(String, Value)>>> = Arc::new(Mutex::new(Vec::new()));
    let srv_calls = Arc::clone(&calls);
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr");
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let calls_ref = Arc::clone(&srv_calls);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                if reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(&line).unwrap_or_else(|_| json!({}));
                let id = req["id"].as_str().unwrap_or("quartermaster").to_string();
                let method = req["method"].as_str().unwrap_or("").to_string();
                let params = req["params"].clone();
                calls_ref
                    .lock()
                    .unwrap()
                    .push((method.clone(), params.clone()));

                let result = match method.as_str() {
                    "agent.view.set" => json!({
                        "type": "agent_view",
                        "active": true,
                        "source": params["source"],
                        "label": params["label"],
                    }),
                    "agent.view.clear" => json!({
                        "type": "agent_view",
                        "active": false,
                    }),
                    _ => json!({}),
                };
                let resp = json!({ "id": id, "result": result });
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = w.write_all(&out).await;
                let _ = w.flush().await;
            });
        }
    });

    let run = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_CONFIG", &cfg_path)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .output()
            .expect("spawn quartermaster-rs")
    };

    let set_out = run(&["herdr", "sort", "recent", "--json"]);
    assert!(
        set_out.status.success(),
        "herdr sort recent failed: {}",
        String::from_utf8_lossy(&set_out.stderr)
    );
    let set_json: Value = serde_json::from_slice(&set_out.stdout).expect("valid json");
    assert_eq!(set_json["mode"], "recent");
    assert_eq!(set_json["view"]["active"], json!(true));
    assert_eq!(set_json["view"]["label"], "Recent");

    let clear_out = run(&["herdr", "sort", "clear", "--json"]);
    assert!(
        clear_out.status.success(),
        "herdr sort clear failed: {}",
        String::from_utf8_lossy(&clear_out.stderr)
    );
    let clear_json: Value = serde_json::from_slice(&clear_out.stdout).expect("valid json");
    assert_eq!(clear_json["mode"], "clear");
    assert_eq!(clear_json["view"]["active"], json!(false));

    let bad_out = run(&["herdr", "sort", "bogus"]);
    assert!(!bad_out.status.success());

    let recorded = calls.lock().unwrap().clone();
    assert_eq!(recorded.len(), 2);
    assert_eq!(recorded[0].0, "agent.view.set");
    assert_eq!(
        recorded[0].1["sort"],
        json!([{ "field": "state_change_seq", "order": "desc" }])
    );
    assert_eq!(recorded[1].0, "agent.view.clear");
    assert_eq!(recorded[1].1["source"], "quartermaster");

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
}

#[tokio::test]
async fn ready_cli_verify_projections_and_cleanup_sweep_lock_via_cli() {
    let Some((host, user)) =
        scratch_socket_or_skip("ready_cli_verify_projections_and_cleanup_sweep_lock_via_cli")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test db")
    {
        eprintln!(
            "skipping ready_cli_verify_projections_and_cleanup_sweep_lock_via_cli: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("ready-vp-sweep");
    let repo_dir = tmp.join("repo-alpha");
    fs::create_dir_all(&repo_dir).unwrap();
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!("[repos]\nrepo-alpha = \"{}\"\n", repo_dir.display()),
    )
    .unwrap();

    let run = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .output()
            .expect("spawn quartermaster-rs")
    };

    // 1. init applies migrations 1..=6.
    let init = run(&["init", "--json"]);
    assert!(
        init.status.success(),
        "init failed: {}",
        String::from_utf8_lossy(&init.stderr)
    );
    let init_json: Value = serde_json::from_slice(&init.stdout).expect("valid init json");
    assert_eq!(
        init_json["max_version"],
        json!(qm_store::CURRENT_SCHEMA_VERSION)
    );

    // 2. Create ready task, externally blocked task, and claimed task via CLI.
    let c_ready = run(&[
        "create",
        "Ready CLI task",
        "--repo",
        "repo-alpha",
        "--actor",
        "tj",
        "--json",
    ]);
    assert!(
        c_ready.status.success(),
        "create ready failed: {}",
        String::from_utf8_lossy(&c_ready.stderr)
    );
    let ready_id = serde_json::from_slice::<Value>(&c_ready.stdout).unwrap()["id"]
        .as_str()
        .unwrap()
        .to_string();

    let c_ext = run(&[
        "create",
        "External blocked CLI task",
        "--repo",
        "repo-alpha",
        "--dep",
        "external:INF-42",
        "--actor",
        "tj",
        "--json",
    ]);
    assert!(
        c_ext.status.success(),
        "create ext failed: {}",
        String::from_utf8_lossy(&c_ext.stderr)
    );

    let c_claimed = run(&[
        "create",
        "Claimed CLI task",
        "--repo",
        "repo-alpha",
        "--claimed-by",
        "claude",
        "--actor",
        "tj",
        "--json",
    ]);
    assert!(
        c_claimed.status.success(),
        "create claimed failed: {}",
        String::from_utf8_lossy(&c_claimed.stderr)
    );

    // 3. `quartermaster-rs ready --json` returns only the ready task.
    let ready_out = run(&["ready", "--repo", "repo-alpha", "--json"]);
    assert!(
        ready_out.status.success(),
        "ready failed: {}",
        String::from_utf8_lossy(&ready_out.stderr)
    );
    let ready_arr: Vec<Value> = serde_json::from_slice(&ready_out.stdout).expect("ready json");
    assert_eq!(ready_arr.len(), 1);
    assert_eq!(ready_arr[0]["id"], json!(ready_id));

    let ready_human = run(&["ready"]);
    assert!(ready_human.status.success());
    let ready_text = String::from_utf8_lossy(&ready_human.stdout);
    assert!(ready_text.contains(&ready_id));

    // 4. `quartermaster-rs store verify-projections --json` passes.
    let vp_out = run(&["store", "verify-projections", "--json"]);
    assert!(
        vp_out.status.success(),
        "store verify-projections failed: {}",
        String::from_utf8_lossy(&vp_out.stderr)
    );
    let vp_json: Value = serde_json::from_slice(&vp_out.stdout).expect("verify-projections json");
    assert_eq!(vp_json["ok"], json!(true));
    assert_eq!(vp_json["tables"].as_array().unwrap().len(), 6);

    // 5. While cleanup sweep lock is held, live `cleanup --sweep --json` skips cleanly with skipped_locked=true,
    //    while `cleanup --sweep --dry-run --json` still runs without taking the lock.
    let writer = qm_store::WriteStore::connect(qm_store::ConnectConfig::new(
        host.clone(),
        DEFAULT_CLI_TEST_DB,
        user.clone(),
    ))
    .await
    .expect("connect writer");
    let sweep_lock = writer
        .try_acquire_cleanup_sweep_lock()
        .await
        .expect("acquire sweep lock")
        .expect("sweep lock available");

    let locked_sweep = run(&["cleanup", "--sweep", "--json"]);
    assert!(
        locked_sweep.status.success(),
        "locked cleanup --sweep failed: {}",
        String::from_utf8_lossy(&locked_sweep.stderr)
    );
    let locked_json: Value =
        serde_json::from_slice(&locked_sweep.stdout).expect("locked sweep json");
    assert_eq!(locked_json["skipped_locked"], json!(true));

    let dry_sweep = run(&["cleanup", "--sweep", "--dry-run", "--json"]);
    assert!(
        dry_sweep.status.success(),
        "dry-run cleanup --sweep failed: {}",
        String::from_utf8_lossy(&dry_sweep.stderr)
    );
    let dry_json: Value = serde_json::from_slice(&dry_sweep.stdout).expect("dry sweep json");
    assert_ne!(dry_json["skipped_locked"], json!(true));

    sweep_lock.release().await;
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn sprint3_progressive_prime_submit_gates_readonly_review_worktree_and_session_tokens_e2e() {
    let Some((host, user)) = scratch_socket_or_skip(
        "sprint3_progressive_prime_submit_gates_readonly_review_worktree_and_session_tokens_e2e",
    ) else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping sprint3_progressive_prime_submit_gates_readonly_review_worktree_and_session_tokens_e2e: cannot connect to {host}"
        );
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("sprint3-e2e");
    let repo_dir = tmp.join("sample-repo");
    let wt_root = tmp.join("worktrees");
    let sock_path = tmp.join("herdr.sock");
    let cfg_path = tmp.join("config.toml");
    fs::create_dir_all(&wt_root).unwrap();
    init_scratch_git_repo(&repo_dir);

    // Configure a deterministic pre-review conformance gate requiring `READY_MARKER.txt`.
    let cfg_toml = format!(
        r#"[worktrees]
directory = "{}"

[repos]
sample-repo = "{}"

[review_gates.sample-repo]
require_clean_worktree = true
git_diff_check = true

[[review_gates.sample-repo.commands]]
name = "marker-check"
cmd = "test -f READY_MARKER.txt"
timeout_seconds = 30
"#,
        wt_root.display(),
        repo_dir.display()
    );
    fs::write(&cfg_path, cfg_toml).unwrap();

    #[derive(Default)]
    struct Sprint3HerdrState {
        next_ws: u32,
        workspaces: Vec<Value>,
        agents: BTreeMap<String, Value>,
        started_envs: BTreeMap<String, BTreeMap<String, String>>,
        started_cwds: BTreeMap<String, String>,
        closed_workspaces: Vec<String>,
    }

    let state = Arc::new(Mutex::new(Sprint3HerdrState::default()));
    let listener = UnixListener::bind(&sock_path).expect("bind fake herdr socket");
    let srv_state = Arc::clone(&state);
    let server_task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let st = Arc::clone(&srv_state);
            tokio::spawn(async move {
                let (r, mut w) = stream.into_split();
                let mut reader = BufReader::new(r);
                let mut line = String::new();
                while let Ok(n) = reader.read_line(&mut line).await {
                    if n == 0 {
                        break;
                    }
                    let req: Value = serde_json::from_str(&line).unwrap_or(Value::Null);
                    let id = req.get("id").cloned().unwrap_or(json!(1));
                    let method = req["method"].as_str().unwrap_or("");
                    let params = &req["params"];
                    let resp = {
                        let mut g = st.lock().unwrap();
                        match method {
                            "workspace.list" => json!({
                                "id": id,
                                "result": { "workspaces": g.workspaces }
                            }),
                            "pane.list" => {
                                let panes: Vec<Value> = g
                                    .workspaces
                                    .iter()
                                    .map(|ws| {
                                        let ws_id = ws["workspace_id"].as_str().unwrap_or("w1");
                                        let cwd =
                                            ws["worktree"]["checkout_path"].as_str().unwrap_or("");
                                        json!({
                                            "pane_id": format!("{ws_id}:p1"),
                                            "workspace_id": ws_id,
                                            "tab_id": format!("{ws_id}:t1"),
                                            "cwd": cwd
                                        })
                                    })
                                    .collect();
                                json!({ "id": id, "result": { "panes": panes } })
                            }
                            "workspace.create" => {
                                g.next_ws += 1;
                                let ws_id = format!("w{}", g.next_ws);
                                let tab_id = format!("{ws_id}:t1");
                                let pane_id = format!("{ws_id}:p1");
                                let cwd = params["cwd"].as_str().unwrap_or("").to_string();
                                let label = params["label"].as_str().unwrap_or(&ws_id).to_string();
                                let ws_info = json!({
                                    "workspace_id": ws_id,
                                    "label": label,
                                    "focused": false,
                                    "pane_count": 1,
                                    "tab_count": 1,
                                    "active_tab_id": tab_id,
                                    "worktree": {
                                        "repo_key": "sample-repo",
                                        "repo_name": "sample-repo",
                                        "repo_root": cwd,
                                        "checkout_path": cwd,
                                        "is_linked_worktree": true
                                    }
                                });
                                let mut ws_env = BTreeMap::new();
                                if let Some(obj) = params["env"].as_object() {
                                    for (k, v) in obj {
                                        if let Some(s) = v.as_str() {
                                            ws_env.insert(k.clone(), s.to_string());
                                        }
                                    }
                                }
                                g.started_envs.insert(label.clone(), ws_env);
                                g.workspaces.push(ws_info.clone());
                                g.started_cwds.insert(pane_id.clone(), cwd.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "workspace": ws_info,
                                        "tab": { "tab_id": tab_id, "workspace_id": ws_id, "label": label },
                                        "root_pane": { "pane_id": pane_id, "workspace_id": ws_id, "tab_id": tab_id, "cwd": cwd }
                                    }
                                })
                            }
                            "workspace.close" => {
                                let ws_id =
                                    params["workspace_id"].as_str().unwrap_or("").to_string();
                                g.closed_workspaces.push(ws_id.clone());
                                g.workspaces.retain(|w| w["workspace_id"] != ws_id);
                                json!({ "id": id, "result": { "ok": true } })
                            }
                            "agent.start" => {
                                let name = params["name"].as_str().unwrap_or("").to_string();
                                let kind = params["kind"].as_str().unwrap_or("").to_string();
                                let pane_id = params["pane_id"].as_str().unwrap_or("").to_string();
                                let ws_id = pane_id.split(':').next().unwrap_or("w1").to_string();
                                if let Some(obj) = params["env"].as_object() {
                                    let entry = g.started_envs.entry(name.clone()).or_default();
                                    for (k, v) in obj {
                                        if let Some(s) = v.as_str() {
                                            entry.insert(k.clone(), s.to_string());
                                        }
                                    }
                                }
                                let agent = json!({
                                    "name": name,
                                    "agent": kind,
                                    "agent_status": "idle",
                                    "pane_id": pane_id,
                                    "tab_id": format!("{ws_id}:t1"),
                                    "workspace_id": ws_id,
                                    "interactive_ready": true
                                });
                                g.agents.insert(name, agent.clone());
                                json!({
                                    "id": id,
                                    "result": {
                                        "agent": agent,
                                        "argv": params.get("args").cloned().unwrap_or_else(|| json!([]))
                                    }
                                })
                            }
                            "agent.get" => {
                                let target = params["target"].as_str().unwrap_or("");
                                if let Some(agent) = g.agents.get(target).cloned() {
                                    json!({ "id": id, "result": { "agent": agent } })
                                } else {
                                    json!({
                                        "id": id,
                                        "error": { "code": "agent_not_found", "message": "not found" }
                                    })
                                }
                            }
                            "agent.list" => {
                                let agents: Vec<Value> = g.agents.values().cloned().collect();
                                json!({ "id": id, "result": { "agents": agents } })
                            }
                            "agent.prompt" => json!({ "id": id, "result": { "ok": true } }),
                            _ => json!({ "id": id, "result": {} }),
                        }
                    };
                    let mut out = serde_json::to_string(&resp).unwrap();
                    out.push('\n');
                    let _ = w.write_all(out.as_bytes()).await;
                    line.clear();
                }
            });
        }
    });

    let run_cli = |args: &[&str], extra_env: &[(&str, &str)]| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("HERDR_SOCKET_PATH", &sock_path)
            .env_remove("HERDR_ENV")
            .env_remove("HERDR_PANE_ID")
            .env_remove("HERDR_SESSION")
            .env_remove("QUARTERMASTER_TASK")
            .env_remove("QM_SESSION_TOKEN");
        for (k, v) in extra_env {
            cmd.env(k, v);
        }
        cmd.output().expect("spawn quartermaster-rs")
    };

    let run_git = |dir: &Path, args: &[&str]| -> String {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git {args:?} in {} failed: {}",
            dir.display(),
            String::from_utf8_lossy(&out.stderr)
        );
        String::from_utf8_lossy(&out.stdout).trim().to_string()
    };

    let res: Result<(), String> = (|| {
        if !run_cli(&["init"], &[]).status.success() {
            return Err("init failed".to_string());
        }

        // 1. Create a task, add several engineering notes, and dispatch a worker.
        let created: Value = serde_json::from_slice(
            &run_cli(
                &[
                    "create",
                    "Sprint 3 verification harness E2E",
                    "--repo",
                    "sample-repo",
                    "--acceptance",
                    "- Conformance gates pass\n- Reviewer uses detached read-only worktree",
                    "--json",
                ],
                &[],
            )
            .stdout,
        )
        .map_err(|e| e.to_string())?;
        let task_id = created["id"].as_str().ok_or("missing task id")?.to_string();

        for i in 1..=4 {
            let body = format!("Engineering note #{i}: {}", "x".repeat(450));
            let n_out = run_cli(&["note", &task_id, &body, "--actor", "tj"], &[]);
            if !n_out.status.success() {
                return Err(format!("add note {i} failed"));
            }
        }

        let disp_out = run_cli(&["dispatch", &task_id, "--agent", "claude", "--json"], &[]);
        if !disp_out.status.success() {
            return Err(format!(
                "dispatch failed: {}",
                String::from_utf8_lossy(&disp_out.stderr)
            ));
        }
        let disp: Value = serde_json::from_slice(&disp_out.stdout).map_err(|e| e.to_string())?;
        let worker_wt = PathBuf::from(disp["worktree_path"].as_str().unwrap());

        // Capture minted worker QM_SESSION_TOKEN from Herdr agent.start env.
        let worker_token = state
            .lock()
            .unwrap()
            .started_envs
            .get(&task_id)
            .and_then(|e| e.get("QM_SESSION_TOKEN"))
            .cloned()
            .ok_or("dispatch did not inject QM_SESSION_TOKEN into worker pane env")?;

        // 2. Progressive `prime --budget-chars` renders live git state header + operational status
        //    while enforcing budget, and `notes <id> --seq 1` drills into individual notes.
        let prime_out = run_cli(
            &["prime", &task_id, "--budget-chars", "1600"],
            &[("QUARTERMASTER_TASK", &task_id)],
        );
        if !prime_out.status.success() {
            return Err(format!(
                "prime failed: {}",
                String::from_utf8_lossy(&prime_out.stderr)
            ));
        }
        let prime_text = String::from_utf8_lossy(&prime_out.stdout);
        for needle in [
            "Dispatch:",
            "## Git worktree state",
            "quartermaster-rs notes",
            "quartermaster-rs submit",
        ] {
            if !prime_text.contains(needle) {
                return Err(format!("prime missing {needle:?}:\n{prime_text}"));
            }
        }
        let note1_out = run_cli(&["notes", &task_id, "--seq", "1", "--json"], &[]);
        if !note1_out.status.success() {
            return Err(format!(
                "notes --seq 1 failed: {}",
                String::from_utf8_lossy(&note1_out.stderr)
            ));
        }
        let note1: Value = serde_json::from_slice(&note1_out.stdout).map_err(|e| e.to_string())?;
        if note1["seq"] != 1
            || !note1["body"]
                .as_str()
                .unwrap_or("")
                .contains("Engineering note #1")
        {
            return Err(format!("unexpected note --seq 1 output: {note1}"));
        }

        // 3. Worker commits a change WITHOUT READY_MARKER.txt and runs typed `submit`
        //    authenticated with its minted QM_SESSION_TOKEN.
        fs::write(worker_wt.join("work.txt"), "attempt 1\n").unwrap();
        run_git(&worker_wt, &["add", "work.txt"]);
        run_git(&worker_wt, &["commit", "-m", "attempt 1"]);
        let sha1 = run_git(&worker_wt, &["rev-parse", "HEAD"]);

        // Worker token MUST fail closed on operator close (even without QUARTERMASTER_TASK!).
        let illegal_close = run_cli(
            &[
                "close",
                &task_id,
                "--by-operator",
                "--reason",
                "worker trying to close",
                "--actor",
                "tj",
            ],
            &[("QM_SESSION_TOKEN", &worker_token)],
        );
        if illegal_close.status.success() {
            return Err("worker QM_SESSION_TOKEN was allowed to operator-close!".to_string());
        }

        let sub1_out = run_cli(
            &[
                "submit",
                &task_id,
                "--head",
                &sha1,
                "--summary",
                "First attempt missing marker",
                "--actor",
                "claude",
                "--json",
            ],
            &[("QM_SESSION_TOKEN", &worker_token)],
        );
        if !sub1_out.status.success() {
            return Err(format!(
                "worker submit failed: {}",
                String::from_utf8_lossy(&sub1_out.stderr)
            ));
        }
        let sub1: Value = serde_json::from_slice(&sub1_out.stdout).map_err(|e| e.to_string())?;
        if sub1["head_sha"] != sha1 {
            return Err(format!("unexpected submit json: {sub1}"));
        }

        // 4. Worker finishes its turn; `review start` runs deterministic pre-review conformance
        //    gates BEFORE launching a reviewer pane. Missing READY_MARKER.txt bounces with `gate_failed`!
        {
            state.lock().unwrap().agents.remove(&task_id);
        }
        let rev_fail_out = run_cli(
            &["review", "start", &task_id, "--agent", "codex", "--json"],
            &[],
        );
        if rev_fail_out.status.success() {
            return Err("review start gate bounce must exit non-zero".to_string());
        }
        let rev_fail: Value =
            serde_json::from_slice(&rev_fail_out.stdout).map_err(|e| e.to_string())?;
        if rev_fail["outcome"] != "gate_failed"
            || !rev_fail["gate_results"]["failed_gates"]
                .as_array()
                .is_some_and(|a| {
                    a.iter()
                        .any(|g| g.as_str().is_some_and(|s| s.contains("marker-check")))
                })
        {
            return Err(format!("expected gate_failed for marker-check: {rev_fail}"));
        }
        // Zero reviewer panes launched on gate failure!
        let rev_agent_name = format!("rev-{task_id}-r1");
        if state.lock().unwrap().agents.contains_key(&rev_agent_name) {
            return Err(
                "reviewer pane must NOT be launched when pre-review gate fails".to_string(),
            );
        }

        // 5. Worker adds READY_MARKER.txt, commits sha2, and re-submits.
        fs::write(worker_wt.join("READY_MARKER.txt"), "ready\n").unwrap();
        run_git(&worker_wt, &["add", "READY_MARKER.txt"]);
        run_git(&worker_wt, &["commit", "-m", "add ready marker"]);
        let sha2 = run_git(&worker_wt, &["rev-parse", "HEAD"]);

        let sub2_out = run_cli(
            &[
                "submit",
                &task_id,
                "--head",
                &sha2,
                "--summary",
                "Ready with marker",
                "--actor",
                "claude",
                "--json",
            ],
            &[("QM_SESSION_TOKEN", &worker_token)],
        );
        if !sub2_out.status.success() {
            return Err(format!(
                "second submit failed: {}",
                String::from_utf8_lossy(&sub2_out.stderr)
            ));
        }

        // 6. `review start` now passes all deterministic gates, creates a detached read-only
        //    reviewer worktree at sha2, and launches the reviewer pane with its own token!
        let rev_ok_out = run_cli(
            &["review", "start", &task_id, "--agent", "codex", "--json"],
            &[],
        );
        if !rev_ok_out.status.success() {
            return Err(format!(
                "review start after fix failed: {}",
                String::from_utf8_lossy(&rev_ok_out.stderr)
            ));
        }
        let rev_ok: Value =
            serde_json::from_slice(&rev_ok_out.stdout).map_err(|e| e.to_string())?;
        if rev_ok["outcome"] != "dispatched"
            || rev_ok["head_sha"] != sha2
            || rev_ok["gate_results"]["passed"] != true
            || rev_ok["readonly_worktree"] != true
        {
            return Err(format!("unexpected passing review start json: {rev_ok}"));
        }
        let review_wt = PathBuf::from(
            rev_ok["workdir"]
                .as_str()
                .ok_or_else(|| format!("missing workdir on review start json: {rev_ok}"))?,
        );
        if review_wt == worker_wt {
            return Err("reviewer worktree must be isolated from worker worktree".to_string());
        }
        if !review_wt
            .file_name()
            .and_then(|n| n.to_str())
            .is_some_and(|n| n.starts_with(".review-"))
        {
            return Err(format!(
                "expected .review-* detached worktree path, got {}",
                review_wt.display()
            ));
        }
        let review_head = run_git(&review_wt, &["rev-parse", "HEAD"]);
        if review_head != sha2 {
            return Err(format!(
                "reviewer worktree HEAD {review_head} != submitted sha2 {sha2}"
            ));
        }

        let reviewer_token = state
            .lock()
            .unwrap()
            .started_envs
            .get(&rev_agent_name)
            .and_then(|e| e.get("QM_SESSION_TOKEN"))
            .cloned()
            .ok_or("review start did not inject QM_SESSION_TOKEN into reviewer pane env")?;
        if reviewer_token == worker_token {
            return Err("reviewer token must be distinct from worker token".to_string());
        }

        // 7. Stop live agents, then reviewer submits passing evaluation via `review verdict`
        //    authenticated with its minted QM_SESSION_TOKEN — verifying & closing the task
        //    and triggering post-close cleanup (which removes the detached read-only `.review-*` worktree).
        {
            state.lock().unwrap().agents.clear();
        }
        let eval_path = tmp.join("review_eval.json");
        fs::write(
            &eval_path,
            serde_json::to_string_pretty(&json!({
                "criteria": [
                    {
                        "criterion": "Conformance gates pass",
                        "status": "passed",
                        "evidence": "marker-check passed",
                        "source": "review-gate"
                    },
                    {
                        "criterion": "Reviewer uses detached read-only worktree",
                        "status": "passed",
                        "evidence": "verified detached HEAD at sha2",
                        "source": "git rev-parse"
                    }
                ]
            }))
            .unwrap(),
        )
        .unwrap();
        let verdict_out = run_cli(
            &[
                "review",
                "verdict",
                &task_id,
                "--eval",
                eval_path.to_str().unwrap(),
                "--head",
                &sha2,
                "--summary",
                "All gates and code verified",
                "--actor",
                "reviewer:codex",
                "--json",
            ],
            &[("QM_SESSION_TOKEN", &reviewer_token)],
        );
        if !verdict_out.status.success() {
            return Err(format!(
                "reviewer verdict failed: {}",
                String::from_utf8_lossy(&verdict_out.stderr)
            ));
        }
        let verdict_json: Value =
            serde_json::from_slice(&verdict_out.stdout).map_err(|e| e.to_string())?;
        if verdict_json["verdict"]["close"]["closed"] != true {
            return Err(format!(
                "expected passing review verdict to close task: {verdict_json}"
            ));
        }
        if review_wt.exists() {
            return Err(format!(
                "detached read-only review worktree {} was not cleaned up on close",
                review_wt.display()
            ));
        }

        // 9. `store verify-projections` passes across all 6 tables.
        let vp_out = run_cli(&["store", "verify-projections", "--json"], &[]);
        if !vp_out.status.success() {
            return Err("verify-projections failed".to_string());
        }
        let vp: Value = serde_json::from_slice(&vp_out.stdout).map_err(|e| e.to_string())?;
        if vp["ok"] != true {
            return Err(format!("verify-projections reported mismatches: {vp}"));
        }

        Ok(())
    })();

    server_task.abort();
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!(
            "sprint3_progressive_prime_submit_gates_readonly_review_worktree_and_session_tokens_e2e failed: {msg}"
        );
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn sprint4_reconcile_decisions_dag_and_hook_loop_guard_e2e() {
    let Some((host, user)) =
        scratch_socket_or_skip("sprint4_reconcile_decisions_dag_and_hook_loop_guard_e2e")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        return;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(DEFAULT_CLI_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect cli admin");
    let _driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let tmp = make_temp_dir("sprint4-e2e");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&state_dir).unwrap();
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        "[loop_guard]\nrepeat_window = 10\nrepeat_threshold = 3\nconsecutive_failure_threshold = 6\nmax_tool_calls = 100\n",
    )
    .unwrap();

    let run_cli = |args: &[&str], stdin_data: Option<&str>, extra_env: &[(&str, &str)]| {
        let mut cmd = Command::new(bin_path());
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_PG_USER", &user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_STATE_DIR", &state_dir)
            .env("HERDR_SOCKET_PATH", tmp.join("missing-herdr.sock"))
            .env_remove("QUARTERMASTER_TASK")
            .env_remove("QM_SESSION_TOKEN");
        for (k, v) in extra_env {
            cmd.env(k, v);
        }
        if let Some(body) = stdin_data {
            use std::io::Write;
            use std::process::Stdio;
            let mut child = cmd
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .stderr(Stdio::piped())
                .spawn()
                .expect("spawn quartermaster-rs with stdin");
            child
                .stdin
                .take()
                .unwrap()
                .write_all(body.as_bytes())
                .unwrap();
            child.wait_with_output().expect("wait child")
        } else {
            cmd.output().expect("run quartermaster-rs")
        }
    };

    // Init schema first.
    let init = run_cli(&["init"], None, &[]);
    assert!(
        init.status.success(),
        "init failed: {}",
        String::from_utf8_lossy(&init.stderr)
    );

    // 1. Create tasks for DAG critical-path ready ranking + unblock cascade.
    let leaf_out = run_cli(
        &["create", "P2 unrelated leaf", "-p", "2", "--json"],
        None,
        &[],
    );
    assert!(leaf_out.status.success());
    let leaf_id = serde_json::from_slice::<Value>(&leaf_out.stdout).unwrap()["id"]
        .as_str()
        .unwrap()
        .to_string();

    let blocker_out = run_cli(
        &["create", "P3 blocker for P0", "-p", "3", "--json"],
        None,
        &[],
    );
    assert!(blocker_out.status.success());
    let blocker_id = serde_json::from_slice::<Value>(&blocker_out.stdout).unwrap()["id"]
        .as_str()
        .unwrap()
        .to_string();

    let crit_out = run_cli(
        &[
            "create",
            "P0 critical launch",
            "-p",
            "0",
            "--dep",
            &blocker_id,
            "--json",
        ],
        None,
        &[],
    );
    assert!(crit_out.status.success());
    let crit_id = serde_json::from_slice::<Value>(&crit_out.stdout).unwrap()["id"]
        .as_str()
        .unwrap()
        .to_string();

    let ready_out = run_cli(&["ready", "--json"], None, &[]);
    assert!(ready_out.status.success());
    let ready: Value = serde_json::from_slice(&ready_out.stdout).unwrap();
    let ready_arr = ready.as_array().unwrap();
    assert_eq!(ready_arr[0]["id"].as_str().unwrap(), blocker_id);
    assert_eq!(ready_arr[0]["effective_priority"].as_i64(), Some(0));
    assert_eq!(ready_arr[1]["id"].as_str().unwrap(), leaf_id);

    // Close blocker -> plain output reports "Unblocked 1 task: <crit_id>".
    let close_out = run_cli(
        &[
            "close",
            &blocker_id,
            "--by-operator",
            "--reason",
            "landed prereq",
        ],
        None,
        &[],
    );
    assert!(close_out.status.success());
    let close_txt = String::from_utf8_lossy(&close_out.stdout);
    assert!(
        close_txt.contains(&format!("Unblocked 1 task: {crit_id}")),
        "expected unblock cascade line in close output, got:\n{close_txt}"
    );

    // 2. Seed decisions and verify `decision list/show/answer/withdraw`.
    admin
        .execute(
            "INSERT INTO qm.decisions (id, kind, task_id, subject, class, state, question) \
             VALUES \
               ('dec-aaaa11112222', 'decide', $1, 'Rollout mode', 1, 'open', 'Canary or blue-green?'), \
               ('dec-bbbb33334444', 'proposal', NULL, 'Obsolete RFC', 2, 'open', 'Keep old hook?')",
            &[&crit_id],
        )
        .await
        .expect("seed decisions");

    let list_out = run_cli(&["decision", "list", "--json"], None, &[]);
    assert!(list_out.status.success());
    assert_eq!(
        serde_json::from_slice::<Value>(&list_out.stdout)
            .unwrap()
            .as_array()
            .unwrap()
            .len(),
        2
    );

    let ans_out = run_cli(
        &[
            "decision",
            "answer",
            "dec-aaaa11112222",
            "Use",
            "canary",
            "--actor",
            "tj",
            "--json",
        ],
        None,
        &[],
    );
    assert!(ans_out.status.success());
    let ans_json: Value = serde_json::from_slice(&ans_out.stdout).unwrap();
    assert_eq!(ans_json["state"], "answered");
    assert_eq!(ans_json["answer"], "Use canary");

    let wd_out = run_cli(
        &[
            "decision",
            "withdraw",
            "dec-bbbb33334444",
            "--reason",
            "No longer needed",
            "--actor",
            "tj",
            "--json",
        ],
        None,
        &[],
    );
    assert!(wd_out.status.success());
    let wd_json: Value = serde_json::from_slice(&wd_out.stdout).unwrap();
    assert_eq!(wd_json["state"], "withdrawn");

    let list_after = run_cli(&["decision", "list", "--json"], None, &[]);
    assert!(list_after.status.success());
    assert!(serde_json::from_slice::<Value>(&list_after.stdout)
        .unwrap()
        .as_array()
        .unwrap()
        .is_empty());

    // 3. `review start --no-dispatch` defaults max_rounds to 3.
    let head = "1".repeat(40);
    let rev_out = run_cli(
        &[
            "review",
            "start",
            &crit_id,
            "--head",
            &head,
            "--reviewer-actor",
            "reviewer:codex",
            "--no-dispatch",
            "--json",
        ],
        None,
        &[],
    );
    assert!(
        rev_out.status.success(),
        "review start failed: {}",
        String::from_utf8_lossy(&rev_out.stderr)
    );
    let rev_json: Value = serde_json::from_slice(&rev_out.stdout).unwrap();
    assert_eq!(rev_json["loop_state"]["max_rounds"], 3);

    // 4. `msg hook` stall/thrash detector fires on 3rd identical failing call and records `task.thrashing`.
    let hook_stdin = r#"{"tool_name":"Bash","tool_input":{"command":"cargo test --lib"},"tool_response":{"exit_code":1}}"#;
    for attempt in 1..=3 {
        let out = run_cli(
            &[
                "msg",
                "hook",
                "--client",
                "claude",
                "--event",
                "post-tool-use",
                "--task",
                &crit_id,
                "--actor",
                "claude",
            ],
            Some(hook_stdin),
            &[],
        );
        assert!(out.status.success());
        let stdout = String::from_utf8_lossy(&out.stdout);
        if attempt < 3 {
            assert!(stdout.trim().is_empty(), "attempt {attempt} should be noop");
        } else {
            let parsed: Value = serde_json::from_str(stdout.trim()).unwrap();
            let ctx = parsed["hookSpecificOutput"]["additionalContext"]
                .as_str()
                .unwrap();
            assert!(ctx.contains("[QUARTERMASTER LOOP GUARD]"));
        }
    }

    let catchup_out = run_cli(&["catchup", "--json"], None, &[]);
    assert!(catchup_out.status.success());
    let catchup_json: Value = serde_json::from_slice(&catchup_out.stdout).unwrap();
    assert_eq!(catchup_json["thrashing_tasks"].as_array().unwrap().len(), 1);
    assert_eq!(catchup_json["thrashing_tasks"][0]["task_id"], crit_id);

    // 5. `reconcile --once --json` runs cleanly even when Herdr is unavailable (graceful DB settlement).
    let rec_out = run_cli(
        &["reconcile", "--once", "--concurrency", "4", "--json"],
        None,
        &[],
    );
    assert!(
        rec_out.status.success(),
        "reconcile --once failed: {}",
        String::from_utf8_lossy(&rec_out.stderr)
    );
    let rec_json: Value = serde_json::from_slice(&rec_out.stdout).unwrap();
    assert_eq!(rec_json["locked"], true);
    assert_eq!(rec_json["concurrency"], 4);
    assert_eq!(rec_json["thrashing_detected"], 1);

    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn sprint5_frontier_cli_receipts_handoff_trace_eval_and_candidates() {
    let Some((host, user)) =
        scratch_socket_or_skip("sprint5_frontier_cli_receipts_handoff_trace_eval_and_candidates")
    else {
        return;
    };
    if !ensure_database(&host, &user, DEFAULT_CLI_TEST_DB)
        .await
        .expect("ensure cli test database")
    {
        eprintln!(
            "skipping sprint5_frontier_cli_receipts_handoff_trace_eval_and_candidates: cannot connect to {host}"
        );
        return;
    }

    let mut admin_cfg = PgConfig::new();
    admin_cfg
        .host(&host)
        .user(&user)
        .dbname(DEFAULT_CLI_TEST_DB);
    let (admin, conn) = admin_cfg.connect(NoTls).await.expect("connect admin");
    tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLI_TEST_LOCK_KEY])
        .await
        .expect("acquire cli test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE;")
        .await
        .expect("drop qm schema");

    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let tmp = std::env::temp_dir().join(format!("qm-cli-sprint5-{}-{nanos}", std::process::id()));
    let repo_dir = tmp.join("demo-repo");
    let state_dir = tmp.join("state");
    fs::create_dir_all(&repo_dir).unwrap();
    fs::create_dir_all(&state_dir).unwrap();

    // Initialize a real git repo for `--capture` and `exec --receipt`.
    let git = |args: &[&str]| {
        let out = std::process::Command::new("git")
            .arg("-C")
            .arg(&repo_dir)
            .args(args)
            .output()
            .unwrap();
        assert!(out.status.success());
    };
    git(&["init", "-b", "main"]);
    git(&["config", "user.name", "Test"]);
    git(&["config", "user.email", "test@example.com"]);
    fs::write(repo_dir.join("main.rs"), "fn main() {}\n").unwrap();
    git(&["add", "main.rs"]);
    git(&["commit", "-m", "initial"]);

    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        format!(
            "herdr_socket = \"{}\"\n[repos]\ndemo = \"{}\"\n",
            tmp.join("absent.sock").display(),
            repo_dir.display()
        ),
    )
    .unwrap();

    let bin = env!("CARGO_BIN_EXE_quartermaster-rs");
    let run_cli = |args: &[&str], stdin_str: Option<&str>| -> std::process::Output {
        let mut cmd = std::process::Command::new(bin);
        cmd.args(args)
            .env("QM_PG_SOCKET", &host)
            .env("QM_PG_USER", &user)
            .env("QM_PG_DB", DEFAULT_CLI_TEST_DB)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_STATE_DIR", &state_dir)
            .env_remove("QUARTERMASTER_TASK")
            .env_remove("QM_SESSION_TOKEN")
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        if stdin_str.is_some() {
            cmd.stdin(Stdio::piped());
        } else {
            cmd.stdin(Stdio::null());
        }
        let mut child = cmd.spawn().expect("spawn cli");
        if let Some(s) = stdin_str {
            use std::io::Write;
            child
                .stdin
                .as_mut()
                .unwrap()
                .write_all(s.as_bytes())
                .unwrap();
        }
        child.wait_with_output().unwrap()
    };

    assert!(run_cli(&["init"], None).status.success());

    let created: Value = serde_json::from_slice(
        &run_cli(
            &[
                "create",
                "Sprint 5 CLI task",
                "--repo",
                "demo",
                "--acceptance",
                "- Command receipt passes",
                "--json",
            ],
            None,
        )
        .stdout,
    )
    .unwrap();
    let tid = created["id"].as_str().unwrap().to_string();

    // 1. T3.1: `exec --receipt` records a cryptographic receipt & `receipts` reads/verifies it.
    let exec_out = run_cli(
        &[
            "exec",
            "--task",
            &tid,
            "--receipt",
            "--cwd",
            &repo_dir.to_string_lossy(),
            "--actor",
            "claude",
            "--json",
            "--",
            "sh",
            "-c",
            "echo frontier-ok",
        ],
        None,
    );
    assert!(
        exec_out.status.success(),
        "exec --receipt failed: {}",
        String::from_utf8_lossy(&exec_out.stderr)
    );
    let exec_json: Value = serde_json::from_slice(&exec_out.stdout).unwrap();
    let art_id = exec_json["artifact"]["artifact_id"]
        .as_str()
        .unwrap()
        .to_string();
    assert!(art_id.starts_with("art-"));
    assert_eq!(exec_json["passed"], true);
    assert_eq!(exec_json["head_sha"].as_str().unwrap().len(), 40);

    let list_rec = run_cli(&["receipts", &tid, "--json"], None);
    assert!(list_rec.status.success());
    let recs: Value = serde_json::from_slice(&list_rec.stdout).unwrap();
    assert_eq!(recs.as_array().unwrap().len(), 1);
    assert_eq!(recs[0]["artifact_id"], art_id);

    let single_rec = run_cli(&["receipts", &art_id], None);
    assert!(single_rec.status.success());
    let single_txt = String::from_utf8_lossy(&single_rec.stdout);
    assert!(single_txt.contains("VERIFIED"));

    // 2. T3.4: `msg handoff --capture --failing-test ... --receipt ...` captures WIP git state.
    fs::write(
        repo_dir.join("main.rs"),
        "fn main() { println!(\"wip\"); }\n",
    )
    .unwrap();
    let ho_out = run_cli(
        &[
            "msg",
            "handoff",
            &tid,
            "Captured WIP state",
            "--proven",
            "builds cleanly",
            "--unproven",
            "edge test pending",
            "--stopped",
            "main.rs:1",
            "--worktree",
            &repo_dir.to_string_lossy(),
            "--capture",
            "--failing-test",
            "edge_test",
            "--receipt",
            &art_id,
            "--no-doorbell",
            "--json",
        ],
        None,
    );
    assert!(
        ho_out.status.success(),
        "msg handoff --capture failed: {}",
        String::from_utf8_lossy(&ho_out.stderr)
    );
    let ho_json: Value = serde_json::from_slice(&ho_out.stdout).unwrap();
    let ho_id = ho_json["message"]["id"].as_str().unwrap().to_string();
    assert!(ho_json["message"]["metadata"]["diffstat"]
        .as_str()
        .unwrap()
        .contains("main.rs"));
    assert!(ho_json["message"]["metadata"]["wip_patch"]
        .as_str()
        .unwrap()
        .contains("println!(\"wip\")"));
    assert_eq!(
        ho_json["message"]["metadata"]["failing_tests"][0],
        "edge_test"
    );
    assert_eq!(ho_json["message"]["metadata"]["receipt_ids"][0], art_id);

    let ho_show = run_cli(&["msg", "show", &ho_id], None);
    assert!(ho_show.status.success());
    let ho_show_txt = String::from_utf8_lossy(&ho_show.stdout);
    assert!(ho_show_txt.contains("Failing:  edge_test"));
    assert!(ho_show_txt.contains("WIP Patch: sha256="));

    // 3. T3.1: `close --eval --require-receipts` rejects prose source and accepts bound `art-...` receipt!
    let prose_eval = r#"{"criteria":[{"criterion":"Command receipt passes","status":"passed","evidence":"trust me","source":"terminal"}]}"#;
    let close_bad = run_cli(
        &[
            "close",
            &tid,
            "--eval",
            "-",
            "--require-receipts",
            "--actor",
            "verifier",
        ],
        Some(prose_eval),
    );
    assert!(!close_bad.status.success());

    let bound_eval = format!(
        r#"{{"criteria":[{{"criterion":"Command receipt passes","status":"passed","evidence":"sh echoed frontier-ok","source":"{art_id}"}}]}}"#
    );
    let close_ok = run_cli(
        &[
            "close",
            &tid,
            "--eval",
            "-",
            "--require-receipts",
            "--actor",
            "verifier",
            "--json",
        ],
        Some(&bound_eval),
    );
    assert!(
        close_ok.status.success(),
        "close --eval --require-receipts failed: {}",
        String::from_utf8_lossy(&close_ok.stderr)
    );
    let close_json: Value = serde_json::from_slice(&close_ok.stdout).unwrap();
    assert_eq!(close_json["closed"], true);
    assert_eq!(
        close_json["verdict"]["evidence"]["bound_artifacts"][0]["artifact_id"],
        art_id
    );

    // 4. T3.3: `trace --format jsonl`, `trace --format otel`, and `eval --format json`.
    let trace_jsonl = run_cli(&["trace", &tid, "--format", "jsonl"], None);
    assert!(trace_jsonl.status.success());
    let jlines: Vec<&str> = std::str::from_utf8(&trace_jsonl.stdout)
        .unwrap()
        .lines()
        .collect();
    assert!(jlines.len() >= 3);
    for l in &jlines {
        let v: Value = serde_json::from_str(l).unwrap();
        assert_eq!(v["trace_id"].as_str().unwrap().len(), 32);
    }

    let trace_otel = run_cli(&["trace", &tid, "--format", "otel"], None);
    assert!(trace_otel.status.success());
    let otel_json: Value = serde_json::from_slice(&trace_otel.stdout).unwrap();
    assert!(
        otel_json["resourceSpans"][0]["scopeSpans"][0]["spans"]
            .as_array()
            .unwrap()
            .len()
            >= 3
    );

    let eval_out = run_cli(&["eval", "--repo", "demo", "--format", "json"], None);
    assert!(eval_out.status.success());
    let eval_json: Value = serde_json::from_slice(&eval_out.stdout).unwrap();
    assert_eq!(eval_json["tasks_total"], 1);
    assert_eq!(eval_json["tasks_closed"], 1);
    assert_eq!(eval_json["total_command_receipts"], 1);

    // 5. T3.2: `candidates status --json` succeeds cleanly on read-only Store.
    let cand_status = run_cli(&["candidates", "status", "--all", "--json"], None);
    assert!(cand_status.status.success());
    assert!(serde_json::from_slice::<Value>(&cand_status.stdout)
        .unwrap()
        .is_array());

    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLI_TEST_LOCK_KEY])
        .await;
}
