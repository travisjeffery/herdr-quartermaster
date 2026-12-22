use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::{SystemTime, UNIX_EPOCH};

use qm_store::{
    ConnectConfig, Store, StoreError, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
};
use serde_json::Value;
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_SCRATCH_DB: &str = "quartermaster_phase0";
const PHASE0_TEST_LOCK_KEY: i64 = 0x514d_5048_4153_4532;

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

#[test]
fn status_closed_refused_cleanly_without_connecting() {
    let out = Command::new(bin_path())
        .args(["status", "t-12345", "closed"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .env("QM_PG_DB", "quartermaster_phase0")
        .output()
        .expect("spawn quartermaster-rs");

    assert!(!out.status.success());
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("phase 3"),
        "expected phase 3 close refusal message, got: {stderr}"
    );
}

#[test]
fn write_commands_refuse_live_db_without_override() {
    for args in [
        &["create", "Should not write"][..],
        &["note", "t-1", "hello"][..],
        &["status", "t-1", "blocked"][..],
        &["claim", "t-1", "--actor", "tester"][..],
        &["unclaim", "t-1"][..],
        &["label", "add", "t-1", "next"][..],
        &["dep", "add", "t-1", "t-2"][..],
        &["hold", "set", "t-1", "--reason", "wait"][..],
        &["lease", "acquire", "iac:x", "--task", "t-1"][..],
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

async fn connect_lock_client(
    cfg: &ConnectConfig,
    read_only: bool,
) -> (tokio_postgres::Client, tokio::task::JoinHandle<()>) {
    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&cfg.host);
    pg_cfg.dbname(&cfg.dbname);
    pg_cfg.user(&cfg.user);
    if read_only {
        pg_cfg.options("-c default_transaction_read_only=on");
    }
    let (client, conn) = pg_cfg.connect(NoTls).await.expect("connect lock client");
    let task = tokio::spawn(async move {
        let _ = conn.await;
    });
    (client, task)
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

    let (lock_client, _lock_task) = connect_lock_client(&cfg, true).await;
    lock_client
        .execute(
            "SELECT pg_advisory_lock_shared($1)",
            &[&PHASE0_TEST_LOCK_KEY],
        )
        .await
        .expect("acquire shared advisory lock");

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
    let _ = lock_client
        .execute(
            "SELECT pg_advisory_unlock_shared($1)",
            &[&PHASE0_TEST_LOCK_KEY],
        )
        .await;
}

#[tokio::test]
async fn cli_write_lifecycle_against_phase0_clone() {
    let cfg = scratch_config();
    assert_ne!(
        cfg.dbname, DEFAULT_PG_DB,
        "CLI write test must never run against live database"
    );
    match Store::connect_writer(cfg.clone()).await {
        Ok(_) => {}
        Err(StoreError::CannotConnect { detail, .. }) => {
            eprintln!(
                "skipping cli_write_lifecycle_against_phase0_clone: could not connect to postgres (host={}, dbname={}): {detail}",
                cfg.host, cfg.dbname
            );
            return;
        }
        Err(err) => panic!("unexpected writer connect error: {err}"),
    }

    let (admin, _admin_task) = connect_lock_client(&cfg, false).await;
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&PHASE0_TEST_LOCK_KEY])
        .await
        .expect("acquire exclusive advisory lock");

    let start_event_seq: i64 = admin
        .query_one("SELECT COALESCE(MAX(seq), 0) FROM qm_core.events", &[])
        .await
        .unwrap()
        .get(0);
    let start_journal_id: i64 = admin
        .query_one(
            "SELECT COALESCE(MAX(id), 0) FROM qm_core.journal_entries",
            &[],
        )
        .await
        .unwrap()
        .get(0);

    let tmp = make_temp_dir("write");
    let cfg_path = tmp.join("config.toml");
    fs::write(
        &cfg_path,
        r#"
repo = "/tmp/my-app"

[repos]
my-app = "/tmp/my-app"
infra = "/tmp/infra"

[repo_prefixes]
my-app = "p2app"
infra = "p2inf"
"#,
    )
    .unwrap();

    let mut created_tasks: Vec<String> = Vec::new();
    let test_lease_res = "iac:p2-cli-stack";

    let run_cli = |args: &[&str]| {
        Command::new(bin_path())
            .args(args)
            .env("QM_PG_SOCKET", &cfg.host)
            .env("QM_PG_DB", &cfg.dbname)
            .env("QM_PG_USER", &cfg.user)
            .env("QM_CONFIG", &cfg_path)
            .env_remove("QM_ALLOW_LIVE_WRITES")
            .env_remove("QUARTERMASTER_TASK")
            .env_remove("QUARTERMASTER_BEAD")
            .output()
            .expect("spawn quartermaster-rs")
    };

    let res: Result<(), String> = (|| {
        // 1. Create parent task in infra repo (--json); verify stderr announces target socket + db
        let create_out = run_cli(&[
            "create",
            "CLI lifecycle parent",
            "--repo",
            "infra",
            "-p",
            "P1",
            "-t",
            "feature",
            "-d",
            "Description body",
            "--acceptance",
            "- round trips cleanly",
            "-l",
            "next,p2-smoke",
            "--json",
        ]);
        if !create_out.status.success() {
            return Err(format!(
                "create failed: stderr={}",
                String::from_utf8_lossy(&create_out.stderr)
            ));
        }
        let create_stderr = String::from_utf8_lossy(&create_out.stderr);
        if !create_stderr.contains(&cfg.host) || !create_stderr.contains(&cfg.dbname) {
            return Err(format!(
                "write command must print target socket+db on non-default db, got stderr: {create_stderr}"
            ));
        }
        let parent: Value =
            serde_json::from_slice(&create_out.stdout).map_err(|e| e.to_string())?;
        let parent_id = parent["id"]
            .as_str()
            .ok_or("missing parent id")?
            .to_string();
        created_tasks.push(parent_id.clone());
        if !parent_id.starts_with("p2inf-") {
            return Err(format!("expected p2inf- prefix, got {parent_id}"));
        }
        if parent["priority"] != 1
            || parent["issue_type"] != "feature"
            || parent["repo"] != "infra"
            || parent["acceptance_criteria"] != "- round trips cleanly"
        {
            return Err(format!("unexpected parent json: {parent}"));
        }

        // 2. Create child task (plain language output) -> dotted <parent>.1
        let child_out = run_cli(&["create", "CLI child", "--parent", &parent_id]);
        if !child_out.status.success() {
            return Err(format!(
                "create child failed: {}",
                String::from_utf8_lossy(&child_out.stderr)
            ));
        }
        let child_id = format!("{parent_id}.1");
        created_tasks.push(child_id.clone());
        let child_stdout = String::from_utf8_lossy(&child_out.stdout);
        if !child_stdout.contains(&child_id) || !child_stdout.contains("status=open") {
            return Err(format!("unexpected create plain output: {child_stdout}"));
        }

        // 3. Notes: add two notes and verify newest-first order via `task <id> --json`
        let n1 = run_cli(&[
            "note", &parent_id, "first", "note", "--actor", "cli-a", "--json",
        ]);
        if !n1.status.success() {
            return Err(format!(
                "note 1 failed: {}",
                String::from_utf8_lossy(&n1.stderr)
            ));
        }
        let n2 = run_cli(&["note", &parent_id, "second note", "--actor", "cli-b"]);
        if !n2.status.success() {
            return Err(format!(
                "note 2 failed: {}",
                String::from_utf8_lossy(&n2.stderr)
            ));
        }
        let show_out = run_cli(&["task", &parent_id, "--json"]);
        if !show_out.status.success() {
            return Err(format!(
                "task show failed: {}",
                String::from_utf8_lossy(&show_out.stderr)
            ));
        }
        let shown: Value = serde_json::from_slice(&show_out.stdout).map_err(|e| e.to_string())?;
        let notes = shown["notes"].as_array().ok_or("missing notes array")?;
        if notes.len() != 2
            || notes[0]["seq"] != 2
            || notes[0]["body"] != "second note"
            || notes[1]["seq"] != 1
        {
            return Err(format!("notes not newest-first: {notes:?}"));
        }

        // 4. Status transitions + close refusal
        let st_out = run_cli(&["status", &parent_id, "blocked", "--json"]);
        if !st_out.status.success() {
            return Err(format!(
                "status blocked failed: {}",
                String::from_utf8_lossy(&st_out.stderr)
            ));
        }
        let st_json: Value = serde_json::from_slice(&st_out.stdout).map_err(|e| e.to_string())?;
        if st_json["status"] != "blocked" {
            return Err(format!("unexpected status json: {st_json}"));
        }
        let close_out = run_cli(&["status", &parent_id, "closed"]);
        if close_out.status.success() {
            return Err("status closed unexpectedly succeeded".to_string());
        }

        // 5. Claim, double-claim refusal, unclaim
        let cl1 = run_cli(&["claim", &parent_id, "--actor", "worker-1", "--json"]);
        if !cl1.status.success() {
            return Err(format!(
                "claim 1 failed: {}",
                String::from_utf8_lossy(&cl1.stderr)
            ));
        }
        let cl1_json: Value = serde_json::from_slice(&cl1.stdout).map_err(|e| e.to_string())?;
        if cl1_json["status"] != "in_progress" || cl1_json["assignee"] != "worker-1" {
            return Err(format!("unexpected claim json: {cl1_json}"));
        }
        let cl2 = run_cli(&["claim", &parent_id, "--actor", "worker-2"]);
        if cl2.status.success() {
            return Err("double claim unexpectedly succeeded".to_string());
        }
        if !String::from_utf8_lossy(&cl2.stderr).contains("already claimed by worker-1") {
            return Err(format!(
                "unexpected double claim stderr: {}",
                String::from_utf8_lossy(&cl2.stderr)
            ));
        }
        let uncl = run_cli(&["unclaim", &parent_id, "--json"]);
        if !uncl.status.success() {
            return Err(format!(
                "unclaim failed: {}",
                String::from_utf8_lossy(&uncl.stderr)
            ));
        }
        let uncl_json: Value = serde_json::from_slice(&uncl.stdout).map_err(|e| e.to_string())?;
        if uncl_json["status"] != "open" || uncl_json["assignee"] != "" {
            return Err(format!("unexpected unclaim json: {uncl_json}"));
        }

        // 6. Labels add / list / remove
        let lbl_add = run_cli(&["label", "add", &parent_id, "urgent", "--json"]);
        if !lbl_add.status.success() {
            return Err(format!(
                "label add failed: {}",
                String::from_utf8_lossy(&lbl_add.stderr)
            ));
        }
        let lbl_list = run_cli(&["label", "list", &parent_id, "--json"]);
        if !lbl_list.status.success() {
            return Err(format!(
                "label list failed: {}",
                String::from_utf8_lossy(&lbl_list.stderr)
            ));
        }
        let labels_val: Vec<String> =
            serde_json::from_slice(&lbl_list.stdout).map_err(|e| e.to_string())?;
        if !labels_val.contains(&"urgent".to_string()) {
            return Err(format!("urgent missing from labels: {labels_val:?}"));
        }
        let lbl_rm = run_cli(&["label", "remove", &parent_id, "urgent", "--json"]);
        if !lbl_rm.status.success() {
            return Err(format!(
                "label remove failed: {}",
                String::from_utf8_lossy(&lbl_rm.stderr)
            ));
        }

        // 7. Deps add + remove
        let dep_add = run_cli(&[
            "dep", "add", &child_id, &parent_id, "--type", "blocks", "--json",
        ]);
        if !dep_add.status.success() {
            return Err(format!(
                "dep add failed: {}",
                String::from_utf8_lossy(&dep_add.stderr)
            ));
        }
        let dep_rm = run_cli(&[
            "dep", "remove", &child_id, &parent_id, "--type", "blocks", "--json",
        ]);
        if !dep_rm.status.success() {
            return Err(format!(
                "dep remove failed: {}",
                String::from_utf8_lossy(&dep_rm.stderr)
            ));
        }

        // 8. Holds set / show / list / clear
        let hold_set = run_cli(&[
            "hold",
            "set",
            &parent_id,
            "--reason",
            "freeze window",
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
        let hold_show = run_cli(&["hold", "show", &parent_id, "--json"]);
        let hold_val: Value =
            serde_json::from_slice(&hold_show.stdout).map_err(|e| e.to_string())?;
        if hold_val["task_id"] != parent_id || hold_val["reason"] != "freeze window" {
            return Err(format!("unexpected hold show json: {hold_val}"));
        }
        let hold_clear = run_cli(&["hold", "clear", &parent_id, "--json"]);
        let clear_val: Value =
            serde_json::from_slice(&hold_clear.stdout).map_err(|e| e.to_string())?;
        if clear_val["cleared"] != true {
            return Err(format!("unexpected hold clear json: {clear_val}"));
        }

        // 9. Leases acquire / second-holder block / show / renew / release / re-acquire fencing++
        let acq1 = run_cli(&[
            "lease",
            "acquire",
            test_lease_res,
            "--task",
            &parent_id,
            "--ttl",
            "15m",
            "--purpose",
            "apply stage 1",
            "--json",
        ]);
        if !acq1.status.success() {
            return Err(format!(
                "lease acquire 1 failed: {}",
                String::from_utf8_lossy(&acq1.stderr)
            ));
        }
        let acq1_json: Value = serde_json::from_slice(&acq1.stdout).map_err(|e| e.to_string())?;
        let lease_id = acq1_json["id"]
            .as_str()
            .ok_or("missing lease id")?
            .to_string();
        if acq1_json["outcome"] != "acquired" || acq1_json["fencing"] != 1 {
            return Err(format!("unexpected lease acquire json: {acq1_json}"));
        }

        let acq_blocked = run_cli(&["lease", "acquire", test_lease_res, "--task", &child_id]);
        if acq_blocked.status.success() {
            return Err("second lease holder unexpectedly acquired".to_string());
        }
        if !String::from_utf8_lossy(&acq_blocked.stderr).contains("lease_held") {
            return Err(format!(
                "expected lease_held error, got: {}",
                String::from_utf8_lossy(&acq_blocked.stderr)
            ));
        }

        let show_lease = run_cli(&["lease", "show", test_lease_res, "--json"]);
        if !show_lease.status.success() {
            return Err(format!(
                "lease show failed: {}",
                String::from_utf8_lossy(&show_lease.stderr)
            ));
        }
        let renew = run_cli(&[
            "lease", "renew", &lease_id, "--task", &parent_id, "--ttl", "30m", "--json",
        ]);
        if !renew.status.success() {
            return Err(format!(
                "lease renew failed: {}",
                String::from_utf8_lossy(&renew.stderr)
            ));
        }
        let renew_json: Value = serde_json::from_slice(&renew.stdout).map_err(|e| e.to_string())?;
        if renew_json["outcome"] != "renewed" || renew_json["fencing"] != 1 {
            return Err(format!("unexpected renew json: {renew_json}"));
        }

        let rel = run_cli(&[
            "lease", "release", &lease_id, "--task", &parent_id, "--json",
        ]);
        if !rel.status.success() {
            return Err(format!(
                "lease release failed: {}",
                String::from_utf8_lossy(&rel.stderr)
            ));
        }
        let acq2 = run_cli(&[
            "lease",
            "acquire",
            test_lease_res,
            "--task",
            &child_id,
            "--json",
        ]);
        if !acq2.status.success() {
            return Err(format!(
                "lease re-acquire failed: {}",
                String::from_utf8_lossy(&acq2.stderr)
            ));
        }
        let acq2_json: Value = serde_json::from_slice(&acq2.stdout).map_err(|e| e.to_string())?;
        if acq2_json["fencing"] != 2 {
            return Err(format!(
                "expected fencing 2 after release, got: {acq2_json}"
            ));
        }

        Ok(())
    })();

    // Unconditional cleanup before releasing exclusive advisory lock
    let _ = admin
        .execute(
            "DELETE FROM qm_core.events WHERE seq > $1",
            &[&start_event_seq],
        )
        .await;
    let _ = admin
        .execute(
            "DELETE FROM qm_core.journal_entries WHERE id > $1",
            &[&start_journal_id],
        )
        .await;
    let _ = admin
        .execute(
            "DELETE FROM qm_core.resource_leases WHERE resource = $1",
            &[&test_lease_res],
        )
        .await;
    for id in created_tasks.iter().rev() {
        let _ = admin
            .execute("DELETE FROM qm_core.tasks WHERE id = $1", &[id])
            .await;
    }
    let _ = fs::remove_dir_all(&tmp);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&PHASE0_TEST_LOCK_KEY])
        .await;

    if let Err(msg) = res {
        panic!("cli_write_lifecycle_against_phase0_clone failed: {msg}");
    }
}
