use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::{SystemTime, UNIX_EPOCH};

use qm_store::{ConnectConfig, Store, StoreError, DEFAULT_PG_SOCKET, DEFAULT_PG_USER};
use serde_json::Value;

const DEFAULT_SCRATCH_DB: &str = "quartermaster_phase0";

fn bin_path() -> &'static str {
    env!("CARGO_BIN_EXE_quartermaster-rs")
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

fn make_temp_dir(tag: &str) -> std::path::PathBuf {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!("qm-cli-{tag}-{}-{nanos}", std::process::id()));
    fs::create_dir_all(&dir).unwrap();
    dir
}

#[test]
fn missing_db_exits_nonzero_with_plain_error() {
    for args in [&["tasks"][..], &["doctor"][..], &["catchup"][..]] {
        let out = Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
            .env("QM_PG_DB", "quartermaster_phase0")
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
fn invalid_status_exits_nonzero_without_connecting() {
    let out = Command::new(bin_path())
        .args(["tasks", "--status", "not_a_real_status"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .output()
        .expect("spawn quartermaster-rs");

    assert!(!out.status.success());
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("invalid task status"),
        "expected invalid task status message, got: {stderr}"
    );
}

#[tokio::test]
async fn cli_commands_against_phase0_clone() {
    let cfg = scratch_config();
    match Store::connect(cfg.clone()).await {
        Ok(_) => {}
        Err(StoreError::CannotConnect { detail, .. }) => {
            eprintln!(
                "skipping cli_commands_against_phase0_clone: could not connect to postgres (host={}, dbname={}): {detail}",
                cfg.host, cfg.dbname
            );
            return;
        }
        Err(err) => panic!("unexpected connect error: {err}"),
    }

    let snap_path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../qm-store/tests/fixtures/store_snapshot.json");
    let snap: Value =
        serde_json::from_str(&fs::read_to_string(&snap_path).expect("read store_snapshot.json"))
            .expect("parse store_snapshot.json");

    let tmp = make_temp_dir("clone");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        r#"
repo = "/tmp/repo"
unknown_flag = true

[repos]
herdr-quartermaster = "/tmp/herdr-quartermaster"
infra = "/tmp/infra"

[profiles]
default = "Be careful."

[profiles.own]
repos = ["herdr-quartermaster"]
text = "Personal repo profile."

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
    fs::write(
        sched_dir.join("daily-distill.md.bak-20261218"),
        "backup must be ignored\n",
    )
    .unwrap();
    fs::write(sched_dir.join("custom-only.md"), "Custom schedule\n").unwrap();

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &cfg.host)
            .env("QM_PG_DB", &cfg.dbname)
            .env("QM_PG_USER", &cfg.user)
            .env("QM_CONFIG", &cfg_path)
            .env("QM_SCHEDULES_DIR", &sched_dir)
            .output()
            .expect("spawn quartermaster-rs")
    };

    // 1. doctor --json: 32/32 plan digests, schema 16, counts match snapshot, config parses.
    let doctor_out = run_cli(&["doctor", "--json"]);
    assert!(
        doctor_out.status.success(),
        "doctor failed: stderr={}",
        String::from_utf8_lossy(&doctor_out.stderr)
    );
    let doctor: Value = serde_json::from_slice(&doctor_out.stdout).expect("parse doctor json");
    assert_eq!(doctor["ok"], true);
    assert_eq!(doctor["connection"]["read_only"], true);
    assert_eq!(doctor["schema"]["max_version"], 16);
    assert_eq!(doctor["counts"]["tasks"], snap["counts"]["tasks"]);
    assert_eq!(doctor["counts"]["notes"], snap["counts"]["task_notes"]);
    assert_eq!(doctor["counts"]["plans"], snap["counts"]["execution_plans"]);
    assert_eq!(
        doctor["counts"]["delegations"],
        snap["counts"]["delegations"]
    );
    assert_eq!(doctor["config"]["ok"], true);
    assert_eq!(doctor["digest_check"]["total"], 32);
    assert_eq!(doctor["digest_check"]["matched"], 32);
    assert_eq!(
        doctor["digest_check"]["mismatches"]
            .as_array()
            .unwrap()
            .len(),
        0
    );

    // Human doctor output succeeds as well.
    let doctor_human = run_cli(&["doctor"]);
    assert!(doctor_human.status.success());
    let doctor_txt = String::from_utf8_lossy(&doctor_human.stdout);
    assert!(doctor_txt.contains("32/32 matched"));

    // 2. tasks --json and --limit
    let tasks_out = run_cli(&["tasks", "--json"]);
    assert!(tasks_out.status.success());
    let tasks: Vec<Value> = serde_json::from_slice(&tasks_out.stdout).expect("parse tasks json");
    assert!(!tasks.is_empty());
    assert!(tasks.iter().all(|t| t["status"] != "closed"));

    let limited_out = run_cli(&["tasks", "--limit", "5", "--json"]);
    assert!(limited_out.status.success());
    let limited: Vec<Value> =
        serde_json::from_slice(&limited_out.stdout).expect("parse limited tasks json");
    assert_eq!(limited.len(), 5);

    let all_out = run_cli(&["tasks", "--status", "all", "--json"]);
    assert!(all_out.status.success());
    let all_tasks: Vec<Value> =
        serde_json::from_slice(&all_out.stdout).expect("parse all tasks json");
    assert_eq!(
        all_tasks.len() as i64,
        snap["counts"]["tasks"].as_i64().unwrap()
    );

    // 3. task <id> --json
    let first_id = tasks[0]["id"].as_str().unwrap();
    let detail_out = run_cli(&["task", first_id, "--notes-limit", "3", "--json"]);
    assert!(detail_out.status.success());
    let detail: Value = serde_json::from_slice(&detail_out.stdout).expect("parse task json");
    assert_eq!(detail["id"], first_id);
    assert!(detail["notes"].as_array().unwrap().len() <= 3);

    let missing_out = run_cli(&["task", "no-such-task-99999"]);
    assert!(!missing_out.status.success());
    assert!(String::from_utf8_lossy(&missing_out.stderr).contains("task not found"));

    // 4. catchup --json
    let catchup_out = run_cli(&["catchup", "--json"]);
    assert!(catchup_out.status.success());
    let catchup: Value = serde_json::from_slice(&catchup_out.stdout).expect("parse catchup json");
    assert_eq!(catchup["total_non_closed"], tasks.len() as i64);
    assert_eq!(catchup["recently_closed"].as_array().unwrap().len(), 10);

    // 5. schedules --json
    let sched_out = run_cli(&["schedules", "--json"]);
    assert!(sched_out.status.success());
    let schedules: Vec<Value> =
        serde_json::from_slice(&sched_out.stdout).expect("parse schedules json");
    assert!(schedules
        .iter()
        .any(|s| s["name"] == "daily-distill" && s["configured"] == true));
    assert!(schedules
        .iter()
        .any(|s| s["name"] == "custom-only" && s["configured"] == true));
    assert!(!schedules
        .iter()
        .any(|s| s["name"].as_str().unwrap().contains(".bak-")));

    let _ = fs::remove_dir_all(&tmp);
}
