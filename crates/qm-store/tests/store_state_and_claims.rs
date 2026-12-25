use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_store::{
    clean_posix_path, AskQuestionInput, AttestCloseInput, AttestationInput, AttestedCriterionInput,
    ClaimTaskInput, ConnectConfig, CreateTaskInput, CriterionEvaluation, CriterionStatus,
    DispatchMode, DispatchRetrySummary, EscalationReason, EvaluationInput, FileClaimInput,
    LeaseAcquireInput, LeaseState, MessageKind, MessageState, OperatorCloseInput,
    RecordDispatchInput, ReleaseFileClaimInput, RequestReviewInput, ReviewLoopState,
    ReviewLoopStatus, ReviewVerdictInput, SendTellInput, SetHoldInput, Store, StoreError,
    TaskStatus, WriteStore, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, ROUTE_RESULT_OPERATOR_CLOSED,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const STATE_TEST_DB: &str = "quartermaster_v1_state_kernel_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const STATE_LOCK_KEY: i64 = 0x514d_5631_5354_4154;

struct StateTestHarness {
    store: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _driver: tokio::task::JoinHandle<()>,
}

async fn setup_state_db(test_name: &str) -> Option<StateTestHarness> {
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
        "state tests must never target the live socket"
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
            &[&STATE_TEST_DB],
        )
        .await
        .unwrap()
        .is_none()
    {
        pg.batch_execute(&format!("CREATE DATABASE \"{STATE_TEST_DB}\""))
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
    db_cfg.dbname(STATE_TEST_DB);
    db_cfg.user(&user);
    let (admin, conn) = db_cfg.connect(NoTls).await.unwrap();
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&STATE_LOCK_KEY])
        .await
        .unwrap();
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();

    let cfg = ConnectConfig::new(host, STATE_TEST_DB, user);
    let writer = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    writer.migrate().await.unwrap();
    let store = Store::connect(cfg).await.unwrap();
    Some(StateTestHarness {
        store,
        writer,
        admin,
        _driver: driver,
    })
}

#[tokio::test]
async fn create_task_with_claimed_by_starts_in_progress_and_unclaimed_starts_open() {
    let Some(h) =
        setup_state_db("create_task_with_claimed_by_starts_in_progress_and_unclaimed_starts_open")
            .await
    else {
        return;
    };

    let unclaimed = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Unclaimed task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(unclaimed.status, TaskStatus::Open);
    assert_eq!(unclaimed.claim.claimed_by, "");
    assert_eq!(unclaimed.claim.fencing, 0);

    let claimed = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Initially claimed task".to_string(),
            claimed_by: Some("claude".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(
        claimed.status,
        TaskStatus::InProgress,
        "tasks created with claimed_by must start in_progress (never open + claimed)"
    );
    assert_eq!(claimed.claim.claimed_by, "claude");
    assert_eq!(claimed.claim.fencing, 1);

    let ready_ids: Vec<String> = h
        .store
        .list_ready_tasks(50)
        .await
        .unwrap()
        .into_iter()
        .map(|t| t.id)
        .collect();
    assert!(ready_ids.contains(&unclaimed.id));
    assert!(!ready_ids.contains(&claimed.id));
}

#[tokio::test]
async fn close_by_operator_enforces_all_cross_entity_cleanup_invariants() {
    let Some(h) =
        setup_state_db("close_by_operator_enforces_all_cross_entity_cleanup_invariants").await
    else {
        return;
    };

    let sender = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Sibling sender".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task with full active state".to_string(),
            acceptance_criteria: "- Done cleanly".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 1. Claim twice (bump fencing to 2) + set hold + record active dispatch.
    let _ = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-a".to_string(),
            ttl_seconds: Some(600),
            now: None,
        })
        .await
        .unwrap();
    let _ = h
        .writer
        .unclaim_task(&qm_store::UnclaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-a".to_string(),
            expected_fencing: Some(1),
        })
        .await
        .unwrap();
    let claimed = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-b".to_string(),
            ttl_seconds: Some(600),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(claimed.claim.fencing, 2);

    let _ = h
        .writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task.id.clone(),
            actor: "worker-b".to_string(),
            agent_name: task.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/tmp/wt-op-close".to_string(),
            branch: "tj/op-close".to_string(),
            claim_fencing: 2,
            retries: DispatchRetrySummary::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();
    let _ = h
        .writer
        .set_hold(&SetHoldInput {
            task_id: task.id.clone(),
            reason: "waiting on review".to_string(),
            by_actor: "tj".to_string(),
            until: None,
            now: None,
        })
        .await
        .unwrap();

    // 2. Open a pending review round on the task.
    let _ = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: task.id.clone(),
            head_sha: "b".repeat(40),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    // 3. Add open direct messages (question + tell) addressed to the task.
    let q_msg = h
        .writer
        .ask_question(&AskQuestionInput {
            to_task_id: task.id.clone(),
            from_task_id: Some(sender.id.clone()),
            from_actor: "sender".to_string(),
            question: "Still needed?".to_string(),
            default_action: "Skip it".to_string(),
            within_seconds: Some(3600),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let tell_msg = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: task.id.clone(),
            from_task_id: Some(sender.id.clone()),
            from_actor: "sender".to_string(),
            body: "FYI update".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();

    // 4. Acquire a regular resource lease AND a file_claim lease held by the task.
    let reg_lease = h
        .writer
        .acquire_lease(&LeaseAcquireInput {
            resource: "deploy:staging".to_string(),
            task_id: task.id.clone(),
            ttl_seconds: Some(1800),
            purpose: Some("staging rollout".to_string()),
            key: None,
            actor: "worker-b".to_string(),
            now: None,
        })
        .await
        .unwrap();
    let file_claim = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: task.id.clone(),
            path: "crates/qm-core/src/state.rs".to_string(),
            why: "editing state kernel".to_string(),
            ttl_seconds: Some(1800),
            actor: "worker-b".to_string(),
            now: None,
        })
        .await
        .unwrap();

    // 5. Close directly via close_by_operator.
    let closed = h
        .writer
        .close_by_operator(&OperatorCloseInput {
            task_id: task.id.clone(),
            actor: "tj".to_string(),
            reason: "superseded by sprint 2".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(closed.closed);
    assert_eq!(closed.status, TaskStatus::Closed);

    // 6. Verify every cross-entity invariant!
    let detail = h.store.task_detail(&task.id, 20).await.unwrap();
    assert_eq!(detail.status, TaskStatus::Closed);
    assert!(
        detail.claim.claimed_by.is_empty() && detail.claim.claimed_at.is_none(),
        "close_by_operator must clear claim holder & timestamps"
    );
    assert_eq!(
        detail.claim.fencing, 2,
        "claim_fencing must remain monotonic after close"
    );
    assert!(
        detail.hold.is_none(),
        "close_by_operator must clear active hold"
    );

    // Review loop & round closed cleanly.
    let rl = h
        .store
        .review_loop(&task.id)
        .await
        .unwrap()
        .expect("review loop exists");
    assert_eq!(rl.state, ReviewLoopStatus::CanMerge);
    assert!(rl.escalation_reason.is_none());
    assert!(rl.escalated_why.is_empty());
    assert_eq!(rl.rounds[0].route_result, ROUTE_RESULT_OPERATOR_CLOSED);

    // Open messages settled cleanly.
    let q_after = h.store.get_message(&q_msg.id).await.unwrap();
    assert_eq!(q_after.state, MessageState::Defaulted);
    let tell_after = h.store.get_message(&tell_msg.id).await.unwrap();
    assert_eq!(tell_after.state, MessageState::Withdrawn);

    // Regular lease and file_claim lease + message released/withdrawn cleanly.
    let reg_after = h.store.show_lease(&reg_lease.lease.resource).await.unwrap();
    assert_eq!(reg_after.state, LeaseState::Released);
    let fc_lease_after = h
        .store
        .show_lease(&file_claim.lease.lease.resource)
        .await
        .unwrap();
    assert_eq!(fc_lease_after.state, LeaseState::Released);
    let fc_msg_after = h.store.get_message(&file_claim.message.id).await.unwrap();
    assert_eq!(fc_msg_after.state, MessageState::Withdrawn);

    // Projection parity holds!
    let parity = h.store.verify_projections().await.unwrap();
    assert!(parity.ok, "projection parity failed: {parity:?}");
}

#[tokio::test]
async fn escalation_reason_replaces_magic_string_prose_coupling() {
    let Some(h) = setup_state_db("escalation_reason_replaces_magic_string_prose_coupling").await
    else {
        return;
    };

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task awaiting attestation".to_string(),
            acceptance_criteria: "- Verified against prod endpoint".to_string(),
            labels: vec!["schedule:nightly".to_string()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let _ = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-1".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();

    let sha = "c".repeat(40);
    let _ = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: task.id.clone(),
            head_sha: sha.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:claude:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let _ = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task.id.clone(),
            actor: "reviewer:claude:r1".to_string(),
            head_sha: Some(sha),
            summary: "cannot reach prod from sandbox".to_string(),
            later_items: Vec::new(),
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Verified against prod endpoint".to_string(),
                    status: CriterionStatus::Blocked,
                    evidence: String::new(),
                    source: String::new(),
                    blocked_by: "no prod creds in sandbox".to_string(),
                }],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let lp = h.store.review_loop(&task.id).await.unwrap().unwrap();
    assert_eq!(lp.state, ReviewLoopStatus::Escalated);
    assert_eq!(
        lp.escalation_reason,
        Some(EscalationReason::AwaitingAttestation)
    );
    assert_eq!(
        lp.typed_state(),
        ReviewLoopState::Escalated {
            round: 1,
            reason: EscalationReason::AwaitingAttestation,
        }
    );

    // Mutate the human-readable `escalated_why` prose directly in Postgres.
    // Every state-machine path MUST still recognize awaiting_attestation via
    // the structured `escalation_reason` column!
    h.admin
        .execute(
            "UPDATE qm.review_loops SET escalated_why = 'custom operator wording' WHERE task_id = $1",
            &[&task.id],
        )
        .await
        .unwrap();

    let summaries = h.store.list_review_loops(false).await.unwrap();
    let summary = summaries.iter().find(|s| s.task_id == task.id).unwrap();
    assert!(
        summary.awaiting_attestation,
        "list_review_loops must use escalation_reason, not prose escalated_why"
    );
    assert_eq!(
        summary.escalation_reason,
        Some(EscalationReason::AwaitingAttestation)
    );

    let catchup = h.store.catchup().await.unwrap();
    assert!(
        catchup
            .stuck_scheduled_tasks
            .iter()
            .any(|s| s.task_id == task.id && s.reason_code == "awaiting_attestation"),
        "scheduled stuck fallback must use escalation_reason, not prose escalated_why"
    );

    // Attest close MUST still synchronize the escalated review loop to can_merge!
    let attested = h
        .writer
        .attest_close(&AttestCloseInput {
            task_id: task.id.clone(),
            actor: "tj".to_string(),
            reason: "verified manually in prod".to_string(),
            attestation: AttestationInput {
                criteria: vec![AttestedCriterionInput {
                    criterion: "Verified against prod endpoint".to_string(),
                    evidence: "200 OK from prod healthcheck".to_string(),
                    source: "manual curl".to_string(),
                }],
            },
            caller_worker_task: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(attested.closed);

    let lp_after = h.store.review_loop(&task.id).await.unwrap().unwrap();
    assert_eq!(lp_after.state, ReviewLoopStatus::CanMerge);
    assert!(lp_after.escalation_reason.is_none());
    assert!(lp_after.escalated_why.is_empty());
}

#[tokio::test]
async fn migration_0004_enforces_message_kind_state_and_escalation_constraints() {
    let Some(h) =
        setup_state_db("migration_0004_enforces_message_kind_state_and_escalation_constraints")
            .await
    else {
        return;
    };

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Constraint test task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Illegal: tell in `answered` or `granted` state must fail DB CHECK.
    let bad_tell = h
        .admin
        .execute(
            "INSERT INTO qm.messages (id, kind, state, to_task_id, body, answered_at) \
             VALUES ('msg-111111111111', 'tell', 'answered', $1, 'nope', now())",
            &[&task.id],
        )
        .await;
    assert!(bad_tell.is_err(), "tell in answered state must be rejected");

    // Illegal: file_claim in `open` state must fail DB CHECK.
    let bad_claim = h
        .admin
        .execute(
            "INSERT INTO qm.messages (id, kind, state, to_task_id, body) \
             VALUES ('msg-222222222222', 'file_claim', 'open', $1, 'nope')",
            &[&task.id],
        )
        .await;
    assert!(
        bad_claim.is_err(),
        "file_claim in open state must be rejected"
    );

    // Illegal: escalated review_loop with empty escalation_reason must fail DB CHECK.
    let bad_loop = h
        .admin
        .execute(
            "INSERT INTO qm.review_loops (task_id, state, escalation_reason) \
             VALUES ($1, 'escalated', '')",
            &[&task.id],
        )
        .await;
    assert!(
        bad_loop.is_err(),
        "escalated review_loop without escalation_reason must be rejected"
    );
}

#[tokio::test]
async fn claim_file_and_release_file_claim_are_strictly_single_transaction_atomic() {
    let Some(h) =
        setup_state_db("claim_file_and_release_file_claim_are_strictly_single_transaction_atomic")
            .await
    else {
        return;
    };

    let t1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "File claim task 1".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let t2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "File claim task 2".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 1. Inject a BEFORE INSERT trigger on qm.messages that fails for a
    //    specific sentinel path — proving that when message insertion fails,
    //    `claim_file` rolls back the lease acquisition in the SAME transaction!
    h.admin
        .batch_execute(
            "CREATE OR REPLACE FUNCTION qm.test_fail_sentinel_msg() RETURNS TRIGGER \
             LANGUAGE plpgsql AS $$ \
             BEGIN \
                 IF NEW.body LIKE '%rollback-insert-sentinel%' THEN \
                     RAISE EXCEPTION 'injected message insert failure'; \
                 END IF; \
                 IF TG_OP = 'UPDATE' AND OLD.body LIKE '%rollback-release-sentinel%' \
                    AND NEW.state = 'withdrawn' THEN \
                     RAISE EXCEPTION 'injected message withdraw failure'; \
                 END IF; \
                 RETURN NEW; \
             END; \
             $$; \
             CREATE TRIGGER trg_test_fail_sentinel_msg \
                 BEFORE INSERT OR UPDATE ON qm.messages \
                 FOR EACH ROW EXECUTE FUNCTION qm.test_fail_sentinel_msg();",
        )
        .await
        .unwrap();

    let failed_claim = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: t1.id.clone(),
            path: "src/rollback-insert-sentinel.rs".to_string(),
            why: "testing single-tx rollback".to_string(),
            ttl_seconds: Some(1200),
            actor: "worker-1".to_string(),
            now: None,
        })
        .await;
    assert!(
        failed_claim.is_err(),
        "injected failure must fail claim_file"
    );

    // ZERO orphan leases and ZERO lease.acquired events may exist!
    let leases = h.store.list_leases().await.unwrap();
    assert!(
        leases.is_empty(),
        "claim_file rollback must leave ZERO orphan leases, found: {leases:?}"
    );
    let lease_events = h
        .store
        .list_events(0, Some("lease"), None, 50)
        .await
        .unwrap();
    assert!(
        lease_events.is_empty(),
        "claim_file rollback must leave ZERO lease events, found: {lease_events:?}"
    );

    // 2. Claim a file whose withdraw will fail via trigger -> proving that
    //    when withdrawing the file_claim message fails, `release_file_claim`
    //    rolls back the lease release in the SAME transaction!
    let claimed = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: t1.id.clone(),
            path: "src/rollback-release-sentinel.rs".to_string(),
            why: "testing release rollback".to_string(),
            ttl_seconds: Some(1200),
            actor: "worker-1".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(claimed.message.kind, MessageKind::FileClaim);
    assert_eq!(claimed.message.state, MessageState::Granted);
    assert_eq!(claimed.lease.lease.state, LeaseState::Held);

    let failed_release = h
        .writer
        .release_file_claim(&ReleaseFileClaimInput {
            target: claimed.message.id.clone(),
            task_id: t1.id.clone(),
            actor: "worker-1".to_string(),
            now: None,
        })
        .await;
    assert!(
        failed_release.is_err(),
        "injected withdraw failure must fail release_file_claim"
    );

    // Lease MUST still be `held` (not split-brain `released`!) and message still `granted`.
    let lease_after = h
        .store
        .show_lease(&claimed.lease.lease.resource)
        .await
        .unwrap();
    assert_eq!(
        lease_after.state,
        LeaseState::Held,
        "release_file_claim rollback must keep lease held"
    );
    let msg_after = h.store.get_message(&claimed.message.id).await.unwrap();
    assert_eq!(msg_after.state, MessageState::Granted);

    // Drop the test trigger and verify normal claim -> conflict -> release -> re-claim works!
    h.admin
        .batch_execute(
            "DROP TRIGGER trg_test_fail_sentinel_msg ON qm.messages; \
             DROP FUNCTION qm.test_fail_sentinel_msg();",
        )
        .await
        .unwrap();

    // Contention from t2 fails cleanly with LeaseHeld and leaves zero t2 messages.
    let now = UNIX_EPOCH + Duration::from_secs(1_750_000_000);
    let conflict = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: t2.id.clone(),
            path: "src/rollback-release-sentinel.rs".to_string(),
            why: "competing claim".to_string(),
            ttl_seconds: Some(600),
            actor: "worker-2".to_string(),
            now: Some(SystemTime::now()),
        })
        .await;
    assert!(matches!(conflict, Err(StoreError::LeaseHeld(_))));

    let released = h
        .writer
        .release_file_claim(&ReleaseFileClaimInput {
            target: "src/rollback-release-sentinel.rs".to_string(),
            task_id: t1.id.clone(),
            actor: "worker-1".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(released.message.state, MessageState::Withdrawn);
    assert_eq!(released.lease.lease.state, LeaseState::Released);

    // Now t2 can claim the file cleanly with incremented fencing!
    let reclaimed = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: t2.id.clone(),
            path: "src/rollback-release-sentinel.rs".to_string(),
            why: "taking over after release".to_string(),
            ttl_seconds: Some(600),
            actor: "worker-2".to_string(),
            now: Some(now),
        })
        .await
        .unwrap();
    assert_eq!(reclaimed.lease.lease.fencing, 2);
    assert_eq!(reclaimed.message.state, MessageState::Granted);
}
