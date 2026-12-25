use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::Mutex;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_herdr::{
    AgentInfo, BoxFuture, HerdrBackend, HerdrError, OpenPaneRequest, OpenedPane, ReadinessPolicy,
    RunningAgent, StartAgentRequest, StartedAgent, WorktreePrep,
};
use qm_orchestrator::{
    mark_inbox_dirty, read_inbox_dirty_snapshot, DispatchLaunchRequest, DispatchService,
    DispatchSpec, WorkdirSpec, WorktreePreparer,
};
use qm_store::{
    clean_posix_path, ClaimTaskInput, ConnectConfig, CreateTaskInput, DispatchMode, PaneMetadata,
    QmConfig, SendTellInput, Store, TaskStatus, WriteStore, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
    DISPATCH_FAILED_NOTE_PREFIX, EVENT_TASK_DISPATCHED, EVENT_TASK_DISPATCH_FAILED,
    QM_WORKER_TASK_ENV,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const ORCH_TEST_DB: &str = "quartermaster_v1_orchestrator_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const ORCH_LOCK_KEY: i64 = 0x514d_5631_4f52_4348;

fn make_temp_dir(tag: &str) -> PathBuf {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir =
        std::env::temp_dir().join(format!("qm-orch-test-{tag}-{}-{nanos}", std::process::id()));
    fs::create_dir_all(&dir).unwrap();
    dir
}

#[derive(Default)]
struct FakeHerdrState {
    open_requests: Vec<OpenPaneRequest>,
    prompts: Vec<(String, String)>,
    metadata_reports: Vec<(String, PaneMetadata)>,
    fail_prompt: Option<String>,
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
                workspace_id: format!("ow{n}"),
                tab_id: Some(format!("ow{n}:t1")),
                pane_id: format!("ow{n}:p1"),
                reused_workspace: false,
            }
        };
        Box::pin(async move { Ok(opened) })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        let pane_id = req.pane_id.clone();
        let name = req.agent_name.clone();
        let kind = req.kind.clone();
        let argv = req.args.clone();
        Box::pin(async move {
            Ok(StartedAgent {
                agent: AgentInfo {
                    name: Some(name),
                    agent: Some(kind),
                    agent_status: "idle".to_string(),
                    pane_id,
                    tab_id: "ow1:t1".to_string(),
                    workspace_id: "ow1".to_string(),
                    cwd: None,
                    focused: false,
                    state_change_seq: 1,
                },
                argv,
            })
        })
    }

    fn prompt_agent<'a>(
        &'a self,
        target: &'a str,
        text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        let res = {
            let mut st = self.state.lock().unwrap();
            if let Some(err_msg) = st.fail_prompt.clone() {
                Err(HerdrError::Rpc {
                    method: "agent.prompt".to_string(),
                    code: "agent_not_ready".to_string(),
                    message: err_msg,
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

    fn report_pane_metadata<'a>(
        &'a self,
        pane_id: &'a str,
        metadata: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        self.state
            .lock()
            .unwrap()
            .metadata_reports
            .push((pane_id.to_string(), metadata.clone()));
        Box::pin(async { Ok(()) })
    }
}

struct FakeWorktrees {
    root: PathBuf,
    fail: bool,
}

impl WorktreePreparer for FakeWorktrees {
    fn prepare(
        &self,
        _repo_path: &Path,
        _worktree_root: &Path,
        branch_prefix: &str,
        _base_branch: &str,
        task_id: &str,
        _task_title: &str,
    ) -> Result<WorktreePrep, HerdrError> {
        if self.fail {
            return Err(HerdrError::InvalidInput("worktree failed".to_string()));
        }
        let p = self.root.join(task_id);
        fs::create_dir_all(&p).unwrap();
        Ok(WorktreePrep {
            path: p,
            branch: format!("{branch_prefix}{task_id}"),
            reused: false,
        })
    }
}

async fn setup_orch_db(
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
        "orchestrator tests must never target the live socket"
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
            &[&ORCH_TEST_DB],
        )
        .await
        .unwrap()
        .is_none()
    {
        pg.batch_execute(&format!("CREATE DATABASE \"{ORCH_TEST_DB}\""))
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
    db_cfg.dbname(ORCH_TEST_DB);
    db_cfg.user(&user);
    let (admin, conn) = db_cfg.connect(NoTls).await.unwrap();
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&ORCH_LOCK_KEY])
        .await
        .unwrap();
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();

    let cfg = ConnectConfig::new(host, ORCH_TEST_DB, user);
    let writer = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    writer.migrate().await.unwrap();
    let store = Store::connect(cfg).await.unwrap();
    Some((store, writer, admin, driver))
}

#[tokio::test]
async fn unified_dispatch_service_handles_scheduled_review_and_work_pipelines_consistently() {
    let Some((store, writer, _admin, _driver)) = setup_orch_db(
        "unified_dispatch_service_handles_scheduled_review_and_work_pipelines_consistently",
    )
    .await
    else {
        return;
    };

    let tmp = make_temp_dir("unified");
    let state_dir = tmp.join("state");
    let wt_root = tmp.join("worktrees");
    let repo_dir = tmp.join("repo");
    fs::create_dir_all(&state_dir).unwrap();
    fs::create_dir_all(&wt_root).unwrap();
    fs::create_dir_all(&repo_dir).unwrap();

    let cfg = QmConfig::parse_str(&format!(
        r#"
repo = "{repo}"
worker_agent = "claude"
branch_prefix = "tj/"
"#,
        repo = repo_dir.display()
    ))
    .unwrap();
    let fast_policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(5),
        max_backoff: Duration::from_millis(10),
        timeout: Duration::from_millis(40),
    };

    // -----------------------------------------------------------------------
    // 1. ScheduledWork success: clears inbox-dirty flag, marks brief messages
    //    hook-delivered, arms QUARTERMASTER_TASK even if extra_env tries to
    //    tamper with it, and reports Herdr pane metadata.
    // -----------------------------------------------------------------------
    let t_sched = writer
        .create_task(&CreateTaskInput {
            title: "Scheduled mission".to_string(),
            actor: "schedule:daily".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let claim_sched = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: t_sched.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    let _pre_msg = writer
        .send_tell(&SendTellInput {
            to_task_id: t_sched.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "Already in opening brief".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    mark_inbox_dirty(&state_dir, &t_sched.id, true);
    assert!(read_inbox_dirty_snapshot(&state_dir, &t_sched.id).is_some());

    let herdr = FakeHerdr::default();
    let worktrees = FakeWorktrees {
        root: wt_root.clone(),
        fail: false,
    };
    let svc = DispatchService::new(&writer, &cfg, &herdr, &worktrees);

    let mut tamper_env = BTreeMap::new();
    tamper_env.insert(QM_WORKER_TASK_ENV.to_string(), "".to_string());

    let sched_out = svc
        .launch(
            &DispatchLaunchRequest {
                spec: DispatchSpec::ScheduledWork {
                    schedule_name: "daily".to_string(),
                    role: Some("rollout".to_string()),
                },
                task_id: t_sched.id.clone(),
                task_title: t_sched.title.clone(),
                actor: "claude".to_string(),
                agent_name: t_sched.id.clone(),
                agent_kind: "claude".to_string(),
                model: None,
                claim_fencing: claim_sched.fencing,
                focus: false,
                notes_limit: 20,
                tab_label: "Scheduled mission".to_string(),
                workdir: WorkdirSpec::IsolatedRoleDir {
                    dir: state_dir.join("roles").join(&t_sched.id),
                },
                extra_env: tamper_env,
                readiness: fast_policy,
                state_dir: Some(state_dir.clone()),
                agy_settings_path: None,
                unclaim_on_failure: claim_sched.acquired_new_claim,
            },
            |_prime, _prep| Ok("Opening schedule brief".to_string()),
        )
        .await
        .expect("scheduled launch must succeed");

    assert_eq!(sched_out.record.mode, DispatchMode::Work);
    // Worker fence MUST override any extra_env attempt.
    {
        let st = herdr.state.lock().unwrap();
        assert_eq!(
            st.open_requests[0]
                .env
                .get(QM_WORKER_TASK_ENV)
                .map(String::as_str),
            Some(t_sched.id.as_str())
        );
        assert_eq!(
            st.open_requests[0]
                .env
                .get("QUARTERMASTER_ROLE")
                .map(String::as_str),
            Some("rollout")
        );
        assert_eq!(st.metadata_reports.len(), 1);
    }
    // Stale inbox-dirty flag was cleared AND pre-dispatch message marked hook-delivered.
    assert!(read_inbox_dirty_snapshot(&state_dir, &t_sched.id).is_none());
    let drained = writer
        .drain_hook_messages(&t_sched.id, Some("claude"), false, "claude", "post", None)
        .await
        .unwrap();
    assert!(
        drained.items.is_empty(),
        "scheduled dispatch must mark opening-brief messages hook-delivered"
    );

    // -----------------------------------------------------------------------
    // 2. ScheduledWork post-pane prompt failure: records task.dispatch_failed,
    //    DISPATCH FAILED: note, marks task needs_me, updates pane metadata,
    //    and unclaims newly acquired claim!
    // -----------------------------------------------------------------------
    let t_sched_fail = writer
        .create_task(&CreateTaskInput {
            title: "Scheduled failure".to_string(),
            actor: "schedule:daily".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let claim_fail = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: t_sched_fail.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    herdr.state.lock().unwrap().fail_prompt = Some("stuck at folder trust prompt".to_string());

    let fail_err = svc
        .launch(
            &DispatchLaunchRequest {
                spec: DispatchSpec::ScheduledWork {
                    schedule_name: "daily".to_string(),
                    role: None,
                },
                task_id: t_sched_fail.id.clone(),
                task_title: t_sched_fail.title.clone(),
                actor: "claude".to_string(),
                agent_name: t_sched_fail.id.clone(),
                agent_kind: "claude".to_string(),
                model: None,
                claim_fencing: claim_fail.fencing,
                focus: false,
                notes_limit: 20,
                tab_label: "Scheduled failure".to_string(),
                workdir: WorkdirSpec::IsolatedRoleDir {
                    dir: state_dir.join("roles").join(&t_sched_fail.id),
                },
                extra_env: BTreeMap::new(),
                readiness: fast_policy,
                state_dir: Some(state_dir.clone()),
                agy_settings_path: None,
                unclaim_on_failure: claim_fail.acquired_new_claim,
            },
            |_prime, _prep| Ok("Brief".to_string()),
        )
        .await
        .expect_err("prompt failure must fail launch");
    assert!(fail_err.failure_recorded);

    let fail_detail = store.task_detail(&t_sched_fail.id, 10).await.unwrap();
    assert_eq!(fail_detail.status, TaskStatus::NeedsMe);
    assert!(
        fail_detail.claim.claimed_by.is_empty(),
        "newly acquired claim must be rolled back after recording failure"
    );
    assert!(
        !fail_detail
            .notes
            .iter()
            .any(|n| n.body.starts_with(DISPATCH_FAILED_NOTE_PREFIX)),
        "operational dispatch failure records must stay decoupled from qm.task_notes"
    );
    assert!(
        fail_detail.latest_dispatch_failure.is_some(),
        "task_detail must surface latest_dispatch_failure from projections"
    );
    let fail_events = store
        .list_events(0, Some("task"), Some(&t_sched_fail.id), 50)
        .await
        .unwrap();
    assert!(fail_events
        .iter()
        .any(|e| e.kind == EVENT_TASK_DISPATCH_FAILED));
    assert!(!fail_events.iter().any(|e| e.kind == EVENT_TASK_DISPATCHED));

    // -----------------------------------------------------------------------
    // 3. Review post-pane prompt failure: records task.dispatch_failed
    //    (mode=verify), marks needs_me, AND preserves worker's claim!
    // -----------------------------------------------------------------------
    let t_rev = writer
        .create_task(&CreateTaskInput {
            title: "Task under review".to_string(),
            claimed_by: Some("worker-claude".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let rev_err = svc
        .launch(
            &DispatchLaunchRequest {
                spec: DispatchSpec::Review {
                    round: 1,
                    head_sha: "a".repeat(40),
                    reviewer_role: "reviewer".to_string(),
                },
                task_id: t_rev.id.clone(),
                task_title: t_rev.title.clone(),
                actor: "reviewer:codex:r1".to_string(),
                agent_name: format!("rev-{}-r1", t_rev.id),
                agent_kind: "codex".to_string(),
                model: None,
                claim_fencing: t_rev.claim.fencing,
                focus: false,
                notes_limit: 20,
                tab_label: "rev r1".to_string(),
                workdir: WorkdirSpec::ExistingDir {
                    dir: repo_dir.clone(),
                    branch: "main".to_string(),
                },
                extra_env: BTreeMap::new(),
                readiness: fast_policy,
                state_dir: Some(state_dir.clone()),
                agy_settings_path: None,
                unclaim_on_failure: false,
            },
            |_prime, _prep| Ok("Review brief".to_string()),
        )
        .await
        .expect_err("review prompt failure must fail launch");
    assert!(rev_err.failure_recorded);

    let rev_detail = store.task_detail(&t_rev.id, 10).await.unwrap();
    assert_eq!(rev_detail.status, TaskStatus::NeedsMe);
    assert_eq!(
        rev_detail.claim.claimed_by, "worker-claude",
        "reviewer failure must NEVER release the worker's claim"
    );
    assert!(
        !rev_detail
            .notes
            .iter()
            .any(|n| n.body.starts_with(DISPATCH_FAILED_NOTE_PREFIX)),
        "review dispatch failure must stay decoupled from qm.task_notes"
    );
    let rev_fail = writer
        .latest_dispatch_failure(&t_rev.id)
        .await
        .unwrap()
        .expect("review failure must be recorded in qm.task_dispatches");
    assert_eq!(rev_fail.agent_name, format!("rev-{}-r1", t_rev.id));

    // -----------------------------------------------------------------------
    // 4. Work pre-pane failure (worktree creation fails): rolls back claim
    //    without marking needs_me or recording task.dispatch_failed.
    // -----------------------------------------------------------------------
    let t_wt_fail = writer
        .create_task(&CreateTaskInput {
            title: "Worktree fail task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let claim_wt = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: t_wt_fail.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    let bad_wt = FakeWorktrees {
        root: wt_root.clone(),
        fail: true,
    };
    let svc_bad_wt = DispatchService::new(&writer, &cfg, &herdr, &bad_wt);
    let wt_err = svc_bad_wt
        .launch(
            &DispatchLaunchRequest {
                spec: DispatchSpec::Work {
                    mode: DispatchMode::Work,
                },
                task_id: t_wt_fail.id.clone(),
                task_title: t_wt_fail.title.clone(),
                actor: "claude".to_string(),
                agent_name: t_wt_fail.id.clone(),
                agent_kind: "claude".to_string(),
                model: None,
                claim_fencing: claim_wt.fencing,
                focus: false,
                notes_limit: 20,
                tab_label: "Worktree fail".to_string(),
                workdir: WorkdirSpec::GitWorktree {
                    repo_path: repo_dir.clone(),
                    worktree_root: wt_root.clone(),
                },
                extra_env: BTreeMap::new(),
                readiness: fast_policy,
                state_dir: Some(state_dir.clone()),
                agy_settings_path: None,
                unclaim_on_failure: claim_wt.acquired_new_claim,
            },
            |_prime, _prep| Ok("Brief".to_string()),
        )
        .await
        .expect_err("worktree prep failure must fail launch");
    assert!(!wt_err.failure_recorded);

    let wt_detail = store.task_detail(&t_wt_fail.id, 10).await.unwrap();
    assert_eq!(wt_detail.status, TaskStatus::Open);
    assert!(wt_detail.claim.claimed_by.is_empty());
    assert!(writer
        .latest_dispatch_failure(&t_wt_fail.id)
        .await
        .unwrap()
        .is_none());

    // Projections remain 100% consistent across all recorded dispatch events.
    let parity = store.verify_projections().await.unwrap();
    assert!(parity.ok, "projection parity failed: {parity:?}");

    let _ = fs::remove_dir_all(&tmp);
}
