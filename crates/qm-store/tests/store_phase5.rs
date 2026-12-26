use std::time::{Duration, UNIX_EPOCH};

use qm_store::{
    clean_posix_path, sha256_hex, AnswerMessageInput, AskQuestionInput, AttestCloseInput,
    AttestationInput, AttestedCriterionInput, BroadcastInput, ClaimTaskInput, CloseOutcome,
    ConnectConfig, CreateTaskInput, CriterionEvaluation, CriterionStatus, DispatchMode,
    EvaluateCloseInput, EvaluationInput, FileClaimInput, HandoffInput, InterfaceProposalInput,
    PickupHandoffInput, RecordDispatchInput, RecordScheduleRunInput, ReleaseFileClaimInput,
    RequestReviewInput, RequestReviewOutcome, ReviewAskInput, ReviewVerdictInput,
    ScheduleTaskCreation, SendTellInput, Store, StoreError, WriteStore, CURRENT_SCHEMA_VERSION,
    DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, ESCALATION_AWAITING_ATTESTATION, MIGRATIONS,
    MSG_KIND_REVIEW_QUESTION, MSG_STATE_ACKNOWLEDGED, MSG_STATE_ANSWERED, MSG_STATE_DEFAULTED,
    MSG_STATE_EXPIRED, MSG_STATE_OPEN, MSG_STATE_PICKED_UP, MSG_STATE_WITHDRAWN,
    REVIEW_STATE_CAN_MERGE, REVIEW_STATE_CHANGES_REQUESTED, REVIEW_STATE_ESCALATED,
    REVIEW_STATE_PENDING, REVIEW_VERDICT_CANNOT_MERGE, REVIEW_VERDICT_CAN_MERGE,
    ROUTE_RESULT_ATTESTED_CLOSED, ROUTE_RESULT_AWAITING_ATTESTATION,
    ROUTE_RESULT_CHANGES_REQUESTED, ROUTE_RESULT_ESCALATED_MAX_ROUNDS,
    ROUTE_RESULT_VERIFIED_CLOSED, SCHEDULE_OUTCOME_DISPATCHED, SCHEDULE_OUTCOME_SKIPPED_ACTIVE,
};
use serde_json::json;
use tokio_postgres::{Config as PgConfig, NoTls};

const PHASE5_TEST_DB: &str = "quartermaster_v1_phase5_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const PHASE5_LOCK_KEY: i64 = 0x514d_5631_5048_3554;

struct Phase5Harness {
    store: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    cfg: ConnectConfig,
    _driver: tokio::task::JoinHandle<()>,
}

fn scratch_socket_or_skip(test_name: &str) -> Option<(String, String)> {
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
        "phase5 store tests must never target the live socket"
    );
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    Some((host, user))
}

async fn setup_phase5_db(test_name: &str) -> Option<Phase5Harness> {
    let (host, user) = scratch_socket_or_skip(test_name)?;
    assert_ne!(PHASE5_TEST_DB, DEFAULT_PG_DB);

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
            &[&PHASE5_TEST_DB],
        )
        .await
        .unwrap()
        .is_none()
    {
        pg.batch_execute(&format!("CREATE DATABASE \"{PHASE5_TEST_DB}\""))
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
    db_cfg.dbname(PHASE5_TEST_DB);
    db_cfg.user(&user);
    let (admin, conn) = db_cfg.connect(NoTls).await.unwrap();
    let driver = tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&PHASE5_LOCK_KEY])
        .await
        .unwrap();
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();

    let cfg = ConnectConfig::new(host, PHASE5_TEST_DB, user);
    let writer = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    let status = writer.migrate().await.unwrap();
    assert_eq!(
        status.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);

    let store = Store::connect(cfg.clone()).await.unwrap();
    Some(Phase5Harness {
        store,
        writer,
        admin,
        cfg,
        _driver: driver,
    })
}

fn passed(criterion: &str) -> CriterionEvaluation {
    CriterionEvaluation {
        criterion: criterion.to_string(),
        status: CriterionStatus::Passed,
        evidence: "observed passing output".to_string(),
        source: "cargo test".to_string(),
        blocked_by: String::new(),
    }
}

fn failed(criterion: &str, why: &str) -> CriterionEvaluation {
    CriterionEvaluation {
        criterion: criterion.to_string(),
        status: CriterionStatus::Failed,
        evidence: why.to_string(),
        source: "diff inspection".to_string(),
        blocked_by: String::new(),
    }
}

fn blocked(criterion: &str, blocked_by: &str) -> CriterionEvaluation {
    CriterionEvaluation {
        criterion: criterion.to_string(),
        status: CriterionStatus::Blocked,
        evidence: String::new(),
        source: String::new(),
        blocked_by: blocked_by.to_string(),
    }
}

#[tokio::test]
async fn migration_0001_upgrades_cleanly_to_0002_with_checksums() {
    let Some(h) = setup_phase5_db("migration_0001_upgrades_cleanly_to_0002_with_checksums").await
    else {
        return;
    };

    // Reset schema and manually apply ONLY migration 0001 to simulate an existing v1 store.
    h.admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
        .await
        .unwrap();
    let m1 = &MIGRATIONS[0];
    let checksum1 = sha256_hex(m1.sql.as_bytes());
    h.admin.batch_execute(m1.sql).await.unwrap();
    h.admin
        .execute(
            "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)",
            &[&m1.version, &m1.name, &checksum1],
        )
        .await
        .unwrap();

    // Normal read-only connect must refuse v1 when expected is v2.
    let err = Store::connect(h.cfg.clone()).await.err().unwrap();
    assert!(matches!(
        err,
        StoreError::UnsupportedSchema {
            found: 1,
            expected: CURRENT_SCHEMA_VERSION,
            ..
        }
    ));

    // Unchecked doctor read path still reads table_counts cleanly on v1 without qm.messages.
    let unchecked = Store::connect_unchecked(h.cfg.clone()).await.unwrap();
    let v1_counts = unchecked.table_counts().await.unwrap();
    assert_eq!(v1_counts.messages, 0);

    // Running migrate validates 0001 checksum and applies 0002..=0005 idempotently.
    let upgraded = h.writer.migrate().await.unwrap();
    assert_eq!(
        upgraded.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(upgraded.max_version, CURRENT_SCHEMA_VERSION);
    let again = h.writer.migrate().await.unwrap();
    assert_eq!(
        again.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );

    // Store::connect now succeeds and counts messages cleanly.
    let ro = Store::connect(h.cfg.clone()).await.unwrap();
    assert_eq!(ro.table_counts().await.unwrap().messages, 0);
}

#[tokio::test]
async fn sibling_messaging_tell_question_lazy_default_broadcast_claim_handoff_and_prime() {
    let Some(h) = setup_phase5_db(
        "sibling_messaging_tell_question_lazy_default_broadcast_claim_handoff_and_prime",
    )
    .await
    else {
        return;
    };

    let plan = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Plan parent".to_string(),
            repo: Some("app".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let child_a = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Child A".to_string(),
            parent: Some(plan.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let child_b = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Child B".to_string(),
            parent: Some(plan.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let grandchild = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Grandchild".to_string(),
            parent: Some(child_b.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 1. Direct tell -> surfaces in prime -> disappears after ack.
    let tell = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: child_b.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            body: "Schema changed on api/v2".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(tell.effective_state, MSG_STATE_OPEN);
    let prime_b = h
        .store
        .task_prime_data(&child_b.id, 10, Some(&child_b.id))
        .await
        .unwrap();
    assert_eq!(prime_b.siblings.pending_tells.len(), 1);
    assert_eq!(prime_b.siblings.pending_tells[0].id, tell.id);

    let acked = h
        .writer
        .ack_message(&tell.id, "worker-b", None)
        .await
        .unwrap();
    assert_eq!(acked.state, MSG_STATE_ACKNOWLEDGED);
    let prime_b2 = h
        .store
        .task_prime_data(&child_b.id, 10, Some(&child_b.id))
        .await
        .unwrap();
    assert!(prime_b2.siblings.pending_tells.is_empty());

    // 2. Question with mandatory default + in-time answer.
    let q_ok = h
        .writer
        .ask_question(&AskQuestionInput {
            to_task_id: child_b.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            question: "Should timeout be 30s or 60s?".to_string(),
            default_action: "I'll use 30s".to_string(),
            within_seconds: Some(1800),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let prime_b_q = h
        .store
        .task_prime_data(&child_b.id, 10, Some(&child_b.id))
        .await
        .unwrap();
    assert_eq!(prime_b_q.siblings.open_questions.len(), 1);
    assert_eq!(prime_b_q.siblings.open_questions[0].id, q_ok.id);

    let answered = h
        .writer
        .answer_message(&AnswerMessageInput {
            message_id: q_ok.id.clone(),
            actor: "worker-b".to_string(),
            answer: "Use 60s for slow retries.".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(answered.state, MSG_STATE_ANSWERED);
    assert_eq!(answered.answer_body, "Use 60s for slow retries.");
    // Second answer refused.
    let dup_ans = h
        .writer
        .answer_message(&AnswerMessageInput {
            message_id: q_ok.id.clone(),
            actor: "worker-b".to_string(),
            answer: "Actually 45s".to_string(),
            urgent: false,
            now: None,
        })
        .await;
    assert!(matches!(dup_ans, Err(StoreError::Conflict(_))));
    // Asker sees the answered question on next prime!
    let prime_a = h
        .store
        .task_prime_data(&child_a.id, 10, Some(&child_a.id))
        .await
        .unwrap();
    assert!(prime_a
        .siblings
        .question_outcomes
        .iter()
        .any(|m| m.id == q_ok.id && m.effective_state == MSG_STATE_ANSWERED));

    // 3. Lazy deadline settlement (NO timer/daemon):
    //    Create a question whose deadline is already in the past.
    let past = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
    let q_late = h
        .writer
        .ask_question(&AskQuestionInput {
            to_task_id: child_b.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            question: "Keep legacy header?".to_string(),
            default_action: "I'll drop the legacy header".to_string(),
            within_seconds: Some(60),
            urgent: false,
            now: Some(past),
        })
        .await
        .unwrap();
    assert_eq!(q_late.state, MSG_STATE_OPEN);

    // Read-only Store::get_message immediately projects `defaulted` lazily without mutating DB.
    let read_proj = h.store.get_message(&q_late.id).await.unwrap();
    assert_eq!(read_proj.state, MSG_STATE_OPEN);
    assert_eq!(read_proj.effective_state, MSG_STATE_DEFAULTED);
    assert!(read_proj.lazily_settled);

    // Answering after deadline materializes `defaulted` (default wins!) and records LATE answer once.
    let late_ans = h
        .writer
        .answer_message(&AnswerMessageInput {
            message_id: q_late.id.clone(),
            actor: "worker-b".to_string(),
            answer: "Late note: keep it for v1 clients".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(late_ans.state, MSG_STATE_DEFAULTED);
    assert_eq!(late_ans.effective_state, MSG_STATE_DEFAULTED);
    assert!(late_ans.answer_body.is_empty());
    assert_eq!(
        late_ans.late_answer_body,
        "Late note: keep it for v1 clients"
    );
    // Second late answer refused.
    assert!(matches!(
        h.writer
            .answer_message(&AnswerMessageInput {
                message_id: q_late.id.clone(),
                actor: "worker-b".to_string(),
                answer: "second late".to_string(),
                urgent: false,
                now: None,
            })
            .await,
        Err(StoreError::Conflict(_))
    ));

    // 4. Lightweight interface proposal (turn-latency store record).
    let prop = h
        .writer
        .propose_interface(&InterfaceProposalInput {
            to_task_id: child_b.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            proposal: "Return Result<Page, ApiError>".to_string(),
            location: "crates/api/src/page.rs".to_string(),
            default_action: "I'll ship Result<Page, ApiError>".to_string(),
            within_seconds: Some(1200),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(prop.metadata["location"], "crates/api/src/page.rs");

    // 5. Plan broadcast reaches child AND grandchild via ancestor walk, writes plan note, and withdraws cleanly.
    let bc = h
        .writer
        .send_broadcast(&BroadcastInput {
            plan_task_id: plan.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "All services must pin API version header v2".to_string(),
            ttl_seconds: Some(3600),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let plan_notes = h.store.list_notes(&plan.id).await.unwrap();
    assert!(plan_notes
        .iter()
        .any(|n| n.body.contains("BROADCAST") && n.body.contains(&bc.id)));
    let prime_gc = h
        .store
        .task_prime_data(&grandchild.id, 10, Some(&grandchild.id))
        .await
        .unwrap();
    assert!(prime_gc
        .siblings
        .active_broadcasts
        .iter()
        .any(|m| m.id == bc.id));

    let withdrawn = h.writer.withdraw_message(&bc.id, "tj", None).await.unwrap();
    assert_eq!(withdrawn.state, MSG_STATE_WITHDRAWN);
    let prime_gc2 = h
        .store
        .task_prime_data(&grandchild.id, 10, Some(&grandchild.id))
        .await
        .unwrap();
    assert!(prime_gc2.siblings.active_broadcasts.is_empty());

    // 6. File claims ride qm.leases with monotonic fencing & sibling visibility at prime.
    let fc1 = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: child_a.id.clone(),
            path: "./crates/api//src/lib.rs".to_string(),
            why: "editing response envelope".to_string(),
            ttl_seconds: Some(3600),
            actor: "worker-a".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(fc1.path, "crates/api/src/lib.rs");
    assert!(fc1.lease.lease.resource.starts_with("file:"));
    assert_eq!(fc1.lease.lease.fencing, 1);

    // Sibling claiming the same normalized path is refused with LeaseHeld.
    let conflict = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: child_b.id.clone(),
            path: "crates/api/src/lib.rs".to_string(),
            why: "also want it".to_string(),
            ttl_seconds: Some(3600),
            actor: "worker-b".to_string(),
            now: None,
        })
        .await;
    assert!(matches!(conflict, Err(StoreError::LeaseHeld(_))));

    // Sibling sees active file claim in prime!
    let prime_b_fc = h
        .store
        .task_prime_data(&child_b.id, 10, Some(&child_b.id))
        .await
        .unwrap();
    assert!(prime_b_fc
        .siblings
        .active_file_claims
        .iter()
        .any(|c| c.path == "crates/api/src/lib.rs" && c.holder_task_id == child_a.id));

    // Releasing the claim frees the underlying lease so sibling acquires at fencing 2.
    let rel = h
        .writer
        .release_file_claim(&ReleaseFileClaimInput {
            target: "crates/api/src/lib.rs".to_string(),
            task_id: child_a.id.clone(),
            actor: "worker-a".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(rel.message.state, MSG_STATE_WITHDRAWN);
    let fc2 = h
        .writer
        .claim_file(&FileClaimInput {
            task_id: child_b.id.clone(),
            path: "crates/api/src/lib.rs".to_string(),
            why: "now my turn".to_string(),
            ttl_seconds: Some(3600),
            actor: "worker-b".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(fc2.lease.lease.fencing, 2);

    // 7. Partial-work handoff (overdue unclaimed stays pickup-able and surfaces in catchup + prime).
    let ho = h
        .writer
        .create_handoff(&HandoffInput {
            to_task_id: plan.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            summary: "Retry backoff half-wired".to_string(),
            proven: "unit tests pass locally".to_string(),
            unproven: "integration timeout untested".to_string(),
            stopped_at: "client.rs:142".to_string(),
            branch: Some("tj/retry-wip".to_string()),
            head_sha: Some("1".repeat(40)),
            worktree_path: Some("/tmp/wt-retry".to_string()),
            checkpoint: None,
            within_seconds: Some(60),
            urgent: false,
            now: Some(past),
        })
        .await
        .unwrap();

    // Catchup surfaces overdue unclaimed handoff lazily.
    let cu = h.store.catchup().await.unwrap();
    assert!(cu
        .overdue_handoffs
        .iter()
        .any(|m| m.id == ho.id && m.effective_state == MSG_STATE_EXPIRED));
    // Grandchild sees the plan handoff in prime even after expiry!
    let prime_gc_ho = h
        .store
        .task_prime_data(&grandchild.id, 10, Some(&grandchild.id))
        .await
        .unwrap();
    assert!(prime_gc_ho
        .siblings
        .pending_handoffs
        .iter()
        .any(|m| m.id == ho.id));

    // Explicitly settle overdue messages lazily via settle_messages, then STILL pick up the expired handoff.
    let settled = h
        .writer
        .settle_messages(Some(&plan.id), None)
        .await
        .unwrap();
    assert!(settled.expired_ids.contains(&ho.id));
    let picked = h
        .writer
        .pickup_handoff(&PickupHandoffInput {
            message_id: ho.id.clone(),
            task_id: child_b.id.clone(),
            actor: "worker-b".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(picked.state, MSG_STATE_PICKED_UP);
    assert_eq!(
        picked.picked_up_by_task.as_deref(),
        Some(child_b.id.as_str())
    );
    // Second pickup refused.
    assert!(matches!(
        h.writer
            .pickup_handoff(&PickupHandoffInput {
                message_id: ho.id.clone(),
                task_id: grandchild.id.clone(),
                actor: "worker-c".to_string(),
                now: None,
            })
            .await,
        Err(StoreError::Conflict(_))
    ));

    // 8. Folded sibling activity digest in prime (FINDING: note + status change to blocked).
    h.writer
        .add_note(
            &child_a.id,
            "worker-a",
            "FINDING: upstream endpoint returns 429 without Retry-After",
        )
        .await
        .unwrap();
    h.writer
        .set_status(&child_a.id, "blocked", "worker-a")
        .await
        .unwrap();
    let prime_b_act = h
        .store
        .task_prime_data(&child_b.id, 10, Some(&child_b.id))
        .await
        .unwrap();
    assert!(prime_b_act
        .siblings
        .sibling_activity
        .iter()
        .any(|a| a.task_id == child_a.id && a.summary.contains("FINDING:")));
    assert!(prime_b_act
        .siblings
        .sibling_activity
        .iter()
        .any(|a| a.task_id == child_a.id && a.summary.contains("blocked")));
}

#[tokio::test]
async fn review_loop_self_review_refusal_reviewer_ask_findings_attestation_and_verified_close() {
    let Some(h) = setup_phase5_db(
        "review_loop_self_review_refusal_reviewer_ask_findings_attestation_and_verified_close",
    )
    .await
    else {
        return;
    };

    // Task 1: full multi-round loop with self-review refusal, reviewer-ask, failure -> feedback, then verified close.
    let t1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Implement retry budget".to_string(),
            acceptance_criteria: "- Retries cap at 3\n- Tests pass".to_string(),
            repo: Some("app".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Claim and record work dispatch under worker actor "claude".
    let claimed = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();
    h.writer
        .record_dispatch(&RecordDispatchInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            agent_name: t1.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: None,
            worktree_path: "/tmp/wt1".to_string(),
            branch: "tj/retry".to_string(),
            claim_fencing: claimed.claim.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    let sha1 = "1".repeat(40);
    let sha2 = "2".repeat(40);

    // Self-review MUST be refused on request_review_round AND direct evaluate_close!
    assert!(matches!(
        h.writer
            .request_review_round(&RequestReviewInput {
                task_id: t1.id.clone(),
                head_sha: sha1.clone(),
                pr_url: String::new(),
                reviewer_role: "reviewer".to_string(),
                reviewer_actor: "claude".to_string(),
                requested_by: "tj".to_string(),
                max_rounds: Some(2),
                reset: false,
                session_token: None,
                now: None,
            })
            .await,
        Err(StoreError::NotAuthorized(_))
    ));
    assert!(matches!(
        h.writer
            .evaluate_close(&EvaluateCloseInput {
                task_id: t1.id.clone(),
                actor: "CLAUDE".to_string(),
                reason: "self-approve attempt".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![passed("Retries cap at 3"), passed("Tests pass")],
                    weak: None,
                },
                session_token: None,
                now: None,
            })
            .await,
        Err(StoreError::NotAuthorized(_))
    ));

    // Fresh reviewer opens round 1 (preserving worker's claim!).
    let r1 = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: t1.id.clone(),
            head_sha: sha1.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(2),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(r1.outcome, RequestReviewOutcome::Created);
    assert_eq!(r1.round.round, 1);
    assert_eq!(r1.loop_state.state, REVIEW_STATE_PENDING);
    assert_eq!(
        h.store
            .task_detail(&t1.id, 0)
            .await
            .unwrap()
            .claim
            .claimed_by,
        "claude",
        "review request must never clear worker claim"
    );

    // Same SHA while pending is idempotent (ReusedPending).
    let r1_again = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: t1.id.clone(),
            head_sha: sha1.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(2),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(r1_again.outcome, RequestReviewOutcome::ReusedPending);

    // Reviewer asks one question before flagging via Part 3 message store (self-review refused).
    assert!(matches!(
        h.writer
            .ask_review_question(&ReviewAskInput {
                task_id: t1.id.clone(),
                reviewer_actor: "claude".to_string(),
                question: "self ask".to_string(),
                flagging: "something".to_string(),
                default_action: None,
                within_seconds: None,
                session_token: None,
                now: None,
            })
            .await,
        Err(StoreError::NotAuthorized(_))
    ));

    let ask = h
        .writer
        .ask_review_question(&ReviewAskInput {
            task_id: t1.id.clone(),
            reviewer_actor: "reviewer:codex:r1".to_string(),
            question: "Was capping retries at 3 dictated by the upstream rate limit?".to_string(),
            flagging: "client.rs:42: retries stop at 3 without jitter".to_string(),
            default_action: None,
            within_seconds: Some(1800),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(ask.message.kind, MSG_KIND_REVIEW_QUESTION);
    assert_eq!(ask.message.default_action, "I'll flag it as written");

    // Second ask in the same round is refused (1-question cap).
    assert!(matches!(
        h.writer
            .ask_review_question(&ReviewAskInput {
                task_id: t1.id.clone(),
                reviewer_actor: "reviewer:codex:r1".to_string(),
                question: "Second question?".to_string(),
                flagging: "another".to_string(),
                default_action: None,
                within_seconds: None,
                session_token: None,
                now: None,
            })
            .await,
        Err(StoreError::Conflict(_))
    ));

    // Worker answers the review question via Part 3 answer verb.
    let ans = h
        .writer
        .answer_message(&AnswerMessageInput {
            message_id: ask.message.id.clone(),
            actor: "claude".to_string(),
            answer: "Yes, upstream allows 3 retries per burst; missing jitter is a real gap."
                .to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(ans.state, MSG_STATE_ANSWERED);

    // Reviewer records round 1 failed verdict -> changes_requested + Part 3 feedback tell + question cited.
    let v1 = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: t1.id.clone(),
            actor: "reviewer:codex:r1".to_string(),
            head_sha: Some(sha1.clone()),
            summary: "Missing jitter on retry cap".to_string(),
            later_items: vec!["Add metric label".to_string()],
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![
                    failed("Retries cap at 3", "retries have no jitter backoff"),
                    passed("Tests pass"),
                ],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(!v1.close.closed);
    assert_eq!(v1.close.outcome, CloseOutcome::Failed);
    assert!(!v1.routed_to_operator);
    assert_eq!(
        v1.loop_state.as_ref().unwrap().state,
        REVIEW_STATE_CHANGES_REQUESTED
    );
    let r1_done = v1.round.as_ref().unwrap();
    assert_eq!(r1_done.verdict, REVIEW_VERDICT_CANNOT_MERGE);
    assert_eq!(r1_done.route_result, ROUTE_RESULT_CHANGES_REQUESTED);
    assert_eq!(v1.question.as_ref().unwrap().id, ask.message.id);
    assert!(v1.feedback_message.is_some());

    // Re-requesting review on the exact same failing SHA is refused!
    assert!(matches!(
        h.writer
            .request_review_round(&RequestReviewInput {
                task_id: t1.id.clone(),
                head_sha: sha1.clone(),
                pr_url: String::new(),
                reviewer_role: "reviewer".to_string(),
                reviewer_actor: "reviewer:codex:r2".to_string(),
                requested_by: "tj".to_string(),
                max_rounds: None,
                reset: false,
                session_token: None,
                now: None,
            })
            .await,
        Err(StoreError::Conflict(_))
    ));

    // Round 2 at new SHA passes -> closes task via Phase 3 verified close verdict!
    let r2 = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: t1.id.clone(),
            head_sha: sha2.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex:r2".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: None,
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(r2.round.round, 2);

    let v2 = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: t1.id.clone(),
            actor: "reviewer:codex:r2".to_string(),
            head_sha: Some(sha2.clone()),
            summary: "All checks green".to_string(),
            later_items: Vec::new(),
            reason: "verified in round 2".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![passed("Retries cap at 3"), passed("Tests pass")],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(v2.close.closed);
    assert_eq!(v2.close.outcome, CloseOutcome::Verified);
    assert_eq!(
        v2.close.verdict.as_ref().unwrap().actor,
        "reviewer:codex:r2"
    );
    assert_eq!(
        v2.loop_state.as_ref().unwrap().state,
        REVIEW_STATE_CAN_MERGE
    );
    assert_eq!(v2.round.as_ref().unwrap().verdict, REVIEW_VERDICT_CAN_MERGE);
    assert_eq!(
        v2.round.as_ref().unwrap().route_result,
        ROUTE_RESULT_VERIFIED_CLOSED
    );

    // Task 2: Unverifiable criterion routes strictly to OPERATOR (catchup awaiting attestation),
    // NEVER to worker, NEVER auto-attested; worker attestation refused; operator attestation closes!
    let t2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Prod DNS cutover".to_string(),
            acceptance_criteria: "- Terraform plan clean\n- Live prod endpoint verified"
                .to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .claim_task(&ClaimTaskInput {
            task_id: t2.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();
    let sha3 = "3".repeat(40);
    h.writer
        .request_review_round(&RequestReviewInput {
            task_id: t2.id.clone(),
            head_sha: sha3.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:muse:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(2),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let unv = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: t2.id.clone(),
            actor: "reviewer:muse:r1".to_string(),
            head_sha: Some(sha3.clone()),
            summary: "prod check cannot run from sandbox".to_string(),
            later_items: Vec::new(),
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![
                    passed("Terraform plan clean"),
                    blocked(
                        "Live prod endpoint verified",
                        "no prod credentials in reviewer",
                    ),
                ],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(!unv.close.closed);
    assert_eq!(unv.close.outcome, CloseOutcome::Unverifiable);
    assert!(unv.routed_to_operator);
    assert!(
        unv.feedback_message.is_none(),
        "unverifiable criteria must route to operator, NEVER to worker"
    );
    assert_eq!(
        unv.loop_state.as_ref().unwrap().state,
        REVIEW_STATE_ESCALATED
    );
    assert_eq!(
        unv.loop_state.as_ref().unwrap().escalated_why,
        ESCALATION_AWAITING_ATTESTATION
    );
    assert_eq!(
        unv.round.as_ref().unwrap().route_result,
        ROUTE_RESULT_AWAITING_ATTESTATION
    );

    // Surfaces in catchup under awaiting_attestation!
    let cu = h.store.catchup().await.unwrap();
    assert!(cu
        .awaiting_attestation
        .iter()
        .any(|a| a.task_id == t2.id && a.pending.blocked_criteria.len() == 1));
    assert!(cu
        .active_review_loops
        .iter()
        .any(|l| l.task_id == t2.id && l.awaiting_attestation));

    // Worker environment (QUARTERMASTER_TASK set) CANNOT attest!
    let worker_att = h
        .writer
        .attest_close(&AttestCloseInput {
            task_id: t2.id.clone(),
            actor: "reviewer:muse:r1".to_string(),
            reason: "should fail".to_string(),
            attestation: AttestationInput {
                criteria: vec![AttestedCriterionInput {
                    criterion: "Live prod endpoint verified".to_string(),
                    evidence: "200 OK".to_string(),
                    source: "curl".to_string(),
                }],
            },
            caller_worker_task: Some(t2.id.clone()),
            session_token: None,
            now: None,
        })
        .await;
    assert!(matches!(worker_att, Err(StoreError::NotAuthorized(_))));

    // Operator (QUARTERMASTER_TASK unset) attests -> closes task & marks review loop attested_closed!
    let op_att = h
        .writer
        .attest_close(&AttestCloseInput {
            task_id: t2.id.clone(),
            actor: "tj".to_string(),
            reason: "checked prod live".to_string(),
            attestation: AttestationInput {
                criteria: vec![AttestedCriterionInput {
                    criterion: "Live prod endpoint verified".to_string(),
                    evidence: "200 OK on prod".to_string(),
                    source: "operator curl".to_string(),
                }],
            },
            caller_worker_task: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(op_att.closed);
    assert_eq!(op_att.outcome, CloseOutcome::Attested);
    let lp2 = h.store.review_loop(&t2.id).await.unwrap().unwrap();
    assert_eq!(lp2.state, REVIEW_STATE_CAN_MERGE);
    assert_eq!(lp2.rounds[0].route_result, ROUTE_RESULT_ATTESTED_CLOSED);
    // Cleared from catchup awaiting_attestation!
    let cu_after = h.store.catchup().await.unwrap();
    assert!(!cu_after
        .awaiting_attestation
        .iter()
        .any(|a| a.task_id == t2.id));

    // Task 3: Round cap escalation on max_rounds = 1.
    let t3 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Capped loop".to_string(),
            acceptance_criteria: "- Works".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let sha4 = "4".repeat(40);
    h.writer
        .request_review_round(&RequestReviewInput {
            task_id: t3.id.clone(),
            head_sha: sha4.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:claude:r1".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(1),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    let cap_v = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: t3.id.clone(),
            actor: "reviewer:claude:r1".to_string(),
            head_sha: Some(sha4),
            summary: "still broken".to_string(),
            later_items: Vec::new(),
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![failed("Works", "panics on empty input")],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(
        cap_v.round.as_ref().unwrap().route_result,
        ROUTE_RESULT_ESCALATED_MAX_ROUNDS
    );
    assert_eq!(
        cap_v.loop_state.as_ref().unwrap().state,
        REVIEW_STATE_ESCALATED
    );
    assert_eq!(
        h.store.task_detail(&t3.id, 0).await.unwrap().status,
        "needs_me"
    );
}

#[tokio::test]
async fn schedule_store_deduplication_and_run_watermarks() {
    let Some(h) = setup_phase5_db("schedule_store_deduplication_and_run_watermarks").await else {
        return;
    };

    let c1 = h
        .writer
        .create_schedule_task_if_none_active(
            "daily-distill",
            &CreateTaskInput {
                title: "Daily distill".to_string(),
                description: "Run distill".to_string(),
                acceptance_criteria: "- DISTILL note left".to_string(),
                priority: Some(3),
                labels: vec!["personal".to_string()],
                actor: "schedule:daily-distill".to_string(),
                ..Default::default()
            },
            None,
        )
        .await
        .unwrap();
    let task1 = match c1 {
        ScheduleTaskCreation::Created(t) => *t,
        other => panic!("expected Created, got {other:?}"),
    };
    assert!(task1.labels.contains(&"schedule:daily-distill".to_string()));

    let recorded = h
        .writer
        .record_schedule_run(&RecordScheduleRunInput {
            name: "daily-distill".to_string(),
            outcome: SCHEDULE_OUTCOME_DISPATCHED.to_string(),
            task_id: Some(task1.id.clone()),
            state_json: json!({ "pane_id": "w1:p1" }),
            actor: "schedule:daily-distill".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(recorded.last_outcome, SCHEDULE_OUTCOME_DISPATCHED);
    assert_eq!(recorded.last_task_id.as_deref(), Some(task1.id.as_str()));

    // Second creation while task1 is still open returns SkippedActive and records watermark.
    let c2 = h
        .writer
        .create_schedule_task_if_none_active(
            "daily-distill",
            &CreateTaskInput {
                title: "Daily distill".to_string(),
                actor: "schedule:daily-distill".to_string(),
                ..Default::default()
            },
            None,
        )
        .await
        .unwrap();
    match c2 {
        ScheduleTaskCreation::SkippedActive { active, run } => {
            assert_eq!(active.id, task1.id);
            assert_eq!(run.last_outcome, SCHEDULE_OUTCOME_SKIPPED_ACTIVE);
        }
        other => panic!("expected SkippedActive, got {other:?}"),
    }

    // Close task1 -> next run creates a fresh task!
    h.writer
        .close_by_operator(&qm_store::OperatorCloseInput {
            task_id: task1.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    let c3 = h
        .writer
        .create_schedule_task_if_none_active(
            "daily-distill",
            &CreateTaskInput {
                title: "Daily distill next".to_string(),
                actor: "schedule:daily-distill".to_string(),
                ..Default::default()
            },
            None,
        )
        .await
        .unwrap();
    match c3 {
        ScheduleTaskCreation::Created(t2) => assert_ne!(t2.id, task1.id),
        other => panic!("expected fresh task after close, got {other:?}"),
    }
}

#[tokio::test]
async fn hook_midturn_steering_drain_urgency_broadcast_and_once_delivery() {
    let Some(h) =
        setup_phase5_db("hook_midturn_steering_drain_urgency_broadcast_and_once_delivery").await
    else {
        return;
    };

    let plan = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Steering Plan".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let child_a = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Worker A".to_string(),
            parent: Some(plan.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let child_b = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Worker B".to_string(),
            parent: Some(plan.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let closed_child = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Closed Child".to_string(),
            parent: Some(plan.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .close_by_operator(&qm_store::OperatorCloseInput {
            task_id: closed_child.id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    // active_descendant_task_ids returns plan + open children, excluding closed_child.
    let active_desc = h.writer.active_descendant_task_ids(&plan.id).await.unwrap();
    assert!(active_desc.contains(&plan.id));
    assert!(active_desc.contains(&child_a.id));
    assert!(active_desc.contains(&child_b.id));
    assert!(!active_desc.contains(&closed_child.id));

    // Pre-dispatch message marked delivered via dispatch brief is NOT re-drained by hooks.
    let pre_msg = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: child_a.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "Already in opening brief".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let marked = h
        .writer
        .mark_brief_messages_hook_delivered(&child_a.id, Some("claude"), None)
        .await
        .unwrap();
    assert_eq!(marked, 1);
    let empty_after_brief = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("claude"),
            false,
            "claude",
            "post-tool-use",
            None,
        )
        .await
        .unwrap();
    assert!(empty_after_brief.items.is_empty());
    // Lifecycle state remains open so prime / msg ack still see it.
    assert_eq!(
        h.store.get_message(&pre_msg.id).await.unwrap().state,
        MSG_STATE_OPEN
    );

    // Send one normal and one urgent tell while worker is active.
    let normal_tell = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: child_a.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "FYI check lint".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    assert!(!normal_tell.urgent);

    let urgent_tell = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: child_a.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "STOP do not deploy to prod".to_string(),
            urgent: true,
            now: None,
        })
        .await
        .unwrap();
    assert!(urgent_tell.urgent);

    // PreToolUse (`urgent_only = true`) drains ONLY the urgent tell and leaves normal pending.
    let pre_drain = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("claude"),
            true,
            "claude",
            "pre-tool-use",
            None,
        )
        .await
        .unwrap();
    assert_eq!(pre_drain.items.len(), 1);
    assert_eq!(pre_drain.items[0].message_id, urgent_tell.id);
    assert!(pre_drain.has_urgent);
    assert!(pre_drain.remaining_pending);
    assert!(!pre_drain.remaining_has_urgent);

    // Immediate second PreToolUse returns empty (never deadlocks the worker!).
    let pre_drain_2 = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("claude"),
            true,
            "claude",
            "pre-tool-use",
            None,
        )
        .await
        .unwrap();
    assert!(pre_drain_2.items.is_empty());
    assert!(pre_drain_2.remaining_pending);

    // PostToolUse (`urgent_only = false`) drains the remaining normal tell.
    let post_drain = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("claude"),
            false,
            "claude",
            "post-tool-use",
            None,
        )
        .await
        .unwrap();
    assert_eq!(post_drain.items.len(), 1);
    assert_eq!(post_drain.items[0].message_id, normal_tell.id);
    assert!(!post_drain.has_urgent);
    assert!(!post_drain.remaining_pending);

    // Plan broadcast reaches child_a and child_b independently (per-task delivery map).
    let bc = h
        .writer
        .send_broadcast(&BroadcastInput {
            plan_task_id: plan.id.clone(),
            from_task_id: None,
            from_actor: "tj".to_string(),
            body: "Use v2 proto across every child".to_string(),
            ttl_seconds: Some(3600),
            urgent: true,
            now: None,
        })
        .await
        .unwrap();
    let drain_a = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("claude"),
            true,
            "agy",
            "pre-tool-use",
            None,
        )
        .await
        .unwrap();
    assert_eq!(drain_a.items.len(), 1);
    assert_eq!(drain_a.items[0].message_id, bc.id);
    // child_b still receives the broadcast independently!
    let drain_b = h
        .writer
        .drain_hook_messages(
            &child_b.id,
            Some("codex"),
            false,
            "codex",
            "post-tool-use",
            None,
        )
        .await
        .unwrap();
    assert_eq!(drain_b.items.len(), 1);
    assert_eq!(drain_b.items[0].message_id, bc.id);

    // Question + urgent answer delivers the answer back to asker once.
    let q = h
        .writer
        .ask_question(&AskQuestionInput {
            to_task_id: child_b.id.clone(),
            from_task_id: Some(child_a.id.clone()),
            from_actor: "worker-a".to_string(),
            question: "Should we keep flag X?".to_string(),
            default_action: "Keep flag X".to_string(),
            within_seconds: Some(600),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let _ = h
        .writer
        .answer_message(&AnswerMessageInput {
            message_id: q.id.clone(),
            actor: "worker-b".to_string(),
            answer: "Drop flag X immediately".to_string(),
            urgent: true,
            now: None,
        })
        .await
        .unwrap();
    let ans_drain = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("worker-a"),
            true,
            "claude",
            "pre-tool-use",
            None,
        )
        .await
        .unwrap();
    assert_eq!(ans_drain.items.len(), 1);
    assert_eq!(ans_drain.items[0].message_id, q.id);
    assert!(ans_drain.items[0].is_answer);
    assert!(ans_drain.items[0].urgent);
    assert!(ans_drain.items[0].body.contains("Drop flag X immediately"));
    let ans_drain_again = h
        .writer
        .drain_hook_messages(
            &child_a.id,
            Some("worker-a"),
            false,
            "claude",
            "post-tool-use",
            None,
        )
        .await
        .unwrap();
    assert!(ans_drain_again.items.is_empty());
}
