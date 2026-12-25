use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_herdr::{
    AgentInfo, BoxFuture, HerdrBackend, HerdrError, OpenPaneRequest, OpenedPane, RunningAgent,
    StartAgentRequest, StartedAgent,
};
use qm_orchestrator::{
    ReconcileActionHandler, ReconcileActionKind, ReconcileActionResult, ReconcileActionStatus,
    ReconcileConfig, ReconcileEngine, ReconcileTrigger, WatchConfig,
};
use qm_store::{
    clean_posix_path, ActiveDispatch, ActiveScheduledTaskRecord, AskQuestionInput,
    ClosedDispatchedTask, ConnectConfig, CreateTaskInput, DispatchMode, LeaseAcquireInput,
    OperatorCloseInput, PaneMetadata, RecordDispatchInput, TaskThrashAlert, WriteStore,
    DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const RECONCILE_TEST_DB: &str = "quartermaster_v1_reconcile_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const RECONCILE_LOCK_KEY: i64 = 0x514d_5631_5245_4334;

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

struct ReconcileHarness {
    writer: WriteStore,
    lock_client: tokio_postgres::Client,
    lock_driver: tokio::task::JoinHandle<()>,
}

impl ReconcileHarness {
    async fn setup(test_name: &str) -> Option<Self> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, RECONCILE_TEST_DB)
            .await
            .expect("ensure reconcile test db")
        {
            return None;
        }
        let cfg = ConnectConfig::new(host.clone(), RECONCILE_TEST_DB, user.clone());
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(RECONCILE_TEST_DB);
        pg_cfg.user(&user);
        let (lock_client, conn) = pg_cfg.connect(NoTls).await.expect("connect lock client");
        let lock_driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        lock_client
            .execute("SELECT pg_advisory_lock($1)", &[&RECONCILE_LOCK_KEY])
            .await
            .expect("acquire test db lock");

        let unchecked = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect unchecked");
        unchecked.migrate().await.expect("migrate");

        lock_client
            .batch_execute(
                "TRUNCATE TABLE qm.evidence_artifacts, qm.task_submissions, \
                 qm.message_deliveries, qm.task_schedule_alerts, qm.task_verification_state, \
                 qm.task_cleanup_state, qm.task_dispatches, qm.review_rounds, qm.review_loops, \
                 qm.messages, qm.decisions, qm.close_verdicts, qm.task_dependencies, \
                 qm.task_labels, qm.task_notes, qm.leases, qm.idempotency_keys, \
                 qm.schedule_runs, qm.events, qm.tasks CASCADE",
            )
            .await
            .expect("truncate");

        let writer = WriteStore::connect(cfg).await.expect("connect writer");
        Some(Self {
            writer,
            lock_client,
            lock_driver,
        })
    }

    async fn teardown(self) {
        let _ = self
            .lock_client
            .execute("SELECT pg_advisory_unlock($1)", &[&RECONCILE_LOCK_KEY])
            .await;
        drop(self.lock_client);
        let _ = self.lock_driver.await;
    }
}

struct MockHerdr {
    agents: Mutex<Vec<AgentInfo>>,
    reported_metadata: Mutex<Vec<(String, PaneMetadata)>>,
}

impl MockHerdr {
    fn new(agents: Vec<AgentInfo>) -> Self {
        Self {
            agents: Mutex::new(agents),
            reported_metadata: Mutex::new(Vec::new()),
        }
    }

    fn reported_count(&self) -> usize {
        self.reported_metadata.lock().unwrap().len()
    }
}

impl HerdrBackend for MockHerdr {
    fn find_running_agent<'a>(
        &'a self,
        _agent_name: &'a str,
        _recorded_pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        Box::pin(async { Ok(None) })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        _req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        Box::pin(async { Err(HerdrError::Protocol("unused".to_string())) })
    }

    fn start_agent<'a>(
        &'a self,
        _req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        Box::pin(async { Err(HerdrError::Protocol("unused".to_string())) })
    }

    fn prompt_agent<'a>(
        &'a self,
        _target: &'a str,
        _text: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async { Ok(()) })
    }

    fn focus_dispatch<'a>(
        &'a self,
        _workspace_id: &'a str,
        _pane_id: &'a str,
        _agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        Box::pin(async { Ok("ok".to_string()) })
    }

    fn list_agents<'a>(&'a self) -> BoxFuture<'a, Result<Vec<AgentInfo>, HerdrError>> {
        let list = self.agents.lock().unwrap().clone();
        Box::pin(async move { Ok(list) })
    }

    fn report_pane_metadata<'a>(
        &'a self,
        pane_id: &'a str,
        metadata: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        self.reported_metadata
            .lock()
            .unwrap()
            .push((pane_id.to_string(), metadata.clone()));
        Box::pin(async { Ok(()) })
    }
}

struct ConcurrencyTrackingHandler {
    in_flight: AtomicUsize,
    max_in_flight: AtomicUsize,
    slow_task_id: Option<String>,
    sleep_per_task: Duration,
    seen_thrashing: Mutex<Vec<String>>,
}

struct InFlightGuard<'a>(&'a AtomicUsize);

impl<'a> Drop for InFlightGuard<'a> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::SeqCst);
    }
}

impl ConcurrencyTrackingHandler {
    fn new(slow_task_id: Option<String>, sleep_per_task: Duration) -> Self {
        Self {
            in_flight: AtomicUsize::new(0),
            max_in_flight: AtomicUsize::new(0),
            slow_task_id,
            sleep_per_task,
            seen_thrashing: Mutex::new(Vec::new()),
        }
    }

    fn enter(&self) -> InFlightGuard<'_> {
        let cur = self.in_flight.fetch_add(1, Ordering::SeqCst) + 1;
        let mut prev = self.max_in_flight.load(Ordering::SeqCst);
        while cur > prev {
            match self.max_in_flight.compare_exchange_weak(
                prev,
                cur,
                Ordering::SeqCst,
                Ordering::SeqCst,
            ) {
                Ok(_) => break,
                Err(actual) => prev = actual,
            }
        }
        InFlightGuard(&self.in_flight)
    }
}

impl ReconcileActionHandler for ConcurrencyTrackingHandler {
    fn reconcile_scheduled_task<'a>(
        &'a self,
        task: &'a ActiveScheduledTaskRecord,
        thrashing: Option<&'a TaskThrashAlert>,
        _live_agents: &'a [AgentInfo],
        _cfg: &'a ReconcileConfig,
    ) -> BoxFuture<'a, Result<ReconcileActionResult, String>> {
        if let Some(alert) = thrashing {
            self.seen_thrashing
                .lock()
                .unwrap()
                .push(alert.task_id.clone());
        }
        let id = task.id.clone();
        Box::pin(async move {
            let _guard = self.enter();
            let sleep = if self.slow_task_id.as_deref() == Some(id.as_str()) {
                Duration::from_secs(5)
            } else {
                self.sleep_per_task
            };
            tokio::time::sleep(sleep).await;
            Ok(ReconcileActionResult {
                kind: ReconcileActionKind::ScheduleTask,
                target_id: id,
                status: ReconcileActionStatus::Executed,
                summary: "handled".to_string(),
            })
        })
    }

    fn cleanup_closed_task<'a>(
        &'a self,
        task: &'a ClosedDispatchedTask,
        _active_dispatches: &'a [ActiveDispatch],
        _cfg: &'a ReconcileConfig,
    ) -> BoxFuture<'a, Result<ReconcileActionResult, String>> {
        let id = task.task_id.clone();
        Box::pin(async move {
            let _guard = self.enter();
            let sleep = if self.slow_task_id.as_deref() == Some(id.as_str()) {
                Duration::from_secs(5)
            } else {
                self.sleep_per_task
            };
            tokio::time::sleep(sleep).await;
            Ok(ReconcileActionResult {
                kind: ReconcileActionKind::CleanupTask,
                target_id: id,
                status: ReconcileActionStatus::Executed,
                summary: "cleaned".to_string(),
            })
        })
    }
}

#[tokio::test]
async fn reconcile_engine_enforces_bounded_concurrency_action_timeout_lock_and_pane_diff() {
    let Some(h) = ReconcileHarness::setup("reconcile_bounded_concurrency").await else {
        return;
    };

    // Create 4 closed dispatched tasks so we have 4 concurrent cleanup actions + 1 slow scheduled task.
    let mut closed_ids = Vec::new();
    for i in 0..4 {
        let t = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Closed task {i}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        h.writer
            .record_dispatch(&RecordDispatchInput {
                task_id: t.id.clone(),
                mode: DispatchMode::Work,
                actor: "claude".to_string(),
                agent_name: t.id.clone(),
                agent_kind: "claude".to_string(),
                model: None,
                workspace_id: format!("w{i}"),
                tab_id: Some(format!("w{i}:t1")),
                pane_id: format!("w{i}:p1"),
                worktree_path: format!("/tmp/wt-{i}"),
                branch: format!("b-{i}"),
                claim_fencing: 1,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            })
            .await
            .unwrap();
        h.writer
            .close_by_operator(&OperatorCloseInput {
                task_id: t.id.clone(),
                actor: "tj".to_string(),
                reason: "done".to_string(),
                session_token: None,
                now: None,
            })
            .await
            .unwrap();
        closed_ids.push(t.id);
    }

    // Create 1 active scheduled task that is also thrashing (and will be slow to verify timeout).
    let sched = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Scheduled thrashing task".to_string(),
            labels: vec!["schedule:nightly".to_string()],
            claimed_by: Some("claude".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .record_task_thrashing(
            &sched.id,
            "repeated_tool_call",
            "stuck repeating cargo test",
            10,
            5,
            "loop-guard",
            None,
        )
        .await
        .unwrap();

    // Seed an overdue question + overdue lease to verify SettleExpiredDeadlines runs.
    let past = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
    h.writer
        .ask_question(&AskQuestionInput {
            to_task_id: sched.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            question: "Proceed?".to_string(),
            default_action: "Proceed with default".to_string(),
            within_seconds: Some(60),
            urgent: false,
            now: Some(past),
        })
        .await
        .unwrap();
    h.writer
        .acquire_lease(&LeaseAcquireInput {
            resource: "deploy:reconcile-test".to_string(),
            task_id: sched.id.clone(),
            ttl_seconds: Some(60),
            purpose: Some("expired lease".to_string()),
            key: None,
            actor: "tj".to_string(),
            now: Some(past),
        })
        .await
        .unwrap();

    // Live Herdr agent for `sched` so pane metadata sync runs on Pass 1 and diffs out on Pass 2.
    let herdr = MockHerdr::new(vec![AgentInfo {
        name: Some(sched.id.clone()),
        agent: Some("claude".to_string()),
        agent_status: "working".to_string(),
        pane_id: "w99:p1".to_string(),
        tab_id: "w99:t1".to_string(),
        workspace_id: "w99".to_string(),
        cwd: None,
        focused: false,
        state_change_seq: 1,
    }]);

    let handler =
        ConcurrencyTrackingHandler::new(Some(sched.id.clone()), Duration::from_millis(40));
    let mut engine = ReconcileEngine::new();
    let cfg = ReconcileConfig {
        dry_run: false,
        actor: "reconcile-test".to_string(),
        concurrency: 2,
        action_timeout: Duration::from_millis(120),
        idle_grace: Duration::from_secs(3600),
        ..Default::default()
    };

    // Pass 1: bounded concurrency == 2, slow task times out without aborting siblings,
    // overdue message + lease settled, pane metadata synced once.
    let report1 = engine
        .run_once(&h.writer, &herdr, &handler, &cfg, ReconcileTrigger::Once)
        .await
        .expect("pass 1");
    assert!(report1.locked);
    assert!(!report1.skipped_locked);
    assert_eq!(report1.concurrency, 2);
    assert_eq!(report1.settled_messages, 1);
    assert_eq!(report1.expired_leases, 1);
    assert_eq!(report1.panes_synced, 1);
    assert_eq!(report1.thrashing_detected, 1);
    assert_eq!(report1.timed_out, 1);
    assert!(
        handler.max_in_flight.load(Ordering::SeqCst) <= 2,
        "concurrency must never exceed bound 2"
    );
    assert_eq!(
        handler.seen_thrashing.lock().unwrap().as_slice(),
        std::slice::from_ref(&sched.id)
    );
    assert_eq!(herdr.reported_count(), 1);

    // Pass 2: unchanged pane metadata is skipped (level-triggered diff cache).
    let fast_handler = ConcurrencyTrackingHandler::new(None, Duration::from_millis(1));
    let report2 = engine
        .run_once(
            &h.writer,
            &herdr,
            &fast_handler,
            &cfg,
            ReconcileTrigger::Once,
        )
        .await
        .expect("pass 2");
    assert_eq!(report2.panes_synced, 0);
    assert_eq!(herdr.reported_count(), 1, "unchanged pane must not re-sync");

    // Advisory lock contention skips overlapping pass cleanly.
    let held_lock = h
        .writer
        .try_acquire_reconcile_engine_lock()
        .await
        .unwrap()
        .expect("acquire lock");
    let report_locked = engine
        .run_once(
            &h.writer,
            &herdr,
            &fast_handler,
            &cfg,
            ReconcileTrigger::Once,
        )
        .await
        .expect("pass while locked");
    assert!(report_locked.skipped_locked);
    assert!(!report_locked.locked);
    held_lock.release().await;

    h.teardown().await;
}

#[tokio::test]
async fn reconcile_engine_watch_wakes_promptly_on_listen_qm_events() {
    let Some(h) = ReconcileHarness::setup("reconcile_watch_listen").await else {
        return;
    };

    let herdr = MockHerdr::new(Vec::new());
    let handler = ConcurrencyTrackingHandler::new(None, Duration::from_millis(1));
    let mut engine = ReconcileEngine::new();
    let cfg = ReconcileConfig {
        dry_run: true,
        actor: "reconcile-watch".to_string(),
        concurrency: 2,
        action_timeout: Duration::from_secs(5),
        idle_grace: Duration::from_secs(3600),
        ..Default::default()
    };
    let watch_cfg = WatchConfig {
        poll_interval: Duration::from_secs(60),
        debounce: Duration::from_millis(25),
        max_passes: Some(2),
    };

    let writer_for_event = h.writer.clone();
    let started_tx = Arc::new(tokio::sync::Notify::new());
    let started_rx = Arc::clone(&started_tx);

    let emitter = tokio::spawn(async move {
        started_rx.notified().await;
        tokio::time::sleep(Duration::from_millis(50)).await;
        writer_for_event
            .create_task(&CreateTaskInput {
                title: "Event that wakes --watch".to_string(),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .expect("emit task.created");
    });

    let start = SystemTime::now();
    let reports = tokio::time::timeout(
        Duration::from_secs(5),
        engine.run_watch(&h.writer, &herdr, &handler, &cfg, &watch_cfg, |pass| {
            if matches!(pass.trigger, ReconcileTrigger::WatchInitial) {
                started_tx.notify_one();
            }
        }),
    )
    .await
    .expect("--watch must wake on LISTEN qm_events well before 60s poll_interval")
    .expect("run_watch ok");

    emitter.await.expect("emitter finished");
    assert_eq!(reports.len(), 2);
    assert_eq!(reports[0].trigger, ReconcileTrigger::WatchInitial);
    assert!(
        matches!(
            &reports[1].trigger,
            ReconcileTrigger::EventNotification { kind, .. } if kind == "task.created"
        ),
        "expected EventNotification(task.created), got {:?}",
        reports[1].trigger
    );
    assert!(
        start.elapsed().unwrap_or_default() < Duration::from_secs(5),
        "watch wakeup must be event-driven, not 60s poll"
    );

    h.teardown().await;
}
