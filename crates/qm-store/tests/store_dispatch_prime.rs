use std::time::{Duration, SystemTime};

use qm_store::{
    build_evaluation_skeleton, clean_posix_path, parse_evaluation_json, AttachFenceState,
    AttachFenceStatus, ClaimTaskInput, CloseOutcome, ConnectConfig, CreateTaskInput, DispatchMode,
    EvaluateCloseInput, RecordDispatchAttachInput, RecordDispatchFailureInput, RecordDispatchInput,
    SetHoldInput, Store, StoreError, UnclaimTaskInput, WriteStore, DEFAULT_PG_DB,
    DEFAULT_PG_SOCKET, DEFAULT_PG_USER, DERIVED_GOAL_CRITERION, EVENT_TASK_DISPATCHED,
    EVENT_TASK_DISPATCH_ATTACHED, VERDICT_KIND_VERIFIED,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const PHASE4_STORE_TEST_DB: &str = "quartermaster_v1_phase4_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const PHASE4_LOCK_KEY: i64 = 0x514d_5631_5048_3034;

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
    if !ensure_database(&host, &user, PHASE4_STORE_TEST_DB)
        .await
        .expect("ensure phase4 test database")
    {
        eprintln!("skipping {test_name}: cannot connect to {host}");
        return None;
    }

    let mut pg_cfg = PgConfig::new();
    pg_cfg.host(&host);
    pg_cfg.dbname(PHASE4_STORE_TEST_DB);
    pg_cfg.user(&user);
    let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect test admin");
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });

    admin
        .execute("SELECT pg_advisory_lock($1)", &[&PHASE4_LOCK_KEY])
        .await
        .expect("acquire phase4 test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .expect("reset qm schema");

    let cfg = ConnectConfig::new(host, PHASE4_STORE_TEST_DB, user);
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
async fn prime_shares_phase3_criteria_pointers_digest_truncation_and_relations() {
    let Some((store, writer, admin, _driver)) =
        setup_fresh_store("prime_shares_phase3_criteria_pointers_digest_truncation_and_relations")
            .await
    else {
        return;
    };

    assert!(
        store.is_read_only().await.unwrap(),
        "prime must run on a forced read-only Store session"
    );

    let parent = writer
        .create_task(&CreateTaskInput {
            title: "Parent epic".to_string(),
            repo: Some("herdr-quartermaster".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let open_blocker = writer
        .create_task(&CreateTaskInput {
            title: "Open blocker".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let closed_blocker = writer
        .create_task(&CreateTaskInput {
            title: "Closed blocker".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    writer
        .close_by_operator(&qm_store::OperatorCloseInput {
            task_id: closed_blocker.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let related = writer
        .create_task(&CreateTaskInput {
            title: "Related task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Implement prime and dispatch".to_string(),
            description: "Deliver v1 prime + Herdr dispatch".to_string(),
            design: "Use Herdr socket protocol 22".to_string(),
            acceptance_criteria:
                "- [ ] Prime matches phase 3 criteria\n1. Dispatch claims atomically\n- Prime matches phase 3 criteria\n"
                    .to_string(),
            parent: Some(parent.id.clone()),
            labels: vec!["phase4".to_string(), "next".to_string()],
            blocked_by: vec![open_blocker.id.clone(), closed_blocker.id.clone()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    writer
        .add_dep(&task.id, &related.id, Some("related"), "tj")
        .await
        .unwrap();

    let child = writer
        .create_task(&CreateTaskInput {
            title: "Child follow-up".to_string(),
            parent: Some(task.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();

    writer
        .set_hold(&SetHoldInput {
            task_id: task.id.clone(),
            reason: "waiting on schema".to_string(),
            by_actor: "tj".to_string(),
            until: Some(SystemTime::now() + Duration::from_secs(7200)),
            now: None,
        })
        .await
        .unwrap();

    // Add 6 notes; put evidence pointers on note #1 (which will be outside the
    // recent-3 display window!) to prove prime computes pointers + context_digest
    // across ALL notes, matching Phase 3 close.rs.
    writer
        .add_note(
            &task.id,
            "claude",
            "PR: https://github.com/travisjeffery/herdr-quartermaster/pull/544\nRUN: https://github.com/travisjeffery/herdr-quartermaster/actions/runs/12345\nRAN: cargo test --workspace -> ok",
        )
        .await
        .unwrap();
    for i in 2..=6 {
        writer
            .add_note(&task.id, "claude", &format!("progress update #{i}"))
            .await
            .unwrap();
    }

    let prime = store
        .task_prime_data(&task.id, 3, Some(&task.id))
        .await
        .unwrap();
    let phase3_state = store.task_verification_state(&task.id).await.unwrap();

    assert_eq!(prime.criteria, phase3_state.criteria);
    assert_eq!(
        prime.criteria.criteria,
        vec![
            "Prime matches phase 3 criteria",
            "Dispatch claims atomically",
        ]
    );
    assert_eq!(prime.context_digest, phase3_state.context_digest);
    assert_eq!(
        prime.evidence_pointers.pr_urls,
        vec!["https://github.com/travisjeffery/herdr-quartermaster/pull/544"]
    );
    assert_eq!(
        prime.evidence_pointers.run_urls,
        vec!["https://github.com/travisjeffery/herdr-quartermaster/actions/runs/12345"]
    );
    assert_eq!(
        prime.evidence_pointers.ran_lines,
        vec!["RAN: cargo test --workspace -> ok"]
    );

    // Bounded notes truncation.
    assert_eq!(prime.total_notes, 6);
    assert_eq!(prime.notes.len(), 3);
    assert!(prime.notes_truncated);
    assert_eq!(prime.notes_omitted, 3);
    assert_eq!(prime.notes[0].seq, 6);
    assert_eq!(prime.notes[2].seq, 4);

    // Dependencies ordered blockers first (unresolved blocker -> closed blocker -> related).
    assert_eq!(prime.dependencies.len(), 3);
    assert_eq!(prime.dependencies[0].depends_on, open_blocker.id);
    assert!(prime.dependencies[0].unresolved_blocker);
    assert_eq!(prime.dependencies[1].depends_on, closed_blocker.id);
    assert!(!prime.dependencies[1].unresolved_blocker);
    assert_eq!(prime.dependencies[2].depends_on, related.id);

    // Parent / children / claim / hold / worker fence.
    assert_eq!(prime.parent.as_ref().unwrap().id, parent.id);
    assert_eq!(prime.children.len(), 1);
    assert_eq!(prime.children[0].id, child.id);
    assert_eq!(prime.claim.claimed_by, "claude");
    assert_eq!(prime.claim.fencing, 1);
    assert!(prime.claim.expires_at.is_some());
    assert!(!prime.claim_expired);
    assert!(prime.hold_active);
    assert_eq!(prime.hold.as_ref().unwrap().reason, "waiting on schema");
    assert!(prime.worker.worker_context);
    assert!(!prime.worker.can_attest);

    // Derived criterion parity with Phase 3 on a task without explicit acceptance criteria.
    let derived_prime = store.task_prime_data(&child.id, 5, None).await.unwrap();
    let derived_state = store.task_verification_state(&child.id).await.unwrap();
    assert!(derived_prime.criteria.derived);
    assert_eq!(
        derived_prime.criteria.criteria,
        vec![DERIVED_GOAL_CRITERION]
    );
    assert_eq!(derived_prime.criteria, derived_state.criteria);
    assert_eq!(derived_prime.context_digest, derived_state.context_digest);
    assert!(!derived_prime.worker.worker_context);
    assert!(derived_prime.worker.can_attest);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&PHASE4_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn verify_skeleton_round_trips_into_phase3_close_eval() {
    let Some((store, writer, admin, _driver)) =
        setup_fresh_store("verify_skeleton_round_trips_into_phase3_close_eval").await
    else {
        return;
    };

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Round-trip verify skeleton".to_string(),
            acceptance_criteria: "- Compiles cleanly\n- Tests pass\n".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let prime = store.task_prime_data(&task.id, 20, None).await.unwrap();
    let verify_prime = prime.to_verify_prime();
    let mut skeleton = build_evaluation_skeleton(&verify_prime.criteria);
    assert_eq!(skeleton, verify_prime.evaluation_skeleton);
    assert_eq!(skeleton.criteria.len(), 2);

    for item in &mut skeleton.criteria {
        item.status = "passed".to_string();
        item.evidence = format!("observed {}", item.criterion);
        item.source = "cargo test --workspace".to_string();
    }
    let raw = serde_json::to_string(&skeleton).unwrap();
    let eval_input = parse_evaluation_json(&raw).unwrap();

    let closed = writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task.id.clone(),
            actor: "verifier".to_string(),
            reason: "verified from skeleton".to_string(),
            evaluation: eval_input,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(closed.closed);
    assert_eq!(closed.outcome, CloseOutcome::Verified);
    assert_eq!(closed.verdict.as_ref().unwrap().kind, VERDICT_KIND_VERIFIED);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&PHASE4_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn dispatch_store_refusals_claim_fencing_and_recording() {
    let Some((store, writer, admin, _driver)) =
        setup_fresh_store("dispatch_store_refusals_claim_fencing_and_recording").await
    else {
        return;
    };

    // 1. Closed task refused.
    let closed_task = writer
        .create_task(&CreateTaskInput {
            title: "Already done".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    writer
        .close_by_operator(&qm_store::OperatorCloseInput {
            task_id: closed_task.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    let err = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: closed_task.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(err, StoreError::InvalidTransition(_)));

    // 2. Held task refused until hold is cleared.
    let target = writer
        .create_task(&CreateTaskInput {
            title: "Dispatch target".to_string(),
            acceptance_criteria: "- Ready to ship\n".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    writer
        .set_hold(&SetHoldInput {
            task_id: target.id.clone(),
            reason: "freeze".to_string(),
            by_actor: "tj".to_string(),
            until: None,
            now: None,
        })
        .await
        .unwrap();
    let err = writer
        .preflight_dispatch(&target.id, "claude", None)
        .await
        .unwrap_err();
    assert!(matches!(err, StoreError::Conflict(_)));
    assert!(err.to_string().contains("held"));
    writer.clear_hold(&target.id, "tj").await.unwrap();

    // 3. Blocked on unfinished local `blocks` dep refused until blocker closes.
    let blocker = writer
        .create_task(&CreateTaskInput {
            title: "Blocker".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    writer
        .add_dep(&target.id, &blocker.id, Some("blocks"), "tj")
        .await
        .unwrap();
    let err = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: target.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(err, StoreError::Conflict(_)));
    assert!(err.to_string().contains(&blocker.id));
    writer
        .close_by_operator(&qm_store::OperatorCloseInput {
            task_id: blocker.id.clone(),
            actor: "tj".to_string(),
            reason: "unblocked".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    // 4. Already claimed by someone else refused until unclaimed.
    writer
        .claim_task(&ClaimTaskInput {
            task_id: target.id.clone(),
            actor: "other-worker".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();
    let err = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: target.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(err, StoreError::AlreadyClaimed(_)));
    writer
        .unclaim_task(&UnclaimTaskInput {
            task_id: target.id.clone(),
            actor: "other-worker".to_string(),
            expected_fencing: Some(1),
        })
        .await
        .unwrap();

    // 5. Eligible task claims atomically with fencing = 2, records dispatch
    //    without perturbing context_digest, and surfaces in detail + catchup + latest_dispatch.
    let before_digest = store
        .task_verification_state(&target.id)
        .await
        .unwrap()
        .context_digest;
    assert!(store.latest_dispatch(&target.id).await.unwrap().is_none());

    let claimed = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: target.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(7200),
            now: None,
        })
        .await
        .unwrap();
    assert!(claimed.acquired_new_claim);
    assert_eq!(claimed.fencing, 2);
    assert_eq!(claimed.task.status, "in_progress");
    assert_eq!(claimed.task.claim.claimed_by, "claude");

    let recorded = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: target.id.clone(),
            actor: "claude".to_string(),
            agent_name: target.id.clone(),
            agent_kind: "claude".to_string(),
            model: Some("claude-opus-5-5".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w42".to_string(),
            pane_id: "w42:p1".to_string(),
            tab_id: Some("w42:t1".to_string()),
            worktree_path: "/data/worktrees/demo/t-demo".to_string(),
            branch: "tj/t-demo".to_string(),
            claim_fencing: claimed.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(recorded.workspace_id, "w42");
    assert_eq!(recorded.pane_id, "w42:p1");

    // Context digest unchanged by DISPATCH: note.
    let after_digest = store
        .task_verification_state(&target.id)
        .await
        .unwrap()
        .context_digest;
    assert_eq!(before_digest, after_digest);

    // Surfaced by latest_dispatch, task_detail, catchup, and events.
    let latest = store.latest_dispatch(&target.id).await.unwrap().unwrap();
    assert_eq!(latest.event_id, recorded.event_id);

    let detail = store.task_detail(&target.id, 10).await.unwrap();
    assert_eq!(detail.latest_dispatch.as_ref().unwrap().pane_id, "w42:p1");
    assert_eq!(
        detail.latest_dispatch.as_ref().unwrap().workspace_id,
        "w42"
    );
    assert!(
        !detail.notes.iter().any(|n| n.body.starts_with("DISPATCH:")),
        "operational dispatch records must stay decoupled from qm.task_notes"
    );

    let catchup = store.catchup().await.unwrap();
    assert!(catchup
        .active_dispatches
        .iter()
        .any(|d| d.task_id == target.id && d.dispatch.pane_id == "w42:p1"));

    let events = store
        .list_events(0, Some("task"), Some(&target.id), 50)
        .await
        .unwrap();
    assert!(events.iter().any(|e| e.kind == EVENT_TASK_DISPATCHED));

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&PHASE4_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn attach_dispatch_matches_clean_shape_preserves_fencing_and_records_fence_state() {
    use std::collections::BTreeSet;

    let Some((store, writer, admin, _driver)) = setup_fresh_store(
        "attach_dispatch_matches_clean_shape_preserves_fencing_and_records_fence_state",
    )
    .await
    else {
        return;
    };

    // 1. Clean baseline dispatch to compare exact event payload shape against.
    let clean_task = writer
        .create_task(&CreateTaskInput {
            title: "Clean baseline".to_string(),
            acceptance_criteria: "- Clean works\n".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let clean_claim = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: clean_task.id.clone(),
            actor: "agy".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    let _clean_rec = writer
        .record_dispatch(&RecordDispatchInput {
            task_id: clean_task.id.clone(),
            actor: "agy".to_string(),
            agent_name: clean_task.id.clone(),
            agent_kind: "agy".to_string(),
            model: Some("model-x".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/data/worktrees/demo/clean".to_string(),
            branch: "tj/clean".to_string(),
            claim_fencing: clean_claim.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // 2. Simulated failed dispatch -> needs_me + unclaimed (fencing 1) -> attach_dispatch
    //    re-claims monotonically (fencing 2), returns to in_progress, and writes an
    //    indistinguishable `task.dispatched` payload + linked `task.dispatch_attached`.
    let failed_task = writer
        .create_task(&CreateTaskInput {
            title: "Recover after failed dispatch".to_string(),
            acceptance_criteria: "- Recovery works\n".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let fail_claim = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: failed_task.id.clone(),
            actor: "agy".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    writer
        .record_dispatch_failure(&RecordDispatchFailureInput {
            task_id: failed_task.id.clone(),
            actor: "agy".to_string(),
            agent_name: failed_task.id.clone(),
            agent_kind: "agy".to_string(),
            model: Some("model-x".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w2".to_string(),
            pane_id: "w2:p1".to_string(),
            tab_id: Some("w2:t1".to_string()),
            worktree_path: "/data/worktrees/demo/recover".to_string(),
            branch: "tj/recover".to_string(),
            claim_fencing: fail_claim.fencing,
            stage: "readiness".to_string(),
            attempts: 3,
            retries: Default::default(),
            error: "agent_not_ready".to_string(),
            now: None,
        })
        .await
        .unwrap();
    writer
        .unclaim_task(&UnclaimTaskInput {
            task_id: failed_task.id.clone(),
            actor: "agy".to_string(),
            expected_fencing: Some(fail_claim.fencing),
        })
        .await
        .unwrap();

    let digest_before = store
        .task_verification_state(&failed_task.id)
        .await
        .unwrap()
        .context_digest;
    assert!(store
        .latest_dispatch(&failed_task.id)
        .await
        .unwrap()
        .is_none());

    let attached = writer
        .attach_dispatch(&RecordDispatchAttachInput {
            dispatch: RecordDispatchInput {
                task_id: failed_task.id.clone(),
                actor: "agy".to_string(),
                agent_name: failed_task.id.clone(),
                agent_kind: "agy".to_string(),
                model: Some("model-x".to_string()),
                mode: DispatchMode::Work,
                workspace_id: "w2".to_string(),
                pane_id: "w2:p1".to_string(),
                tab_id: Some("w2:t1".to_string()),
                worktree_path: "/data/worktrees/demo/recover".to_string(),
                branch: "tj/recover".to_string(),
                claim_fencing: 0,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            },
            ttl_seconds: None,
            fence: AttachFenceState::armed(
                Some(5555),
                "QUARTERMASTER_TASK verified in pane w2:p1 (agy pid 5555)",
            ),
        })
        .await
        .unwrap();

    assert!(attached.acquired_new_claim);
    assert_eq!(attached.dispatch.claim_fencing, 2);
    assert_eq!(attached.dispatch.pane_id, "w2:p1");

    // Verify exact shape parity between clean and attached `task.dispatched` event payloads.
    let clean_ev = store
        .list_events(0, Some("task"), Some(&clean_task.id), 50)
        .await
        .unwrap()
        .into_iter()
        .find(|e| e.kind == EVENT_TASK_DISPATCHED)
        .expect("clean task.dispatched");
    let failed_events = store
        .list_events(0, Some("task"), Some(&failed_task.id), 50)
        .await
        .unwrap();
    let attach_dispatch_ev = failed_events
        .iter()
        .find(|e| e.kind == EVENT_TASK_DISPATCHED)
        .expect("attached task.dispatched");
    let clean_keys: BTreeSet<&str> = clean_ev
        .payload
        .as_object()
        .unwrap()
        .keys()
        .map(String::as_str)
        .collect();
    let attach_keys: BTreeSet<&str> = attach_dispatch_ev
        .payload
        .as_object()
        .unwrap()
        .keys()
        .map(String::as_str)
        .collect();
    assert_eq!(
        attach_keys, clean_keys,
        "attached task.dispatched must have identical payload keys to clean dispatch"
    );

    let linked_ev = failed_events
        .iter()
        .find(|e| e.kind == EVENT_TASK_DISPATCH_ATTACHED)
        .expect("linked task.dispatch_attached");
    assert_eq!(linked_ev.event_id, attached.attach_event_id);
    assert_eq!(
        linked_ev.payload["dispatch_event_id"].as_str(),
        Some(attached.dispatch.event_id.as_str())
    );
    assert_eq!(linked_ev.payload["pane_id"], "w2:p1");
    assert_eq!(linked_ev.payload["fence_state"], "armed");
    assert_eq!(linked_ev.payload["fence_armed"], true);

    let failed_detail = store.task_detail(&failed_task.id, 10).await.unwrap();
    assert_eq!(failed_detail.status, "in_progress");
    assert_eq!(failed_detail.claim.claimed_by, "agy");
    assert_eq!(failed_detail.claim.fencing, 2);
    assert_eq!(
        failed_detail.latest_dispatch.as_ref().unwrap().pane_id,
        "w2:p1"
    );
    assert_eq!(
        store
            .task_verification_state(&failed_task.id)
            .await
            .unwrap()
            .context_digest,
        digest_before,
        "DISPATCH attach note must not alter evaluation_context_digest"
    );

    // 3. Bare manual claim (fencing 3) preserved verbatim on attach with unarmed fence.
    let manual_task = writer
        .create_task(&CreateTaskInput {
            title: "Manual bare claim recovery".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    for _ in 0..2 {
        let c = writer
            .claim_task(&ClaimTaskInput {
                task_id: manual_task.id.clone(),
                actor: "agy".to_string(),
                ttl_seconds: None,
                now: None,
            })
            .await
            .unwrap();
        writer
            .unclaim_task(&UnclaimTaskInput {
                task_id: manual_task.id.clone(),
                actor: "agy".to_string(),
                expected_fencing: Some(c.claim.fencing),
            })
            .await
            .unwrap();
    }
    let bare = writer
        .claim_task(&ClaimTaskInput {
            task_id: manual_task.id.clone(),
            actor: "agy".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(bare.claim.fencing, 3);
    let orig_expires = bare.claim.expires_at.clone();

    let manual_attached = writer
        .attach_dispatch(&RecordDispatchAttachInput {
            dispatch: RecordDispatchInput {
                task_id: manual_task.id.clone(),
                actor: "agy".to_string(),
                agent_name: manual_task.id.clone(),
                agent_kind: "agy".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w3".to_string(),
                pane_id: "w3:p1".to_string(),
                tab_id: Some("w3:t1".to_string()),
                worktree_path: "/data/worktrees/demo/manual".to_string(),
                branch: "tj/manual".to_string(),
                claim_fencing: 0,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            },
            ttl_seconds: None,
            fence: AttachFenceState::unarmed(
                Some(7777),
                "QUARTERMASTER_TASK could not be armed on already-running pane w3:p1: not set in agy pid 7777 environment",
            ),
        })
        .await
        .unwrap();
    assert!(!manual_attached.acquired_new_claim);
    assert_eq!(manual_attached.dispatch.claim_fencing, 3);
    assert_eq!(manual_attached.fence.status, AttachFenceStatus::Unarmed);
    assert!(!manual_attached.fence.armed);

    let manual_detail = store.task_detail(&manual_task.id, 10).await.unwrap();
    assert_eq!(manual_detail.claim.fencing, 3);
    assert_eq!(manual_detail.claim.expires_at, orig_expires);
    assert_eq!(
        manual_detail.latest_dispatch.as_ref().unwrap().pane_id,
        "w3:p1"
    );
    assert!(
        manual_detail.notes.is_empty(),
        "operational attach records must stay decoupled from qm.task_notes"
    );
    let manual_events = store
        .list_events(0, Some("task"), Some(&manual_task.id), 20)
        .await
        .unwrap();
    let manual_disp_ev = manual_events
        .iter()
        .find(|e| e.kind == EVENT_TASK_DISPATCH_ATTACHED)
        .expect("manual attach event");
    assert_eq!(manual_disp_ev.payload["fence_state"], "unarmed");
    assert!(manual_disp_ev.payload["fence_detail"]
        .as_str()
        .unwrap_or("")
        .contains("QUARTERMASTER_TASK could not be armed"));

    // 4. Conflicting pane or worktree owned by another active task refuses cleanly.
    let bystander = writer
        .create_task(&CreateTaskInput {
            title: "Bystander task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let pane_conflict = writer
        .attach_dispatch(&RecordDispatchAttachInput {
            dispatch: RecordDispatchInput {
                task_id: bystander.id.clone(),
                actor: "agy".to_string(),
                agent_name: bystander.id.clone(),
                agent_kind: "agy".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w2".to_string(),
                pane_id: "w2:p1".to_string(),
                tab_id: Some("w2:t1".to_string()),
                worktree_path: "/data/worktrees/demo/bystander".to_string(),
                branch: "tj/bystander".to_string(),
                claim_fencing: 0,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            },
            ttl_seconds: None,
            fence: AttachFenceState::unverified("unavailable"),
        })
        .await
        .unwrap_err();
    assert!(matches!(pane_conflict, StoreError::Conflict(_)));
    assert!(pane_conflict.to_string().contains(&failed_task.id));

    let wt_conflict = writer
        .attach_dispatch(&RecordDispatchAttachInput {
            dispatch: RecordDispatchInput {
                task_id: bystander.id.clone(),
                actor: "agy".to_string(),
                agent_name: bystander.id.clone(),
                agent_kind: "agy".to_string(),
                model: None,
                mode: DispatchMode::Work,
                workspace_id: "w9".to_string(),
                pane_id: "w9:p1".to_string(),
                tab_id: Some("w9:t1".to_string()),
                worktree_path: "/data/worktrees/demo/recover".to_string(),
                branch: "tj/bystander".to_string(),
                claim_fencing: 0,
                retries: Default::default(),
                session_token_hash: None,
                session_role: None,
                session_review_round: None,
                now: None,
            },
            ttl_seconds: None,
            fence: AttachFenceState::unverified("unavailable"),
        })
        .await
        .unwrap_err();
    assert!(matches!(wt_conflict, StoreError::Conflict(_)));
    assert!(wt_conflict.to_string().contains(&failed_task.id));

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&PHASE4_LOCK_KEY])
        .await;
}
