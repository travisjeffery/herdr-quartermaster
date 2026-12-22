use std::fs;
use std::io::Write;
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::{SystemTime, UNIX_EPOCH};

use qm_store::{clean_posix_path, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER};
use serde_json::Value;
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
fn write_commands_refuse_live_db_without_override() {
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
    ] {
        let out = Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
            .env("QM_PG_DB", DEFAULT_PG_DB)
            .env_remove("QM_ALLOW_LIVE_WRITES")
            .output()
            .expect("spawn quartermaster-rs");

        assert!(
            !out.status.success(),
            "expected live-write refusal for {args:?}, got success"
        );
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(
            stderr.contains("QM_ALLOW_LIVE_WRITES=1") && stderr.contains("quartermaster"),
            "expected live-write guard error for {args:?}, got stderr: {stderr}"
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
            .env_remove("QM_ALLOW_LIVE_WRITES")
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
        if init_json["max_version"] != 1 {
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
            || doc["schema"]["max_version"] != 1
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
            .env_remove("QM_ALLOW_LIVE_WRITES")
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
            .env_remove("QM_ALLOW_LIVE_WRITES")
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
