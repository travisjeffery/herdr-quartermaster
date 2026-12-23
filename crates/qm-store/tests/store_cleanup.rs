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
            now: None,
        })
        .await
        .unwrap();
    writer
        .close_by_operator(&OperatorCloseInput {
            task_id: closed_undispatched.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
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
        .unwrap();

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

    // Prior notes are preserved verbatim; exactly one CLEANUP: note was appended.
    let after_notes = store.list_notes(&closed_dispatched.id).await.unwrap();
    assert_eq!(after_notes.len(), before_notes.len() + 1);
    assert_eq!(&after_notes[..before_notes.len()], before_notes.as_slice());
    let added = after_notes.last().unwrap();
    assert_eq!(added.seq, rec.note_seq);
    assert!(added.body.starts_with("CLEANUP:"));
    assert!(added.body.contains("outcome=preserved"));
    assert!(added.body.contains("[dirty]"));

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
