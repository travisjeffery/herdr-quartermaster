use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Mutex;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_herdr::{
    AgentInfo, BoxFuture, HerdrBackend, HerdrError, OpenPaneRequest, OpenedPane, ReadinessPolicy,
    RunningAgent, StartAgentRequest, StartedAgent, WorktreePrep,
};
use qm_schedule_runner::{
    execute_schedule_dry_run, execute_schedule_run, execute_schedule_run_with_policy,
    ScheduleRunRequest, ScheduleWorktreePreparer,
};
use qm_store::{
    clean_posix_path, ConnectConfig, QmConfig, Store, WriteStore, DEFAULT_PG_DB, DEFAULT_PG_SOCKET,
    DEFAULT_PG_USER, EVENT_SCHEDULE_EVALUATED, EVENT_TASK_DISPATCHED, QM_WORKER_TASK_ENV,
    SCHEDULE_OUTCOME_CREATED, SCHEDULE_OUTCOME_DISABLED, SCHEDULE_OUTCOME_DISPATCHED,
    SCHEDULE_OUTCOME_ERROR, SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const RUNNER_TEST_DB: &str = "quartermaster_v1_schedule_runner_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const RUNNER_LOCK_KEY: i64 = 0x514d_5631_5343_4844;

fn bin_path() -> &'static str {
    env!("CARGO_BIN_EXE_qm-schedule-runner")
}

fn make_temp_dir(tag: &str) -> PathBuf {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!(
        "qm-sched-runner-{tag}-{}-{nanos}",
        std::process::id()
    ));
    fs::create_dir_all(&dir).unwrap();
    dir
}

#[derive(Default)]
struct FakeHerdrState {
    open_requests: Vec<OpenPaneRequest>,
    start_requests: Vec<StartAgentRequest>,
    prompts: Vec<(String, String)>,
    fail_next_start: Option<String>,
    fail_start_pane_busy_remaining: usize,
    fail_start_pane_busy_forever: bool,
    fail_prompt_pane_busy_remaining: usize,
    next_ws: usize,
}

#[derive(Default)]
struct FakeHerdr {
    state: Mutex<FakeHerdrState>,
}

impl HerdrBackend for FakeHerdr {
    fn find_running_agent<'a>(
        &'a self,
        _agent_name: &'a str,
        _recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        let opened = {
            let mut st = self.state.lock().unwrap();
            st.open_requests.push(req.clone());
            st.next_ws += 1;
            let n = st.next_ws;
            OpenedPane {
                workspace_id: format!("sw{n}"),
                tab_id: Some(format!("sw{n}:t1")),
                pane_id: format!("sw{n}:p1"),
                reused_workspace: false,
            }
        };
        Box::pin(async move { Ok(opened) })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        let res = {
            let mut st = self.state.lock().unwrap();
            st.start_requests.push(req.clone());
            let fail_busy = if st.fail_start_pane_busy_forever {
                true
            } else if st.fail_start_pane_busy_remaining > 0 {
                st.fail_start_pane_busy_remaining -= 1;
                true
            } else {
                false
            };
            if fail_busy {
                Err(HerdrError::Rpc {
                    method: "agent.start".to_string(),
                    code: "agent_pane_busy".to_string(),
                    message: format!(
                        "agent target pane {} is not an available shell",
                        req.pane_id
                    ),
                })
            } else if let Some(msg) = st.fail_next_start.take() {
                Err(HerdrError::Rpc {
                    method: "agent.start".to_string(),
                    code: "agent_blocked".to_string(),
                    message: msg,
                })
            } else {
                Ok(StartedAgent {
                    agent: AgentInfo {
                        name: Some(req.agent_name.clone()),
                        agent: Some(req.kind.clone()),
                        agent_status: "idle".to_string(),
                        pane_id: req.pane_id.clone(),
                        tab_id: "sw1:t1".to_string(),
                        workspace_id: "sw1".to_string(),
                        cwd: st.open_requests.last().map(|r| r.worktree_path.clone()),
                        focused: false,
                        state_change_seq: 1,
                    },
                    argv: req.args.clone(),
                })
            }
        };
        Box::pin(async move { res })
    }

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        let res = {
            let mut st = self.state.lock().unwrap();
            if st.fail_prompt_pane_busy_remaining > 0 {
                st.fail_prompt_pane_busy_remaining -= 1;
                Err(HerdrError::Rpc {
                    method: "agent.prompt".to_string(),
                    code: "agent_pane_busy".to_string(),
                    message: "target pane is busy".to_string(),
                })
            } else {
                st.prompts.push((target.to_string(), text.to_string()));
                Ok(())
            }
        };
        Box::pin(async move { res })
    }

    fn focus_dispatch<'a>(
        &'a self,
        _workspace_id: &'a str,
        _pane_id: &'a str,
        agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        let target = format!("agent:{agent_name}");
        Box::pin(async move { Ok(target) })
    }
}

struct FakeWorktrees {
    root: PathBuf,
    calls: Mutex<Vec<String>>,
}

impl ScheduleWorktreePreparer for FakeWorktrees {
    fn prepare(
        &self,
        _repo_path: &Path,
        _worktree_root: &Path,
        branch_prefix: &str,
        _base_branch: &str,
        task_id: &str,
        _task_title: &str,
    ) -> Result<WorktreePrep, HerdrError> {
        self.calls.lock().unwrap().push(task_id.to_string());
        let p = self.root.join(task_id);
        fs::create_dir_all(&p).unwrap();
        Ok(WorktreePrep {
            path: p,
            branch: format!("{branch_prefix}{task_id}"),
            reused: false,
        })
    }
}

async fn setup_runner_db(
    test_name: &str,
) -> Option<(
    Store,
    WriteStore,
    tokio_postgres::Client,
    tokio::task::JoinHandle<()>,
)> {
    let host = match std::env::var("QM_PG_SOCKET") {
        Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
        _ => {
            eprintln!("skipping {test_name}: QM_PG_SOCKET not set");
            return None;
        }
    };
    assert_ne!(
        clean_posix_path(&host),
        clean_posix_path(DEFAULT_PG_SOCKET),
        "runner tests must never target the live socket"
    );
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());

    let mut admin_cfg = PgConfig::new();
    admin_cfg.host(&host);
    admin_cfg.dbname("postgres");
    admin_cfg.user(&user);
    let Ok((pg, conn)) = admin_cfg.connect(NoTls).await else {
        eprintln!("skipping {test_name}: cannot connect to {host}");
        return None;
    };
    let pg_driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    pg.execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
        .await
        .unwrap();
    if pg
        .query_opt(
            "SELECT 1 FROM pg_database WHERE datname = $1",
            &[&RUNNER_TEST_DB],
        )
        .await
        .unwrap()
        .is_none()
    {
        pg.batch_execute(&format!("CREATE DATABASE \"{RUNNER_TEST_DB}\""))
            .await
            .unwrap();
    }
    let _ = pg
        .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
        .await;
    drop(pg);
    let _ = pg_driver.await;

    let mut db_cfg = PgConfig::new();
    db_cfg.host(&host);
    db_cfg.dbname(RUNNER_TEST_DB);
    db_cfg.user(&user);
    let (admin, conn) = db_cfg.connect(NoTls).await.unwrap();
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&RUNNER_LOCK_KEY])
        .await
        .unwrap();
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();

    let cfg = ConnectConfig::new(host, RUNNER_TEST_DB, user);
    let writer = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    writer.migrate().await.unwrap();
    let store = Store::connect(cfg).await.unwrap();
    Some((store, writer, admin, driver))
}

#[test]
fn running_schedule_against_live_db_attempts_connection_without_guard() {
    let out = Command::new(bin_path())
        .args(["run", "daily-distill"])
        .env("QM_PG_SOCKET", "/nonexistent/qm-pg-socket")
        .env("QM_PG_DB", DEFAULT_PG_DB)
        .output()
        .expect("spawn qm-schedule-runner");
    assert!(!out.status.success());
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("cannot connect to postgres"),
        "expected a connection attempt (guard retired), got: {stderr}"
    );
}

#[test]
fn repo_systemd_units_match_five_schedules_and_preserve_digest_units() {
    let repo_root = Path::new(env!("CARGO_MANIFEST_DIR"))
        .parent()
        .unwrap()
        .parent()
        .unwrap();
    let systemd_dir = repo_root.join("systemd");

    let tpl_path = systemd_dir.join("quartermaster-schedule@.service");
    let tpl = fs::read_to_string(&tpl_path)
        .unwrap_or_else(|e| panic!("missing {}: {e}", tpl_path.display()));
    assert!(tpl.contains("Type=oneshot"));
    assert!(tpl.contains("ExecStart=%h/.local/bin/qm-schedule-runner run %i"));
    assert!(tpl.contains("KillMode=process"));

    let expected = [
        (
            "daily-distill",
            "*-*-* 06:30:00 America/New_York",
            "Persistent=true",
        ),
        (
            "daily-infra-report",
            "*-*-* 23:30:00 America/New_York",
            "Persistent=true",
        ),
        (
            "infra-pr-review",
            "Mon..Fri *-*-* *:00:00 America/New_York",
            "Persistent=false",
        ),
        (
            "infra-team-update",
            "Mon *-*-* 07:00:00 America/New_York",
            "Persistent=true",
        ),
        (
            "resolve-linear",
            "Mon..Fri *-*-* 09:00:00 America/New_York",
            "Persistent=true",
        ),
    ];

    for (name, cal, persistent) in expected {
        let timer_path = systemd_dir.join(format!("quartermaster-schedule-{name}.timer"));
        let raw = fs::read_to_string(&timer_path)
            .unwrap_or_else(|e| panic!("missing {}: {e}", timer_path.display()));
        assert!(
            raw.contains(&format!("OnCalendar={cal}")),
            "{name}: missing OnCalendar={cal}"
        );
        assert!(raw.contains(persistent), "{name}: missing {persistent}");
        assert!(
            raw.contains(&format!("Unit=quartermaster-schedule@{name}.service")),
            "{name}: missing Unit=quartermaster-schedule@{name}.service"
        );
        assert!(raw.contains("WantedBy=timers.target"));
    }

    // Broken Go-era hourly digest units (`quartermaster digest` does not exist) are retired.
    assert!(!systemd_dir.join("quartermaster-digest.timer").exists());
    assert!(!systemd_dir.join("quartermaster-digest.service").exists());
}

#[tokio::test]
async fn schedule_runner_exercises_dry_run_role_dispatch_dedup_disabled_worktree_and_rollback() {
    let Some((store, writer, _admin, _driver)) = setup_runner_db(
        "schedule_runner_exercises_dry_run_role_dispatch_dedup_disabled_worktree_and_rollback",
    )
    .await
    else {
        return;
    };

    let tmp = make_temp_dir("e2e");
    let sched_dir = tmp.join("schedules");
    let state_dir = tmp.join("state");
    let wt_root = tmp.join("worktrees");
    let repo_dir = tmp.join("repo-app");
    fs::create_dir_all(&sched_dir).unwrap();
    fs::create_dir_all(&state_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&repo_dir).unwrap();

    let report_md = sched_dir.join("daily-infra-report.md");
    fs::write(
        &report_md,
        "Generate daily report.\n\n## Acceptance\n- Report posted to channel\n- Memory log updated\n",
    )
    .unwrap();
    let code_md = sched_dir.join("nightly-lint.md");
    fs::write(
        &code_md,
        "Run lint sweep.\n\n## Acceptance\n- Lint issues fixed\n",
    )
    .unwrap();

    let cfg = QmConfig::parse_str(&format!(
        r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"

[repos]
app = "{repo}"

[schedules.daily-infra-report]
cron = "30 23 * * *"
timezone = "America/New_York"
title = "Daily infrastructure report"
description_file = "{report_md}"
role = "rollout"
priority = 2
labels = ["reporting"]
auto_dispatch = true

[schedules.paused-job]
enabled = false
title = "Paused maintenance"
description = "Do maintenance."
auto_dispatch = false

[schedules.nightly-lint]
title = "Nightly lint sweep"
description_file = "{code_md}"
repo = "app"
role = "implementer"
auto_dispatch = true
"#,
        repo = repo_dir.display(),
        report_md = report_md.display(),
        code_md = code_md.display(),
    ))
    .unwrap();

    let herdr = FakeHerdr::default();
    let worktrees = FakeWorktrees {
        root: wt_root.clone(),
        calls: Mutex::new(Vec::new()),
    };

    // 1. Read-only dry-run mutates zero DB rows and zero Herdr panes.
    let dry = execute_schedule_dry_run(
        &store,
        &cfg,
        &sched_dir,
        &ScheduleRunRequest {
            name: "daily-infra-report".to_string(),
            dry_run: true,
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert!(dry.dry_run);
    assert_eq!(dry.outcome, SCHEDULE_OUTCOME_DISPATCHED);
    assert_eq!(store.table_counts().await.unwrap().tasks, 0);
    assert!(herdr.state.lock().unwrap().open_requests.is_empty());

    // 2. Real scratch run for worktree-free role (`rollout`): creates task, splits ## Acceptance,
    //    uses isolated 0700 role dir (NO git worktree), arms QUARTERMASTER_TASK, records schedule_runs.
    let dispatched = execute_schedule_run(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "daily-infra-report".to_string(),
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert_eq!(dispatched.outcome, SCHEDULE_OUTCOME_DISPATCHED);
    assert!(dispatched.branch.is_none());
    let task_id = dispatched.task_id.clone().unwrap();
    assert!(worktrees.calls.lock().unwrap().is_empty());

    let detail = store.task_detail(&task_id, 10).await.unwrap();
    assert!(detail
        .labels
        .contains(&"schedule:daily-infra-report".to_string()));
    assert!(detail.labels.contains(&"role:rollout".to_string()));
    assert!(detail
        .acceptance_criteria
        .contains("Report posted to channel"));
    assert!(detail.acceptance_criteria.contains("Memory log updated"));
    assert_eq!(detail.status, "in_progress");

    {
        let st = herdr.state.lock().unwrap();
        assert_eq!(st.open_requests.len(), 1);
        assert_eq!(
            st.open_requests[0]
                .env
                .get(QM_WORKER_TASK_ENV)
                .map(String::as_str),
            Some(task_id.as_str())
        );
        assert!(st.open_requests[0].worktree_path.contains("/roles/"));
        assert_eq!(st.prompts.len(), 1);
        assert!(st.prompts[0].1.contains("Report posted to channel"));
    }

    let runs = store.schedule_runs().await.unwrap();
    assert_eq!(runs.len(), 1);
    assert_eq!(runs[0].name, "daily-infra-report");
    assert_eq!(runs[0].last_outcome, SCHEDULE_OUTCOME_DISPATCHED);
    assert_eq!(runs[0].last_task_id.as_deref(), Some(task_id.as_str()));

    // 3. Re-running while task is active -> skipped_active, zero duplicate tasks, zero new Herdr launches!
    let skipped = execute_schedule_run(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "daily-infra-report".to_string(),
            force: true,
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert_eq!(skipped.outcome, SCHEDULE_OUTCOME_SKIPPED_ACTIVE);
    assert_eq!(skipped.active_task.as_ref().unwrap().id, task_id);
    assert_eq!(store.table_counts().await.unwrap().tasks, 1);
    assert_eq!(herdr.state.lock().unwrap().open_requests.len(), 1);

    // 4. Disabled schedule records `disabled` without --force, creates task with --force.
    let dis = execute_schedule_run(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "paused-job".to_string(),
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert_eq!(dis.outcome, SCHEDULE_OUTCOME_DISABLED);
    let forced = execute_schedule_run(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "paused-job".to_string(),
            force: true,
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert_eq!(forced.outcome, SCHEDULE_OUTCOME_CREATED);
    assert!(forced.task_id.is_some());

    // 5. Worktree-backed schedule with failing Herdr start rolls back claim, leaves task open,
    //    and records `error` in qm.schedule_runs.
    herdr.state.lock().unwrap().fail_next_start = Some("trust prompt".to_string());
    let err = execute_schedule_run(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "nightly-lint".to_string(),
            ..Default::default()
        },
    )
    .await
    .expect_err("failed Herdr start must return Err");
    assert!(err.to_string().contains("trust prompt"));
    assert_eq!(worktrees.calls.lock().unwrap().len(), 1);

    let runs_by_name: BTreeMap<String, _> = store
        .schedule_runs()
        .await
        .unwrap()
        .into_iter()
        .map(|r| (r.name.clone(), r))
        .collect();
    let lint_run = &runs_by_name["nightly-lint"];
    assert_eq!(lint_run.last_outcome, SCHEDULE_OUTCOME_ERROR);
    let lint_task_id = lint_run.last_task_id.as_ref().unwrap();
    let lint_detail = store.task_detail(lint_task_id, 5).await.unwrap();
    assert!(
        lint_detail.claim.claimed_by.is_empty(),
        "failed dispatch must roll back newly acquired claim"
    );
    assert_eq!(
        lint_detail.status,
        qm_store::TaskStatus::NeedsMe,
        "post-pane launch failure must record needs_me via unified DispatchService"
    );
    assert!(
        !lint_detail
            .notes
            .iter()
            .any(|n| n.body.starts_with(qm_store::DISPATCH_FAILED_NOTE_PREFIX)),
        "post-pane launch failure must stay decoupled from qm.task_notes"
    );
    assert!(
        lint_detail.latest_dispatch_failure.is_some(),
        "post-pane launch failure must be visible on task_detail.latest_dispatch_failure"
    );

    let _ = fs::remove_dir_all(&tmp);
}

#[tokio::test]
async fn schedule_runner_retries_transient_agent_pane_busy_and_bounds_permanent_busy() {
    let Some((store, writer, _admin, _driver)) = setup_runner_db(
        "schedule_runner_retries_transient_agent_pane_busy_and_bounds_permanent_busy",
    )
    .await
    else {
        return;
    };

    let tmp = make_temp_dir("pane-busy");
    let sched_dir = tmp.join("schedules");
    let state_dir = tmp.join("state");
    let wt_root = tmp.join("worktrees");
    let repo_dir = tmp.join("repo-app");
    fs::create_dir_all(&sched_dir).unwrap();
    fs::create_dir_all(&state_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&repo_dir).unwrap();

    let cfg = QmConfig::parse_str(&format!(
        r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"

[repos]
app = "{repo}"

[schedules.transient-busy]
title = "Schedule with transient pane busy"
description = "Test transient pane busy recovery.\n\n## Acceptance\n- Dispatched cleanly\n"
role = "rollout"
auto_dispatch = true

[schedules.permanent-busy]
title = "Schedule with persistent pane busy"
description = "Test persistent pane busy bound."
role = "rollout"
auto_dispatch = true
"#,
        repo = repo_dir.display(),
    ))
    .unwrap();

    let herdr = FakeHerdr::default();
    let worktrees = FakeWorktrees {
        root: wt_root.clone(),
        calls: Mutex::new(Vec::new()),
    };

    // 1. Transient agent_pane_busy (2x start + 1x prompt) succeeds with one claim
    //    and records retry count & error kind in dispatch event, note, output, and schedule_runs.
    {
        let mut st = herdr.state.lock().unwrap();
        st.fail_start_pane_busy_remaining = 2;
        st.fail_prompt_pane_busy_remaining = 1;
    }
    let fast_ok_policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(25),
        timeout: Duration::from_secs(2),
    };
    let dispatched = execute_schedule_run_with_policy(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "transient-busy".to_string(),
            ..Default::default()
        },
        fast_ok_policy,
    )
    .await
    .expect("schedule runner must retry transient agent_pane_busy");

    assert_eq!(dispatched.outcome, SCHEDULE_OUTCOME_DISPATCHED);
    assert_eq!(dispatched.retries.count, 3);
    assert_eq!(
        dispatched.retries.by_error_kind.get("agent_pane_busy"),
        Some(&3)
    );
    let task_id = dispatched.task_id.clone().expect("task_id");

    let events = store
        .list_events(0, Some("task"), Some(&task_id), 50)
        .await
        .unwrap();
    assert_eq!(
        events.iter().filter(|e| e.kind == "task.claimed").count(),
        1
    );
    assert!(!events.iter().any(|e| e.kind == "task.unclaimed"));
    let disp_ev = events
        .iter()
        .find(|e| e.kind == EVENT_TASK_DISPATCHED)
        .expect("task.dispatched event");
    assert_eq!(disp_ev.payload["retries"]["count"], 3);
    assert_eq!(
        disp_ev.payload["retries"]["by_error_kind"]["agent_pane_busy"],
        3
    );
    let sched_events = store
        .list_events(0, Some("schedule"), Some("transient-busy"), 20)
        .await
        .unwrap();
    let eval_ev = sched_events
        .iter()
        .rfind(|e| e.kind == EVENT_SCHEDULE_EVALUATED)
        .expect("schedule.evaluated event for transient-busy");
    assert_eq!(eval_ev.payload["state"]["retries"]["count"], 3);
    assert_eq!(
        eval_ev.payload["state"]["retries"]["by_error_kind"]["agent_pane_busy"],
        3
    );

    // 2. Persistent agent_pane_busy exhausts the bound, unclaims, and records error + retries.
    herdr.state.lock().unwrap().fail_start_pane_busy_forever = true;
    let fast_fail_policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(20),
        timeout: Duration::from_millis(80),
    };
    let err = execute_schedule_run_with_policy(
        &writer,
        &cfg,
        &sched_dir,
        &state_dir,
        &wt_root,
        &herdr,
        &worktrees,
        &ScheduleRunRequest {
            name: "permanent-busy".to_string(),
            ..Default::default()
        },
        fast_fail_policy,
    )
    .await
    .expect_err("persistent agent_pane_busy must fail within bound");
    assert!(err.to_string().contains("agent_pane_busy"));

    let runs_by_name: BTreeMap<String, _> = store
        .schedule_runs()
        .await
        .unwrap()
        .into_iter()
        .map(|r| (r.name.clone(), r))
        .collect();
    let perm_run = &runs_by_name["permanent-busy"];
    assert_eq!(perm_run.last_outcome, SCHEDULE_OUTCOME_ERROR);
    let perm_sched_events = store
        .list_events(0, Some("schedule"), Some("permanent-busy"), 20)
        .await
        .unwrap();
    let perm_eval_ev = perm_sched_events
        .iter()
        .rfind(|e| e.kind == EVENT_SCHEDULE_EVALUATED)
        .expect("schedule.evaluated event for permanent-busy");
    assert!(
        perm_eval_ev.payload["state"]["retries"]["by_error_kind"]["agent_pane_busy"]
            .as_u64()
            .is_some_and(|n| n >= 1)
    );
    let perm_task_id = perm_run.last_task_id.as_ref().unwrap();
    let perm_detail = store.task_detail(perm_task_id, 5).await.unwrap();
    assert!(perm_detail.claim.claimed_by.is_empty());

    let _ = fs::remove_dir_all(&tmp);
}
