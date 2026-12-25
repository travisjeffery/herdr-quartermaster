use qm_store::{
    clean_posix_path, BranchCleanupAction, BranchCleanupOutcome, ClaimTaskInput,
    CleanupOverallOutcome, CleanupTrigger, ConnectConfig, CreateTaskInput, DispatchMode,
    HerdrCleanupAction, HerdrCleanupOutcome, OperatorCloseInput, RecordCleanupInput,
    RecordDispatchInput, Store, TaskCleanupReport, WorktreeCleanupAction, WorktreeCleanupOutcome,
    WorktreePreserveReason, WriteStore, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
    EVENT_TASK_CLEANUP, EVENT_TASK_DISPATCHED,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const CLEANUP_STORE_TEST_DB: &str = "quartermaster_v1_cleanup_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const CLEANUP_LOCK_KEY: i64 = 0x514d_5631_434c_4e55;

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
        "tests must never target live postgres socket {DEFAULT_PG_SOCKET}"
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

async fn setup_fresh_store(
    test_name: &str,
) -> Option<(
    Store,
    WriteStore,
    tokio_postgres::Client,
    tokio::task::JoinHandle<()>,
)> {
    let (host, user) = scratch_socket_or_skip(test_name)?;
    if !ensure_database(&host, &user, CLEANUP_STORE_TEST_DB)
        .await
        .expect("ensure cleanup test database")
    {
        eprintln!("skipping {test_name}: cannot connect to {host}");
        return None;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(CLEANUP_STORE_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect test admin");
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&CLEANUP_LOCK_KEY])
        .await
        .expect("acquire cleanup test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let cfg = ConnectConfig::new(host, CLEANUP_STORE_TEST_DB, user);
    let writer = WriteStore::connect_unchecked(cfg.clone())
        .await
        .expect("connect unchecked writer");
    writer.migrate().await.expect("migrate v1 schema");
    let writer = WriteStore::connect(cfg.clone())
        .await
        .expect("connect validated writer");
    let store = Store::connect(cfg).await.expect("connect read-only store");
    Some((store, writer, admin, driver))
}

#[tokio::test]
async fn cleanup_store_records_outcomes_without_altering_task_verdict_or_dispatch() {
    let Some((store, writer, admin, _driver)) = setup_fresh_store(
        "cleanup_store_records_outcomes_without_altering_task_verdict_or_dispatch",
    )
    .await
    else {
        return;
    };

    // Create two tasks: one closed with dispatch, one closed without dispatch, one still active with dispatch.
    let closed_dispatched = writer
        .create_task(&CreateTaskInput {
            title: "Dispatched task to clean".to_string(),
            repo: Some("herdr-quartermaster".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let closed_undispatched = writer
        .create_task(&CreateTaskInput {
            title: "Never dispatched closed task".to_string(),
            repo: Some("herdr-quartermaster".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let active_dispatched = writer
        .create_task(&CreateTaskInput {
            title: "Active dispatched task".to_string(),
            repo: Some("herdr-quartermaster".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Claim & record work + verify dispatches on closed_dispatched.
    let cl1 = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: closed_dispatched.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    let work_disp = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: closed_dispatched.id.clone(),
            actor: "claude".to_string(),
            agent_name: closed_dispatched.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w10".to_string(),
            pane_id: "w10:p1".to_string(),
            tab_id: Some("w10:t1".to_string()),
            worktree_path: "/data/worktrees/herdr-quartermaster/t-one".to_string(),
            branch: "tj/one".to_string(),
            claim_fencing: cl1.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();
    let verify_disp = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: closed_dispatched.id.clone(),
            actor: "reviewer:codex:r1".to_string(),
            agent_name: format!("rev-{}-r1", closed_dispatched.id),
            agent_kind: "codex".to_string(),
            model: None,
            mode: DispatchMode::Verify,
            workspace_id: "w10".to_string(),
            pane_id: "w10:p2".to_string(),
            tab_id: Some("w10:t2".to_string()),
            worktree_path: "/data/worktrees/herdr-quartermaster/t-one".to_string(),
            branch: "tj/one".to_string(),
            claim_fencing: cl1.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // Dispatch the active task into a separate workspace.
    let cl_act = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: active_dispatched.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    writer
        .record_dispatch(&RecordDispatchInput {
            task_id: active_dispatched.id.clone(),
            actor: "claude".to_string(),
            agent_name: active_dispatched.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w20".to_string(),
            pane_id: "w20:p1".to_string(),
            tab_id: Some("w20:t1".to_string()),
            worktree_path: "/data/worktrees/herdr-quartermaster/t-active".to_string(),
            branch: "tj/active".to_string(),
            claim_fencing: cl_act.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // Close the first two tasks.
    writer
        .close_by_operator(&OperatorCloseInput {
            task_id: closed_dispatched.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    writer
        .close_by_operator(&OperatorCloseInput {
            task_id: closed_undispatched.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    // Snapshot task row, verdict, notes, events before cleanup recording.
    let before_detail = store.task_detail(&closed_dispatched.id, 100).await.unwrap();
    let before_notes = store.list_notes(&closed_dispatched.id).await.unwrap();
    let before_events = store
        .list_events(0, Some("task"), Some(&closed_dispatched.id), 100)
        .await
        .unwrap();

    // list_dispatches returns both dispatches newest-first.
    let dispatches = store.list_dispatches(&closed_dispatched.id).await.unwrap();
    assert_eq!(dispatches.len(), 2);
    assert_eq!(dispatches[0].event_id, verify_disp.event_id);
    assert_eq!(dispatches[1].event_id, work_disp.event_id);

    // list_active_dispatches returns only the non-closed task.
    let active = store.list_active_dispatches().await.unwrap();
    assert_eq!(active.len(), 1);
    assert_eq!(active[0].task_id, active_dispatched.id);

    // list_closed_dispatched_tasks returns only the closed task that has a dispatch.
    let closed_list = store
        .list_closed_dispatched_tasks(Some("herdr-quartermaster"), None)
        .await
        .unwrap();
    assert_eq!(closed_list.len(), 1);
    assert_eq!(closed_list[0].task_id, closed_dispatched.id);
    assert_eq!(closed_list[0].dispatches.len(), 2);
    assert!(closed_list[0].latest_cleanup.is_none());

    // Record a cleanup outcome and verify task record, verdict, prior notes, and dispatch are preserved.
    let report = TaskCleanupReport {
        task_id: closed_dispatched.id.clone(),
        task_title: Some(closed_dispatched.title.clone()),
        trigger: CleanupTrigger::PostClose,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Preserved,
        dispatch_event_id: Some(verify_disp.event_id.clone()),
        dispatches_evaluated: 2,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::WorkspaceClosed,
            workspace_id: Some("w10".to_string()),
            pane_id: Some("w10:p2".to_string()),
            agent_name: Some(format!("rev-{}-r1", closed_dispatched.id)),
            live_agent_status: None,
            shared_workspace: false,
            reason: "closed workspace w10".to_string(),
        }],
        worktree: WorktreeCleanupOutcome {
            action: WorktreeCleanupAction::Preserved,
            path: Some("/data/worktrees/herdr-quartermaster/t-one".to_string()),
            preserve_reason: Some(WorktreePreserveReason::Dirty),
            dirty: true,
            unmerged: false,
            checked_out_branch: Some("tj/one".to_string()),
            main_ref: Some("refs/heads/main".to_string()),
            reason: "preserved at /data/worktrees/herdr-quartermaster/t-one: dirty (1 modified)"
                .to_string(),
        },
        branch: BranchCleanupOutcome {
            action: BranchCleanupAction::Preserved,
            branch: Some("tj/one".to_string()),
            deleted_branches: Vec::new(),
            preserved_branches: vec!["tj/one".to_string()],
            reason: "worktree preserved (dirty)".to_string(),
        },
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };

    let rec = writer
        .record_cleanup(&RecordCleanupInput {
            task_id: closed_dispatched.id.clone(),
            actor: "tj".to_string(),
            report,
            now: None,
        })
        .await
        .unwrap()
        .expect("first cleanup record should persist");

    // Verify task record, updated_at, closed_at, verdict, and latest_dispatch are untouched.
    let after_detail = store.task_detail(&closed_dispatched.id, 100).await.unwrap();
    assert_eq!(after_detail.status, before_detail.status);
    assert_eq!(after_detail.title, before_detail.title);
    assert_eq!(after_detail.closed_at, before_detail.closed_at);
    assert_eq!(after_detail.updated_at, before_detail.updated_at);
    assert_eq!(
        after_detail.close_verdict_id,
        before_detail.close_verdict_id
    );
    assert_eq!(after_detail.close_verdict, before_detail.close_verdict);
    assert_eq!(after_detail.latest_dispatch, before_detail.latest_dispatch);

    // T2.3: Operational cleanup records live solely in qm.events +
    // qm.task_cleanup_state — qm.task_notes is preserved verbatim with zero
    // machine-chatter pollution.
    let after_notes = store.list_notes(&closed_dispatched.id).await.unwrap();
    assert_eq!(after_notes, before_notes);
    assert_eq!(rec.note_seq, None);
    assert_eq!(rec.note_id, None);
    assert_eq!(
        after_detail.latest_cleanup.as_ref().map(|c| c.outcome),
        Some(CleanupOverallOutcome::Preserved)
    );

    // Prior events (including task.dispatched) are untouched; task.cleanup was appended.
    let after_events = store
        .list_events(0, Some("task"), Some(&closed_dispatched.id), 100)
        .await
        .unwrap();
    assert_eq!(
        &after_events[..before_events.len()],
        before_events.as_slice()
    );
    assert!(after_events
        .iter()
        .any(|e| e.kind == EVENT_TASK_DISPATCHED && e.event_id == work_disp.event_id));
    assert!(after_events
        .iter()
        .any(|e| e.kind == EVENT_TASK_CLEANUP && e.event_id == rec.event_id));

    // latest_cleanup_event and list_closed_dispatched_tasks surface the cleanup summary.
    let latest = store
        .latest_cleanup_event(&closed_dispatched.id)
        .await
        .unwrap()
        .expect("latest cleanup summary");
    assert_eq!(latest.event_id, rec.event_id);
    assert_eq!(latest.outcome, CleanupOverallOutcome::Preserved);
    assert_eq!(
        latest.dispatch_event_id.as_deref(),
        Some(verify_disp.event_id.as_str())
    );

    let closed_after = store
        .list_closed_dispatched_tasks(None, None)
        .await
        .unwrap();
    assert_eq!(closed_after.len(), 1);
    assert_eq!(
        closed_after[0]
            .latest_cleanup
            .as_ref()
            .map(|c| c.event_id.as_str()),
        Some(rec.event_id.as_str())
    );

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLEANUP_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn cleanup_store_suppresses_unchanged_duplicates_and_surfaces_pending_cleanups_in_catchup() {
    let Some((store, writer, admin, _driver)) = setup_fresh_store(
        "cleanup_store_suppresses_unchanged_duplicates_and_surfaces_pending_cleanups_in_catchup",
    )
    .await
    else {
        return;
    };

    let make_closed_dispatched = |title: &'static str, ws: &'static str, wt: &'static str| {
        let writer = writer.clone();
        async move {
            let task = writer
                .create_task(&CreateTaskInput {
                    title: title.to_string(),
                    repo: Some("herdr-quartermaster".to_string()),
                    actor: "tj".to_string(),
                    ..Default::default()
                })
                .await
                .unwrap();
            let cl = writer
                .claim_for_dispatch(&ClaimTaskInput {
                    task_id: task.id.clone(),
                    actor: "claude".to_string(),
                    ttl_seconds: None,
                    now: None,
                })
                .await
                .unwrap();
            let disp = writer
                .record_dispatch(&RecordDispatchInput {
                    task_id: task.id.clone(),
                    actor: "claude".to_string(),
                    agent_name: task.id.clone(),
                    agent_kind: "claude".to_string(),
                    model: None,
                    mode: DispatchMode::Work,
                    workspace_id: ws.to_string(),
                    pane_id: format!("{ws}:p1"),
                    tab_id: Some(format!("{ws}:t1")),
                    worktree_path: wt.to_string(),
                    branch: format!("tj/{}", task.id),
                    claim_fencing: cl.fencing,
                    retries: Default::default(),
                    session_token_hash: None,
                    session_role: None,
                    session_review_round: None,
                    now: None,
                })
                .await
                .unwrap();
            writer
                .close_by_operator(&OperatorCloseInput {
                    task_id: task.id.clone(),
                    actor: "tj".to_string(),
                    reason: "done".to_string(),
                    session_token: None,
                    now: None,
                })
                .await
                .unwrap();
            (task, disp)
        }
    };

    let (t_deferred, d_deferred) = make_closed_dispatched(
        "Deferred live worker task",
        "w30",
        "/data/worktrees/herdr-quartermaster/t-def",
    )
    .await;
    let (t_preserved, d_preserved) = make_closed_dispatched(
        "Preserved dirty worktree task",
        "w31",
        "/data/worktrees/herdr-quartermaster/t-pres",
    )
    .await;
    let (t_failed, d_failed) = make_closed_dispatched(
        "Failed herdr cleanup task",
        "w32",
        "/data/worktrees/herdr-quartermaster/t-fail",
    )
    .await;

    // 1. Initial post-close SkippedLiveWorker records once and surfaces in catchup.
    let deferred_report = TaskCleanupReport {
        task_id: t_deferred.id.clone(),
        task_title: Some(t_deferred.title.clone()),
        trigger: CleanupTrigger::PostClose,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::SkippedLiveWorker,
        dispatch_event_id: Some(d_deferred.event_id.clone()),
        dispatches_evaluated: 1,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::SkippedLiveWorker,
            workspace_id: Some("w30".to_string()),
            pane_id: Some("w30:p1".to_string()),
            agent_name: Some(t_deferred.id.clone()),
            live_agent_status: Some("done".to_string()),
            shared_workspace: false,
            reason: format!(
                "live worker {} (status=done) still attached in pane w30:p1; skipping teardown",
                t_deferred.id
            ),
        }],
        worktree: WorktreeCleanupOutcome {
            action: WorktreeCleanupAction::SkippedLiveWorker,
            path: Some("/data/worktrees/herdr-quartermaster/t-def".to_string()),
            preserve_reason: None,
            dirty: false,
            unmerged: false,
            checked_out_branch: None,
            main_ref: None,
            reason: "live worker still attached; worktree evaluation deferred".to_string(),
        },
        branch: BranchCleanupOutcome {
            action: BranchCleanupAction::SkippedLiveWorker,
            branch: Some(format!("tj/{}", t_deferred.id)),
            deleted_branches: Vec::new(),
            preserved_branches: Vec::new(),
            reason: "live worker still attached; branch evaluation deferred".to_string(),
        },
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };
    let rec1 = writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_deferred.id.clone(),
            actor: "tj".to_string(),
            report: deferred_report.clone(),
            now: None,
        })
        .await
        .unwrap()
        .expect("initial deferred cleanup must be recorded");

    let count_cleanup_events = |task_id: String| {
        let store = store.clone();
        async move {
            store
                .list_events(0, Some("task"), Some(&task_id), 200)
                .await
                .unwrap()
                .into_iter()
                .filter(|e| e.kind == EVENT_TASK_CLEANUP)
                .count()
        }
    };
    let count_cleanup_notes = |task_id: String| {
        let store = store.clone();
        async move {
            store
                .list_notes(&task_id)
                .await
                .unwrap()
                .into_iter()
                .filter(|n| n.body.starts_with("CLEANUP:"))
                .count()
        }
    };

    assert_eq!(count_cleanup_events(t_deferred.id.clone()).await, 1);
    assert_eq!(count_cleanup_notes(t_deferred.id.clone()).await, 0);

    // Two consecutive unchanged sweep attempts (including done -> idle status jitter) add zero records.
    for status in ["done", "idle"] {
        let mut repeat = deferred_report.clone();
        repeat.trigger = CleanupTrigger::Sweep;
        repeat.herdr[0].live_agent_status = Some(status.to_string());
        repeat.herdr[0].reason = format!(
            "live worker {} (status={status}) still attached in pane w30:p1; skipping teardown",
            t_deferred.id
        );
        let res = writer
            .record_cleanup(&RecordCleanupInput {
                task_id: t_deferred.id.clone(),
                actor: "tj".to_string(),
                report: repeat,
                now: None,
            })
            .await
            .unwrap();
        assert!(
            res.is_none(),
            "unchanged deferred outcome must be suppressed"
        );
    }
    assert_eq!(count_cleanup_events(t_deferred.id.clone()).await, 1);
    assert_eq!(count_cleanup_notes(t_deferred.id.clone()).await, 0);

    // 2. Preserved dirty task records once on close, suppresses on sweep (WorkspaceClosed -> AlreadyGone),
    //    and does NOT show up as a pending cleanup in catchup.
    let preserved_close = TaskCleanupReport {
        task_id: t_preserved.id.clone(),
        task_title: Some(t_preserved.title.clone()),
        trigger: CleanupTrigger::PostClose,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Preserved,
        dispatch_event_id: Some(d_preserved.event_id.clone()),
        dispatches_evaluated: 1,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::WorkspaceClosed,
            workspace_id: Some("w31".to_string()),
            pane_id: Some("w31:p1".to_string()),
            agent_name: Some(t_preserved.id.clone()),
            live_agent_status: None,
            shared_workspace: false,
            reason: "closed workspace w31".to_string(),
        }],
        worktree: WorktreeCleanupOutcome {
            action: WorktreeCleanupAction::Preserved,
            path: Some("/data/worktrees/herdr-quartermaster/t-pres".to_string()),
            preserve_reason: Some(WorktreePreserveReason::Dirty),
            dirty: true,
            unmerged: false,
            checked_out_branch: Some(format!("tj/{}", t_preserved.id)),
            main_ref: Some("refs/heads/main".to_string()),
            reason: "preserved: dirty (1 modified)".to_string(),
        },
        branch: BranchCleanupOutcome {
            action: BranchCleanupAction::Preserved,
            branch: Some(format!("tj/{}", t_preserved.id)),
            deleted_branches: Vec::new(),
            preserved_branches: vec![format!("tj/{}", t_preserved.id)],
            reason: "worktree preserved (dirty)".to_string(),
        },
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_preserved.id.clone(),
            actor: "tj".to_string(),
            report: preserved_close.clone(),
            now: None,
        })
        .await
        .unwrap()
        .is_some());

    let mut preserved_sweep = preserved_close.clone();
    preserved_sweep.trigger = CleanupTrigger::Sweep;
    preserved_sweep.herdr[0].action = HerdrCleanupAction::AlreadyGone;
    preserved_sweep.herdr[0].reason = "workspace w31 already gone".to_string();
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_preserved.id.clone(),
            actor: "tj".to_string(),
            report: preserved_sweep,
            now: None,
        })
        .await
        .unwrap()
        .is_none());
    assert_eq!(count_cleanup_events(t_preserved.id.clone()).await, 1);

    // 3. Failed task suppresses identical failure reason, records once when reason changes.
    let failed_a = TaskCleanupReport {
        task_id: t_failed.id.clone(),
        task_title: Some(t_failed.title.clone()),
        trigger: CleanupTrigger::PostClose,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Failed,
        dispatch_event_id: Some(d_failed.event_id.clone()),
        dispatches_evaluated: 1,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::Failed,
            workspace_id: Some("w32".to_string()),
            pane_id: Some("w32:p1".to_string()),
            agent_name: Some(t_failed.id.clone()),
            live_agent_status: None,
            shared_workspace: false,
            reason: "herdr liveness check failed: connection refused".to_string(),
        }],
        worktree: WorktreeCleanupOutcome {
            action: WorktreeCleanupAction::SkippedHerdrUnverified,
            path: Some("/data/worktrees/herdr-quartermaster/t-fail".to_string()),
            preserve_reason: None,
            dirty: false,
            unmerged: false,
            checked_out_branch: None,
            main_ref: None,
            reason: "Herdr liveness check failed".to_string(),
        },
        branch: BranchCleanupOutcome {
            action: BranchCleanupAction::SkippedHerdrUnverified,
            branch: Some(format!("tj/{}", t_failed.id)),
            deleted_branches: Vec::new(),
            preserved_branches: Vec::new(),
            reason: "Herdr liveness check failed".to_string(),
        },
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_failed.id.clone(),
            actor: "tj".to_string(),
            report: failed_a.clone(),
            now: None,
        })
        .await
        .unwrap()
        .is_some());
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_failed.id.clone(),
            actor: "tj".to_string(),
            report: failed_a.clone(),
            now: None,
        })
        .await
        .unwrap()
        .is_none());

    let mut failed_b = failed_a.clone();
    failed_b.trigger = CleanupTrigger::Sweep;
    failed_b.herdr[0].reason = "herdr liveness check failed: permission denied".to_string();
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_failed.id.clone(),
            actor: "tj".to_string(),
            report: failed_b,
            now: None,
        })
        .await
        .unwrap()
        .is_some());
    assert_eq!(count_cleanup_events(t_failed.id.clone()).await, 2);

    // 4. Catchup surfaces t_deferred (skipped_live_worker) and t_failed (failed), NOT t_preserved.
    let cu = store.catchup().await.unwrap();
    assert_eq!(cu.pending_cleanups_count, 2);
    assert_eq!(cu.pending_cleanups.len(), 2);
    let def_item = cu
        .pending_cleanups
        .iter()
        .find(|p| p.task_id == t_deferred.id)
        .expect("deferred task must appear in catchup pending_cleanups");
    assert_eq!(def_item.outcome, CleanupOverallOutcome::SkippedLiveWorker);
    assert_eq!(def_item.event_id, rec1.event_id);
    assert!(def_item
        .reason
        .as_deref()
        .is_some_and(|r| r.contains("still attached in pane w30:p1")));
    assert!(cu.pending_cleanups.iter().any(|p| p.task_id == t_failed.id));
    assert!(!cu
        .pending_cleanups
        .iter()
        .any(|p| p.task_id == t_preserved.id));

    // 5. Completing cleanup on t_deferred records once and removes it from catchup pending_cleanups.
    let cleaned_report = TaskCleanupReport {
        task_id: t_deferred.id.clone(),
        task_title: Some(t_deferred.title.clone()),
        trigger: CleanupTrigger::Sweep,
        dry_run: false,
        noop: false,
        record_suppressed: false,
        outcome: CleanupOverallOutcome::Cleaned,
        dispatch_event_id: Some(d_deferred.event_id.clone()),
        dispatches_evaluated: 1,
        herdr: vec![HerdrCleanupOutcome {
            action: HerdrCleanupAction::WorkspaceClosed,
            workspace_id: Some("w30".to_string()),
            pane_id: Some("w30:p1".to_string()),
            agent_name: Some(t_deferred.id.clone()),
            live_agent_status: None,
            shared_workspace: false,
            reason: "closed workspace w30".to_string(),
        }],
        worktree: WorktreeCleanupOutcome {
            action: WorktreeCleanupAction::Removed,
            path: Some("/data/worktrees/herdr-quartermaster/t-def".to_string()),
            preserve_reason: None,
            dirty: false,
            unmerged: false,
            checked_out_branch: Some(format!("tj/{}", t_deferred.id)),
            main_ref: Some("refs/heads/main".to_string()),
            reason: "removed clean worktree merged into refs/heads/main".to_string(),
        },
        branch: BranchCleanupOutcome {
            action: BranchCleanupAction::Deleted,
            branch: Some(format!("tj/{}", t_deferred.id)),
            deleted_branches: vec![format!("tj/{}", t_deferred.id)],
            preserved_branches: Vec::new(),
            reason: "deleted merged branch".to_string(),
        },
        event_id: None,
        note_seq: None,
        warnings: Vec::new(),
    };
    assert!(writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t_deferred.id.clone(),
            actor: "tj".to_string(),
            report: cleaned_report,
            now: None,
        })
        .await
        .unwrap()
        .is_some());
    assert_eq!(count_cleanup_events(t_deferred.id.clone()).await, 2);
    assert_eq!(count_cleanup_notes(t_deferred.id.clone()).await, 0);

    let cu_after = store.catchup().await.unwrap();
    assert_eq!(cu_after.pending_cleanups_count, 1);
    assert!(!cu_after
        .pending_cleanups
        .iter()
        .any(|p| p.task_id == t_deferred.id));
    assert!(cu_after
        .pending_cleanups
        .iter()
        .any(|p| p.task_id == t_failed.id));

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&CLEANUP_LOCK_KEY])
        .await;
}
