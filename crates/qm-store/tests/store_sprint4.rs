use std::time::{Duration, UNIX_EPOCH};

use qm_store::{
    clean_posix_path, AnswerDecisionInput, ClaimTaskInput, ConnectConfig, CreateTaskInput,
    CriterionEvaluation, CriterionStatus, DecisionState, EscalationReason, EvaluateCloseInput,
    EvaluationInput, LeaseAcquireInput, OperatorCloseInput, RequestReviewInput, ReviewLoopStatus,
    ReviewVerdictInput, SetHoldInput, Store, StoreError, WithdrawDecisionInput, WriteStore,
    DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, DEFAULT_REVIEW_MAX_ROUNDS,
    EVENT_DECISION_ANSWERED, EVENT_DECISION_WITHDRAWN, EVENT_TASK_THRASHING,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const SPRINT4_TEST_DB: &str = "quartermaster_v1_sprint4_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const SPRINT4_LOCK_KEY: i64 = 0x514d_5631_5350_5234;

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

struct Sprint4Harness {
    cfg: ConnectConfig,
    reader: Store,
    writer: WriteStore,
    lock_client: tokio_postgres::Client,
    lock_driver: tokio::task::JoinHandle<()>,
}

impl Sprint4Harness {
    async fn setup(test_name: &str) -> Option<Self> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, SPRINT4_TEST_DB)
            .await
            .expect("ensure test db")
        {
            eprintln!("skipping {test_name}: could not connect to scratch postgres at {host}");
            return None;
        }
        let cfg = ConnectConfig::new(host.clone(), SPRINT4_TEST_DB, user.clone());
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(SPRINT4_TEST_DB);
        pg_cfg.user(&user);
        let (lock_client, conn) = pg_cfg.connect(NoTls).await.expect("connect lock client");
        let lock_driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        lock_client
            .execute("SELECT pg_advisory_lock($1)", &[&SPRINT4_LOCK_KEY])
            .await
            .expect("acquire test db lock");

        let unchecked = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect unchecked");
        unchecked.migrate().await.expect("run migrations");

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
            .expect("truncate test tables");

        let writer = WriteStore::connect(cfg.clone())
            .await
            .expect("connect writer");
        let reader = Store::connect(cfg.clone()).await.expect("connect reader");

        Some(Self {
            cfg,
            reader,
            writer,
            lock_client,
            lock_driver,
        })
    }

    async fn teardown(self) {
        let _ = self
            .lock_client
            .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT4_LOCK_KEY])
            .await;
        drop(self.lock_client);
        let _ = self.lock_driver.await;
    }
}

#[tokio::test]
async fn decision_answer_withdraw_list_show_and_catchup_integration() {
    let Some(h) = Sprint4Harness::setup("decision_verbs").await else {
        return;
    };

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task with pending decisions".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .expect("create task");

    // Seed two open decisions in qm.decisions (as imported or externally opened).
    h.lock_client
        .execute(
            "INSERT INTO qm.decisions (id, kind, task_id, subject, class, state, question) \
             VALUES \
               ('dec-111111111111', 'decide', $1, 'Auth model', 1, 'open', 'Use JWT or session cookies?'), \
               ('dec-222222222222', 'proposal', NULL, 'Legacy proposal', 2, 'open', 'Migrate old table?')",
            &[&task.id],
        )
        .await
        .expect("seed open decisions");

    let open = h.reader.list_decisions(false, None, 50).await.unwrap();
    assert_eq!(open.len(), 2);
    let catchup_before = h.reader.catchup().await.unwrap();
    assert_eq!(catchup_before.other_open_decisions_count, 2);

    // Answer dec-111111111111.
    let answered = h
        .writer
        .answer_decision(&AnswerDecisionInput {
            decision_id: "dec-111111111111".to_string(),
            answer: "Use session cookies".to_string(),
            actor: "tj".to_string(),
            via: "cli".to_string(),
            now: None,
        })
        .await
        .expect("answer decision");
    assert_eq!(answered.state, DecisionState::Answered);
    assert_eq!(answered.answer, "Use session cookies");
    assert_eq!(answered.answered_by, "tj");
    assert_eq!(answered.via, "cli");
    assert!(answered.resolved_at.is_some());

    // Answering or withdrawing an already-answered decision must be refused.
    assert!(matches!(
        h.writer
            .answer_decision(&AnswerDecisionInput {
                decision_id: "dec-111111111111".to_string(),
                answer: "Changed my mind".to_string(),
                actor: "tj".to_string(),
                via: "cli".to_string(),
                now: None,
            })
            .await,
        Err(StoreError::InvalidTransition(_))
    ));
    assert!(matches!(
        h.writer
            .withdraw_decision(&WithdrawDecisionInput {
                decision_id: "dec-111111111111".to_string(),
                reason: "too late".to_string(),
                actor: "tj".to_string(),
                via: "cli".to_string(),
                now: None,
            })
            .await,
        Err(StoreError::InvalidTransition(_))
    ));

    // Withdraw dec-222222222222.
    let withdrawn = h
        .writer
        .withdraw_decision(&WithdrawDecisionInput {
            decision_id: "dec-222222222222".to_string(),
            reason: "Superseded by v1 schema".to_string(),
            actor: "tj".to_string(),
            via: "cli".to_string(),
            now: None,
        })
        .await
        .expect("withdraw decision");
    assert_eq!(withdrawn.state, DecisionState::Withdrawn);
    assert_eq!(withdrawn.answer, "Superseded by v1 schema");
    assert!(withdrawn.resolved_at.is_some());

    // Open list and catchup are now clear; --all shows both resolved rows.
    assert!(h
        .reader
        .list_decisions(false, None, 50)
        .await
        .unwrap()
        .is_empty());
    assert_eq!(
        h.reader.list_decisions(true, None, 50).await.unwrap().len(),
        2
    );
    let catchup_after = h.reader.catchup().await.unwrap();
    assert_eq!(catchup_after.other_open_decisions_count, 0);

    // Audit events were emitted for both transitions.
    let events = h
        .reader
        .list_events(0, Some("decision"), None, 20)
        .await
        .unwrap();
    assert!(events
        .iter()
        .any(|e| e.kind == EVENT_DECISION_ANSWERED && e.entity_id == "dec-111111111111"));
    assert!(events
        .iter()
        .any(|e| e.kind == EVENT_DECISION_WITHDRAWN && e.entity_id == "dec-222222222222"));

    h.teardown().await;
}

#[tokio::test]
async fn task_dag_critical_path_ready_ranking_and_close_unblock_cascade() {
    let Some(h) = Sprint4Harness::setup("task_dag_ready_and_cascade").await else {
        return;
    };

    // 1. Unrelated P2 leaf created earliest.
    let leaf = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Unrelated P2 leaf".to_string(),
            priority: Some(2),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 2. P3 blocker of a P0 critical task (must bubble to effective priority P0!).
    let p3_blocker = h
        .writer
        .create_task(&CreateTaskInput {
            title: "P3 prerequisite for P0 launch".to_string(),
            priority: Some(3),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let p0_crit = h
        .writer
        .create_task(&CreateTaskInput {
            title: "P0 launch task".to_string(),
            priority: Some(0),
            repo: Some("demo".to_string()),
            blocked_by: vec![p3_blocker.id.clone()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 3. P2 critical-path chain of depth 3 (c1 -> c2 -> c3) created after leaf.
    let c1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Chain step 1".to_string(),
            priority: Some(2),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let c2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Chain step 2".to_string(),
            priority: Some(2),
            repo: Some("demo".to_string()),
            blocked_by: vec![c1.id.clone()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let _c3 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Chain step 3".to_string(),
            priority: Some(2),
            repo: Some("demo".to_string()),
            blocked_by: vec![c2.id.clone()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 4. Child task under p3_blocker to verify open_child_ids reporting on close.
    let open_child = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Open child under blocker".to_string(),
            priority: Some(3),
            repo: Some("demo".to_string()),
            parent: Some(p3_blocker.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 5. Held parent + child (must be excluded from ready).
    let held_parent = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Held epic".to_string(),
            priority: Some(1),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .set_hold(&SetHoldInput {
            task_id: held_parent.id.clone(),
            reason: "wait for upstream".to_string(),
            by_actor: "tj".to_string(),
            until: None,
            now: None,
        })
        .await
        .unwrap();
    let _child_of_held = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Child of held epic".to_string(),
            priority: Some(0),
            repo: Some("demo".to_string()),
            parent: Some(held_parent.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let ready = h.reader.list_ready_tasks(50).await.unwrap();
    let ready_ids: Vec<&str> = ready.iter().map(|t| t.id.as_str()).collect();
    // Expected critical-path order:
    // 1. p3_blocker (effective_priority=0, cp=2, unblocks=1)
    // 2. c1         (effective_priority=2, cp=3, unblocks=1)
    // 3. leaf       (effective_priority=2, cp=1, unblocks=0)
    // 4. open_child (effective_priority=3, cp=1, unblocks=0)
    assert_eq!(
        ready_ids,
        vec![
            p3_blocker.id.as_str(),
            c1.id.as_str(),
            leaf.id.as_str(),
            open_child.id.as_str()
        ]
    );
    assert_eq!(ready[0].effective_priority, Some(0));
    assert_eq!(ready[0].critical_path_depth, Some(2));
    assert_eq!(ready[0].unblocks_count, Some(1));
    assert_eq!(ready[1].critical_path_depth, Some(3));

    // Closing p3_blocker reports p0_crit in unblocked_task_ids and open_child in open_child_ids!
    let close_res = h
        .writer
        .close_by_operator(&OperatorCloseInput {
            task_id: p3_blocker.id.clone(),
            actor: "tj".to_string(),
            reason: "prerequisite landed".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(close_res.closed);
    assert_eq!(close_res.unblocked_task_ids, vec![p0_crit.id.clone()]);
    assert_eq!(close_res.open_child_ids, vec![open_child.id.clone()]);

    // Now p0_crit is at the very top of ready!
    let ready_after = h.reader.list_ready_tasks(10).await.unwrap();
    assert_eq!(ready_after[0].id, p0_crit.id);

    // Verified close also populates unblocked_task_ids.
    let close_c1 = h
        .writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: c1.id.clone(),
            actor: "verifier".to_string(),
            reason: "done".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: qm_store::DERIVED_GOAL_CRITERION.to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "verified".to_string(),
                    source: "cargo test".to_string(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(close_c1.closed);
    assert_eq!(close_c1.unblocked_task_ids, vec![c2.id.clone()]);

    h.teardown().await;
}

#[tokio::test]
async fn review_loop_defaults_max_rounds_to_3_and_allows_explicit_uncapped_zero() {
    let Some(h) = Sprint4Harness::setup("default_max_rounds_3").await else {
        return;
    };

    let t1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task with default review round cap".to_string(),
            acceptance_criteria: "- Tests pass".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .claim_task(&ClaimTaskInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();

    // Omitting max_rounds defaults to DEFAULT_REVIEW_MAX_ROUNDS (3).
    for round in 1..=3 {
        let sha = format!("{round:040x}");
        let req = h
            .writer
            .request_review_round(&RequestReviewInput {
                task_id: t1.id.clone(),
                head_sha: sha.clone(),
                pr_url: String::new(),
                reviewer_role: "reviewer".to_string(),
                reviewer_actor: format!("reviewer:codex:r{round}"),
                requested_by: "tj".to_string(),
                max_rounds: None,
                reset: false,
                session_token: None,
                now: None,
            })
            .await
            .unwrap();
        assert_eq!(req.loop_state.max_rounds, DEFAULT_REVIEW_MAX_ROUNDS);
        assert_eq!(req.round.round, round);

        let verdict = h
            .writer
            .submit_review_verdict(&ReviewVerdictInput {
                task_id: t1.id.clone(),
                actor: format!("reviewer:codex:r{round}"),
                head_sha: Some(sha),
                summary: format!("Round {round} failed"),
                later_items: Vec::new(),
                reason: "needs fixes".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![CriterionEvaluation {
                        criterion: "Tests pass".to_string(),
                        status: CriterionStatus::Failed,
                        evidence: "unit test failed".to_string(),
                        source: "cargo test".to_string(),
                        blocked_by: String::new(),
                    }],
                    weak: None,
                },
                weak_override: None,
                session_token: None,
                now: None,
            })
            .await
            .unwrap();

        let lp = verdict.loop_state.unwrap();
        if round < 3 {
            assert_eq!(lp.state, ReviewLoopStatus::ChangesRequested);
        } else {
            assert_eq!(lp.state, ReviewLoopStatus::Escalated);
            assert_eq!(
                lp.escalation_reason,
                Some(EscalationReason::MaxRoundsReached)
            );
        }
    }

    // Explicit max_rounds = Some(0) keeps uncapped behavior.
    let t2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task with explicit uncapped review".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let req_uncapped = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: t2.id.clone(),
            head_sha: "a".repeat(40),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(0),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(req_uncapped.loop_state.max_rounds, 0);

    h.teardown().await;
}

#[tokio::test]
async fn listen_qm_events_thrashing_alerts_and_overdue_lease_expiry() {
    let Some(h) = Sprint4Harness::setup("listen_thrash_leases").await else {
        return;
    };

    let mut listener = h.reader.listen_events().await.expect("LISTEN qm_events");

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Worker loop task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let notif1 = tokio::time::timeout(Duration::from_secs(3), listener.recv())
        .await
        .expect("timely notification")
        .expect("notification present");
    assert_eq!(notif1.kind, "task.created");
    assert_eq!(notif1.entity_id, task.id);
    assert!(notif1.seq > 0);

    // Record a task.thrashing event and verify LISTEN + catchup surface it.
    h.writer
        .record_task_thrashing(
            &task.id,
            "repeated_tool_call",
            "repeated Bash (cargo test) 5 times in last 10 calls with no diff change",
            12,
            5,
            "loop-guard",
            None,
        )
        .await
        .unwrap();

    let notif2 = tokio::time::timeout(Duration::from_secs(3), listener.recv())
        .await
        .expect("timely thrash notification")
        .expect("thrash notification present");
    assert_eq!(notif2.kind, EVENT_TASK_THRASHING);
    assert_eq!(notif2.entity_id, task.id);

    let catchup = h.reader.catchup().await.unwrap();
    assert_eq!(catchup.thrashing_tasks.len(), 1);
    assert_eq!(catchup.thrashing_tasks[0].task_id, task.id);
    assert_eq!(catchup.thrashing_tasks[0].reason_code, "repeated_tool_call");

    // Acquire a lease at t0 with 60s TTL, check upcoming_reconcile_deadlines, then expire at t0+120s.
    let t0 = UNIX_EPOCH + Duration::from_secs(1_750_000_000);
    let lease = h
        .writer
        .acquire_lease(&LeaseAcquireInput {
            resource: "ci:sprint4".to_string(),
            task_id: task.id.clone(),
            ttl_seconds: Some(60),
            purpose: Some("test expiry".to_string()),
            key: None,
            actor: "tj".to_string(),
            now: Some(t0),
        })
        .await
        .unwrap();

    let deadlines = h
        .reader
        .upcoming_reconcile_deadlines(Duration::from_secs(3600))
        .await
        .unwrap();
    assert!(deadlines
        .iter()
        .any(|d| d.entity_id == lease.lease.lease_id));

    let expired = h
        .writer
        .expire_overdue_leases("reconcile", Some(t0 + Duration::from_secs(120)))
        .await
        .unwrap();
    assert_eq!(expired.len(), 1);
    assert_eq!(expired[0].lease_id, lease.lease.lease_id);

    // Ensure lock client is still open and clean.
    assert_eq!(h.cfg.dbname, SPRINT4_TEST_DB);
    h.teardown().await;
}
