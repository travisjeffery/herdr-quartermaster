use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_store::{
    clean_posix_path, hash_session_token, mint_session_token, sha256_hex, AttestCloseInput,
    AttestationInput, AttestedCriterionInput, BranchCleanupAction, BranchCleanupOutcome,
    ClaimTaskInput, CleanupOverallOutcome, CleanupTrigger, Clock, ConnectConfig, CreateTaskInput,
    CriterionEvaluation, CriterionStatus, DispatchMode, DomainError, EvaluateCloseInput,
    EvaluationInput, EvidenceArtifactKind, HerdrCleanupAction, HerdrCleanupOutcome, IdSource,
    OperatorCloseInput, RecordCleanupInput, RecordDispatchFailureInput, RecordDispatchInput,
    RecordEvidenceArtifactInput, RecordScheduleStuckInput, RequestReviewInput, ReviewAskInput,
    ReviewLoopStatus, ReviewVerdictInput, SessionRole, SetHoldInput, Store, StoreError,
    SubmitTaskInput, TaskCleanupReport, UnclaimTaskInput, WeakCriteriaInput, WorktreeCleanupAction,
    WorktreeCleanupOutcome, WriteStore, CURRENT_SCHEMA_VERSION, DEFAULT_PG_DB, DEFAULT_PG_SOCKET,
    DEFAULT_PG_USER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const SPRINT3_TEST_DB: &str = "quartermaster_v1_sprint3_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const SPRINT3_LOCK_KEY: i64 = 0x514d_5631_5350_5233;

/// Deterministic test clock for explicit `$now` SQL verification (T2.1).
struct TestClock {
    now: Mutex<SystemTime>,
}

impl TestClock {
    fn new(unix_secs: u64) -> Self {
        Self {
            now: Mutex::new(UNIX_EPOCH + Duration::from_secs(unix_secs)),
        }
    }

    fn advance(&self, delta: Duration) {
        let mut guard = self.now.lock().unwrap();
        *guard += delta;
    }
}

impl Clock for TestClock {
    fn now(&self) -> SystemTime {
        *self.now.lock().unwrap()
    }
}

/// Deterministic test ID source for reproducible store IDs (T2.1).
struct TestIdSource {
    counter: AtomicU64,
}

impl TestIdSource {
    fn new(start: u64) -> Self {
        Self {
            counter: AtomicU64::new(start),
        }
    }

    fn next(&self) -> u64 {
        self.counter.fetch_add(1, Ordering::Relaxed)
    }
}

impl IdSource for TestIdSource {
    fn next_task_id(&self) -> Result<String, DomainError> {
        let n = self.next();
        const ALPHABET: &[u8] = b"abcdefghijklmnopqrstuvwxyz0123456789";
        let mut out = String::from("t-");
        let mut v = n.wrapping_mul(0x9e37_79b9_7f4a_7c15).wrapping_add(1337);
        for _ in 0..6 {
            let idx = (v % (ALPHABET.len() as u64)) as usize;
            out.push(ALPHABET[idx] as char);
            v /= ALPHABET.len() as u64;
        }
        Ok(out)
    }

    fn next_protocol_id(&self, kind: &str) -> Result<String, DomainError> {
        let n = self.next();
        Ok(format!("{kind}-{n:012x}"))
    }

    fn next_session_token(&self) -> Result<String, DomainError> {
        let n = self.next();
        Ok(format!("qm_sess_{n:064x}"))
    }
}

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

struct Sprint3Harness {
    cfg: ConnectConfig,
    reader: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _driver: tokio::task::JoinHandle<()>,
}

impl Sprint3Harness {
    async fn connect_fresh_or_skip(test_name: &str) -> Option<Self> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, SPRINT3_TEST_DB)
            .await
            .expect("ensure sprint3 test database")
        {
            eprintln!("skipping {test_name}: could not connect to {host}");
            return None;
        }
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(SPRINT3_TEST_DB);
        pg_cfg.user(&user);
        let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect sprint3 admin");
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        admin
            .execute("SELECT pg_advisory_lock($1)", &[&SPRINT3_LOCK_KEY])
            .await
            .expect("acquire sprint3 lock");
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .expect("reset qm schema");

        let cfg = ConnectConfig::new(host, SPRINT3_TEST_DB, user);
        let writer = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect writer");
        let status = writer.migrate().await.expect("migrate sprint3 schema");
        assert_eq!(
            status.versions,
            (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
        );
        assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);
        let reader = Store::connect(cfg.clone()).await.expect("connect reader");

        Some(Self {
            cfg,
            reader,
            writer,
            admin,
            _driver: driver,
        })
    }
}

#[tokio::test]
async fn injectable_clock_and_id_source_drive_explicit_now_sql_and_deterministic_ids() {
    let Some(h) = Sprint3Harness::connect_fresh_or_skip(
        "injectable_clock_and_id_source_drive_explicit_now_sql_and_deterministic_ids",
    )
    .await
    else {
        return;
    };

    // Anchor simulated time in 2035 so any accidental Postgres now() call
    // diverges immediately from our explicit $now parameter.
    let clock = Arc::new(TestClock::new(2_050_000_000));
    let ids = Arc::new(TestIdSource::new(100));

    let writer = WriteStore::connect(h.cfg.clone())
        .await
        .expect("connect writer")
        .with_clock(clock.clone())
        .with_id_source(ids.clone());
    let reader = Store::connect(h.cfg.clone())
        .await
        .expect("connect reader")
        .with_clock(clock.clone());

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Clock-controlled task".to_string(),
            repo: Some("demo".to_string()),
            actor: "tester".to_string(),
            ..Default::default()
        })
        .await
        .expect("create task");

    // Claim with a 60s TTL at t0.
    let claimed = writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-a".to_string(),
            ttl_seconds: Some(60),
            now: None,
        })
        .await
        .expect("claim task");
    assert_eq!(claimed.claim.fencing, 1);

    // At t0 + 30s, claim is still active -> another worker cannot steal it.
    clock.advance(Duration::from_secs(30));
    let steal_early = writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-b".to_string(),
            ttl_seconds: Some(60),
            now: None,
        })
        .await
        .expect_err("claim with unexpired TTL must refuse second worker");
    assert!(matches!(steal_early, StoreError::AlreadyClaimed(_)));

    // Advance simulated clock to t0 + 61s (zero wall-clock wait) ->
    // explicit $now SQL treats claim as expired so worker-b steals cleanly with fencing=2!
    clock.advance(Duration::from_secs(31));
    let stolen = writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-b".to_string(),
            ttl_seconds: Some(60),
            now: None,
        })
        .await
        .expect("expired claim must be claimable once injected clock passes claim_expires_at");
    assert_eq!(stolen.claim.claimed_by, "worker-b");
    assert_eq!(stolen.claim.fencing, 2);

    // Release claim and return to open, then apply a 120s hold at t0 + 61s.
    writer
        .unclaim_task(&UnclaimTaskInput {
            task_id: task.id.clone(),
            actor: "worker-b".to_string(),
            expected_fencing: None,
        })
        .await
        .expect("unclaim task");
    writer
        .set_status(&task.id, "open", "tester")
        .await
        .expect("reopen task");
    let hold_until = clock.now() + Duration::from_secs(120);
    writer
        .set_hold(&SetHoldInput {
            task_id: task.id.clone(),
            by_actor: "tester".to_string(),
            reason: "waiting on deploy window".to_string(),
            until: Some(hold_until),
            now: None,
        })
        .await
        .expect("set hold");

    // 60s later: hold still active -> excluded from ready, present in catchup.active_holds.
    clock.advance(Duration::from_secs(60));
    assert!(
        !reader
            .list_ready_tasks(50)
            .await
            .unwrap()
            .iter()
            .any(|t| t.id == task.id),
        "held task must be excluded from list_ready_tasks"
    );
    let cu_held = reader.catchup().await.unwrap();
    assert_eq!(cu_held.held_count, 1);

    // 61s later: hold expired per injected clock -> ready again and held_count == 0.
    clock.advance(Duration::from_secs(61));
    assert!(
        reader
            .list_ready_tasks(50)
            .await
            .unwrap()
            .iter()
            .any(|t| t.id == task.id),
        "task must return to ready once injected clock passes hold_until"
    );
    let cu_expired = reader.catchup().await.unwrap();
    assert_eq!(cu_expired.held_count, 0);

    let _ = h
        .admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT3_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn operational_events_decoupled_from_task_notes_and_rendered_via_projections() {
    let Some(h) = Sprint3Harness::connect_fresh_or_skip(
        "operational_events_decoupled_from_task_notes_and_rendered_via_projections",
    )
    .await
    else {
        return;
    };

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Decoupled notes task".to_string(),
            acceptance_criteria: "- Clean notes\n- Verified close\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Add 2 genuine engineering notes.
    let n1 = h
        .writer
        .add_note(
            &task.id,
            "worker",
            "Engineering finding: root cause is lock contention.",
        )
        .await
        .unwrap();
    let n2 = h
        .writer
        .add_note(&task.id, "worker", "RAN: cargo test -> 42 passed")
        .await
        .unwrap();
    assert_eq!(n1.seq, 1);
    assert_eq!(n2.seq, 2);

    let digest_before = h
        .reader
        .task_verification_state(&task.id)
        .await
        .unwrap()
        .context_digest;

    // Exercise every operational lifecycle write: dispatch, failure, submission,
    // review round, review question, schedule stuck, weak/failed verify,
    // verified review close, and cleanup.
    let claimed = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();

    let disp = h
        .writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            agent_name: task.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w10".to_string(),
            pane_id: "w10:p1".to_string(),
            tab_id: Some("w10:t1".to_string()),
            worktree_path: "/data/worktrees/demo/t-decoupled".to_string(),
            branch: "tj/decoupled".to_string(),
            claim_fencing: claimed.claim.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: Some(SessionRole::Worker),
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    let _fail = h
        .writer
        .record_dispatch_failure(&RecordDispatchFailureInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            agent_name: task.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w10".to_string(),
            pane_id: "w10:p1".to_string(),
            tab_id: Some("w10:t1".to_string()),
            worktree_path: "/data/worktrees/demo/t-decoupled".to_string(),
            branch: "tj/decoupled".to_string(),
            claim_fencing: claimed.claim.fencing,
            stage: "prompt".to_string(),
            attempts: 2,
            error: "transient timeout".to_string(),
            retries: Default::default(),
            now: None,
        })
        .await
        .unwrap();

    // Return to in_progress so submission/review/close can proceed.
    h.writer
        .set_status(&task.id, "in_progress", "tj")
        .await
        .unwrap();

    let head_sha = "a".repeat(40);
    let sub = h
        .writer
        .submit_task(&SubmitTaskInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            head_sha: head_sha.clone(),
            summary: "Ready for review".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(sub.head_sha, head_sha);

    let r1 = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: task.id.clone(),
            head_sha: head_sha.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex".to_string(),
            requested_by: "coordinator".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(r1.round.round, 1);

    let ask = h
        .writer
        .ask_review_question(&ReviewAskInput {
            task_id: task.id.clone(),
            reviewer_actor: "reviewer:codex".to_string(),
            question: "Did you benchmark the lock path?".to_string(),
            flagging: "lock contention".to_string(),
            default_action: Some("Proceed with existing benchmark".to_string()),
            within_seconds: Some(600),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(ask.note_seq.is_none());

    let _stuck = h
        .writer
        .record_schedule_stuck_transition(&RecordScheduleStuckInput {
            task_id: task.id.clone(),
            schedule_name: "nightly".to_string(),
            actor: "reconciler".to_string(),
            reason_code: "worker_idle_unready".to_string(),
            summary: "idle without submission".to_string(),
            pane_state: Some("idle".to_string()),
            review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // Weak + failed evaluations still add ZERO rows to qm.task_notes.
    let _weak = h
        .writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task.id.clone(),
            actor: "verifier".to_string(),
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "Clean notes".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "checked".to_string(),
                        source: "sql".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "Verified close".to_string(),
                        status: CriterionStatus::Failed,
                        evidence: "not yet".to_string(),
                        source: "test".to_string(),
                        blocked_by: String::new(),
                    },
                ],
                weak: Some(WeakCriteriaInput {
                    why: "add latency check".to_string(),
                    suggest: vec!["Latency < 10ms".to_string()],
                }),
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    // Context digest is completely unperturbed by all operational events!
    let digest_after = h
        .reader
        .task_verification_state(&task.id)
        .await
        .unwrap()
        .context_digest;
    assert_eq!(digest_before, digest_after);

    // Check task_detail and task_prime_data surface all operational projections cleanly
    // while qm.task_notes retains ONLY the 2 engineering notes.
    let detail = h.reader.task_detail(&task.id, 20).await.unwrap();
    assert_eq!(detail.total_notes, 2);
    assert_eq!(detail.notes.len(), 2);
    assert!(detail.latest_dispatch.is_some());
    assert!(detail.latest_dispatch_failure.is_some());
    assert!(detail.active_schedule_alert.is_some());
    assert_eq!(
        detail
            .latest_submission
            .as_ref()
            .map(|s| s.head_sha.as_str()),
        Some(head_sha.as_str())
    );

    let prime = h.reader.task_prime_data(&task.id, 10, None).await.unwrap();
    assert_eq!(prime.total_notes, 2);
    assert!(prime.latest_dispatch.is_some());
    assert!(prime.latest_dispatch_failure.is_some());
    assert!(prime.active_schedule_alert.is_some());
    assert!(prime.latest_submission.is_some());

    // Progressive drill-down: get_note_by_seq returns exact engineering notes.
    let fetched_n1 = h
        .reader
        .get_note_by_seq(&task.id, 1)
        .await
        .unwrap()
        .expect("note seq 1");
    assert_eq!(fetched_n1.id, n1.id);
    assert_eq!(fetched_n1.body, n1.body);
    let fetched_n2 = h
        .reader
        .get_note_by_seq(&task.id, 2)
        .await
        .unwrap()
        .expect("note seq 2");
    assert_eq!(fetched_n2.id, n2.id);

    // Open review round 2 (since the earlier weak evaluation closed out round 1 as changes_requested)
    // and submit a passing review verdict (which verifies & closes the task), then record cleanup.
    let head_sha_r2 = "c".repeat(40);
    let r2 = h
        .writer
        .request_review_round(&RequestReviewInput {
            task_id: task.id.clone(),
            head_sha: head_sha_r2.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex".to_string(),
            requested_by: "coordinator".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(r2.round.round, 2);

    let rev_pass = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task.id.clone(),
            actor: "reviewer:codex".to_string(),
            head_sha: Some(head_sha_r2),
            summary: "Looks solid".to_string(),
            later_items: vec![],
            reason: "verified".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![
                    CriterionEvaluation {
                        criterion: "Clean notes".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "2 notes only".to_string(),
                        source: "sql".to_string(),
                        blocked_by: String::new(),
                    },
                    CriterionEvaluation {
                        criterion: "Verified close".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "all green".to_string(),
                        source: "cargo test".to_string(),
                        blocked_by: String::new(),
                    },
                ],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(rev_pass.close.closed);
    assert_eq!(
        rev_pass.loop_state.as_ref().unwrap().state,
        ReviewLoopStatus::CanMerge
    );

    let cleaned = h
        .writer
        .record_cleanup(&RecordCleanupInput {
            task_id: task.id.clone(),
            actor: "tj".to_string(),
            report: TaskCleanupReport {
                task_id: task.id.clone(),
                task_title: Some(task.title.clone()),
                trigger: CleanupTrigger::PostClose,
                dry_run: false,
                noop: false,
                record_suppressed: false,
                outcome: CleanupOverallOutcome::Cleaned,
                dispatch_event_id: Some(disp.event_id.clone()),
                dispatches_evaluated: 1,
                herdr: vec![HerdrCleanupOutcome {
                    action: HerdrCleanupAction::WorkspaceClosed,
                    workspace_id: Some("w10".to_string()),
                    pane_id: Some("w10:p1".to_string()),
                    agent_name: Some(task.id.clone()),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: "closed w10".to_string(),
                }],
                worktree: WorktreeCleanupOutcome {
                    action: WorktreeCleanupAction::Removed,
                    path: Some("/data/worktrees/demo/t-decoupled".to_string()),
                    preserve_reason: None,
                    dirty: false,
                    unmerged: false,
                    checked_out_branch: Some("tj/decoupled".to_string()),
                    main_ref: Some("refs/heads/main".to_string()),
                    reason: "removed clean worktree".to_string(),
                },
                branch: BranchCleanupOutcome {
                    action: BranchCleanupAction::Deleted,
                    branch: Some("tj/decoupled".to_string()),
                    deleted_branches: vec!["tj/decoupled".to_string()],
                    preserved_branches: vec![],
                    reason: "deleted merged branch".to_string(),
                },
                event_id: None,
                note_seq: None,
                warnings: vec![],
            },
            now: None,
        })
        .await
        .unwrap()
        .expect("cleanup recorded");
    assert!(cleaned.note_id.is_none());
    assert!(cleaned.note_seq.is_none());

    let final_notes = h.reader.list_notes(&task.id).await.unwrap();
    assert_eq!(
        final_notes.len(),
        2,
        "qm.task_notes must never be polluted by operational events: {final_notes:?}"
    );
    let final_detail = h.reader.task_detail(&task.id, 10).await.unwrap();
    assert_eq!(
        final_detail.latest_cleanup.as_ref().map(|c| c.outcome),
        Some(CleanupOverallOutcome::Cleaned)
    );

    let report = h.reader.verify_projections().await.unwrap();
    assert!(
        report.ok,
        "verify_projections must pass across all 6 tables: {:?}",
        report.mismatches
    );
    assert_eq!(report.tables.len(), 6);

    let _ = h
        .admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT3_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn session_tokens_are_hashed_in_db_and_enforce_role_and_task_fences_fail_closed() {
    let Some(h) = Sprint3Harness::connect_fresh_or_skip(
        "session_tokens_are_hashed_in_db_and_enforce_role_and_task_fences_fail_closed",
    )
    .await
    else {
        return;
    };

    let task_a = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task A".to_string(),
            acceptance_criteria: "- Verified on staging\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let task_b = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task B".to_string(),
            acceptance_criteria: "- Done\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Claim task_a and mint a worker session token.
    let claim_a = h
        .writer
        .claim_task(&ClaimTaskInput {
            task_id: task_a.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: Some(3600),
            now: None,
        })
        .await
        .unwrap();
    let worker_token = mint_session_token().unwrap();
    let worker_hash = hash_session_token(&worker_token);

    h.writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task_a.id.clone(),
            actor: "claude".to_string(),
            agent_name: task_a.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w20".to_string(),
            pane_id: "w20:p1".to_string(),
            tab_id: Some("w20:t1".to_string()),
            worktree_path: "/data/worktrees/demo/task-a".to_string(),
            branch: "tj/task-a".to_string(),
            claim_fencing: claim_a.claim.fencing,
            retries: Default::default(),
            session_token_hash: Some(worker_hash.clone()),
            session_role: Some(SessionRole::Worker),
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // 1. Database stores ONLY the SHA-256 hash — plaintext token never persisted.
    let stored_hash: Option<String> = h
        .admin
        .query_one(
            "SELECT session_token_hash FROM qm.task_dispatches WHERE task_id = $1 AND state = 'active'",
            &[&task_a.id],
        )
        .await
        .unwrap()
        .get(0);
    assert_eq!(stored_hash.as_deref(), Some(worker_hash.as_str()));
    assert_ne!(stored_hash.as_deref(), Some(worker_token.as_str()));

    let resolved = h
        .reader
        .resolve_session_token(&worker_token)
        .await
        .unwrap()
        .expect("worker session must resolve by hash");
    assert_eq!(resolved.task_id, task_a.id);
    assert_eq!(resolved.role, SessionRole::Worker);
    assert_eq!(resolved.review_round, None);

    // 2. Worker token can submit its OWN task, but CANNOT submit another task.
    let head_sha = "b".repeat(40);
    let sub_ok = h
        .writer
        .submit_task(&SubmitTaskInput {
            task_id: task_a.id.clone(),
            actor: "claude".to_string(),
            head_sha: head_sha.clone(),
            summary: "Implemented fix".to_string(),
            session_token: Some(worker_token.clone()),
            now: None,
        })
        .await
        .expect("worker token may submit its own task");
    assert_eq!(sub_ok.task_id, task_a.id);

    let sub_cross = h
        .writer
        .submit_task(&SubmitTaskInput {
            task_id: task_b.id.clone(),
            actor: "claude".to_string(),
            head_sha: head_sha.clone(),
            summary: "Cross-task spoof".to_string(),
            session_token: Some(worker_token.clone()),
            now: None,
        })
        .await
        .expect_err("worker token must not submit a different task");
    assert!(matches!(sub_cross, StoreError::NotAuthorized(_)));

    // 3. Worker token CANNOT operator-close or attest-close (even with QUARTERMASTER_TASK unset!).
    let op_err = h
        .writer
        .close_by_operator(&OperatorCloseInput {
            task_id: task_a.id.clone(),
            actor: "spoofed-tj".to_string(),
            reason: "trying to bypass".to_string(),
            session_token: Some(worker_token.clone()),
            now: None,
        })
        .await
        .expect_err("worker token must not operator-close");
    assert!(matches!(op_err, StoreError::NotAuthorized(_)));

    // Record an unverifiable evaluation so attest_close would otherwise be eligible.
    h.writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task_a.id.clone(),
            actor: "verifier".to_string(),
            reason: String::new(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Verified on staging".to_string(),
                    status: CriterionStatus::Blocked,
                    evidence: String::new(),
                    source: String::new(),
                    blocked_by: "no staging creds".to_string(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let attest_err = h
        .writer
        .attest_close(&AttestCloseInput {
            task_id: task_a.id.clone(),
            actor: "spoofed-coordinator".to_string(),
            reason: "self-attest attempt".to_string(),
            attestation: AttestationInput {
                criteria: vec![AttestedCriterionInput {
                    criterion: "Verified on staging".to_string(),
                    evidence: "trust me".to_string(),
                    source: "self".to_string(),
                }],
            },
            caller_worker_task: None, // even if QUARTERMASTER_TASK was cleared!
            session_token: Some(worker_token.clone()),
            now: None,
        })
        .await
        .expect_err(
            "worker token must fail closed on attest_close even with QUARTERMASTER_TASK unset",
        );
    assert!(matches!(attest_err, StoreError::NotAuthorized(_)));

    // 4. Open review round 1 and verify worker token CANNOT submit a review verdict
    //    even with a spoofed reviewer actor name.
    h.writer
        .request_review_round(&RequestReviewInput {
            task_id: task_a.id.clone(),
            head_sha: head_sha.clone(),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex".to_string(),
            requested_by: "coordinator".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    let passing_eval = EvaluationInput {
        criteria: vec![CriterionEvaluation {
            criterion: "Verified on staging".to_string(),
            status: CriterionStatus::Passed,
            evidence: "verified".to_string(),
            source: "staging".to_string(),
            blocked_by: String::new(),
        }],
        weak: None,
    };

    let spoof_review_err = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task_a.id.clone(),
            actor: "reviewer:codex".to_string(), // spoofed actor!
            head_sha: Some(head_sha.clone()),
            summary: "self-approve attempt".to_string(),
            later_items: vec![],
            reason: String::new(),
            evaluation: passing_eval.clone(),
            weak_override: None,
            session_token: Some(worker_token.clone()),
            now: None,
        })
        .await
        .expect_err("worker token must fail closed on submit_review_verdict");
    assert!(matches!(spoof_review_err, StoreError::NotAuthorized(_)));

    // 5. Mint a reviewer session token scoped to (task_a, round=1).
    let reviewer_token = mint_session_token().unwrap();
    let reviewer_hash = hash_session_token(&reviewer_token);
    h.writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task_a.id.clone(),
            actor: "reviewer:codex".to_string(),
            agent_name: format!("rev-{}-r1", task_a.id),
            agent_kind: "codex".to_string(),
            model: None,
            mode: DispatchMode::Verify,
            workspace_id: "w21".to_string(),
            pane_id: "w21:p1".to_string(),
            tab_id: Some("w21:t1".to_string()),
            worktree_path: format!("/data/worktrees/demo/.review-{}-r1", task_a.id),
            branch: format!("detached-{}", &head_sha[..12]),
            claim_fencing: claim_a.claim.fencing,
            retries: Default::default(),
            session_token_hash: Some(reviewer_hash),
            session_role: Some(SessionRole::Reviewer),
            session_review_round: Some(1),
            now: None,
        })
        .await
        .unwrap();

    // Reviewer token CANNOT submit worker work, CANNOT attest-close, and CANNOT review task_b.
    assert!(matches!(
        h.writer
            .submit_task(&SubmitTaskInput {
                task_id: task_a.id.clone(),
                actor: "reviewer:codex".to_string(),
                head_sha: head_sha.clone(),
                summary: "reviewer trying to submit".to_string(),
                session_token: Some(reviewer_token.clone()),
                now: None,
            })
            .await
            .unwrap_err(),
        StoreError::NotAuthorized(_)
    ));
    assert!(matches!(
        h.writer
            .attest_close(&AttestCloseInput {
                task_id: task_a.id.clone(),
                actor: "reviewer:codex".to_string(),
                reason: "reviewer attest attempt".to_string(),
                attestation: AttestationInput {
                    criteria: vec![AttestedCriterionInput {
                        criterion: "Verified on staging".to_string(),
                        evidence: "ok".to_string(),
                        source: "rev".to_string(),
                    }],
                },
                caller_worker_task: None,
                session_token: Some(reviewer_token.clone()),
                now: None,
            })
            .await
            .unwrap_err(),
        StoreError::NotAuthorized(_)
    ));
    assert!(matches!(
        h.writer
            .submit_review_verdict(&ReviewVerdictInput {
                task_id: task_b.id.clone(),
                actor: "reviewer:codex".to_string(),
                head_sha: Some(head_sha.clone()),
                summary: "wrong task".to_string(),
                later_items: vec![],
                reason: String::new(),
                evaluation: passing_eval.clone(),
                weak_override: None,
                session_token: Some(reviewer_token.clone()),
                now: None,
            })
            .await
            .unwrap_err(),
        StoreError::NotAuthorized(_)
    ));

    // Reviewer token SUCCEEDS for its exact (task_a, round=1).
    let rev_ok = h
        .writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task_a.id.clone(),
            actor: "reviewer:codex".to_string(),
            head_sha: Some(head_sha.clone()),
            summary: "verified".to_string(),
            later_items: vec![],
            reason: "verified".to_string(),
            evaluation: passing_eval,
            weak_override: None,
            session_token: Some(reviewer_token.clone()),
            now: None,
        })
        .await
        .expect("reviewer token for (task_a, round=1) must succeed");
    assert_eq!(
        rev_ok.loop_state.as_ref().unwrap().state,
        ReviewLoopStatus::CanMerge
    );

    // 6. Forged/unknown token fails closed everywhere.
    let bogus_token = mint_session_token().unwrap();
    assert!(matches!(
        h.writer
            .submit_task(&SubmitTaskInput {
                task_id: task_b.id.clone(),
                actor: "claude".to_string(),
                head_sha: head_sha.clone(),
                summary: "bogus".to_string(),
                session_token: Some(bogus_token),
                now: None,
            })
            .await
            .unwrap_err(),
        StoreError::NotAuthorized(_)
    ));

    let _ = h
        .admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT3_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn evidence_artifacts_and_submissions_persist_and_verify_projection_parity() {
    let Some(h) = Sprint3Harness::connect_fresh_or_skip(
        "evidence_artifacts_and_submissions_persist_and_verify_projection_parity",
    )
    .await
    else {
        return;
    };

    let task = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Artifacts & submissions parity".to_string(),
            acceptance_criteria: "- All gates pass\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let sha1 = "1".repeat(40);
    let sha2 = "2".repeat(40);

    // Record failing gate artifact for sha1, then passing gate artifact for sha2.
    let art_fail = h
        .writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: task.id.clone(),
            kind: EvidenceArtifactKind::ReviewGate,
            gate_name: "cargo-test".to_string(),
            head_sha: sha1.clone(),
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 101,
            passed: false,
            stdout_sha256: sha256_hex(b"test failed"),
            stderr_sha256: sha256_hex(b"assertion error"),
            output_snippet: "test failed: assertion error".to_string(),
            duration_ms: 420,
            actor: "review-gate".to_string(),
            review_round: Some(1),
            cwd: String::new(),
            now: None,
        })
        .await
        .unwrap();
    assert!(!art_fail.passed);
    assert_eq!(art_fail.exit_code, 101);

    // Record gate bounce -> writes structured worker feedback message.
    let bounce_msg = h
        .writer
        .record_review_gate_bounce(
            &task.id,
            &sha1,
            "review-gate",
            &["cargo-test".to_string()],
            std::slice::from_ref(&art_fail.artifact_id),
            None,
        )
        .await
        .unwrap();
    assert_eq!(bounce_msg.to_task_id, task.id);
    assert!(bounce_msg.body.contains("cargo-test"));

    // Submit sha1 then sha2 -> latest_submission returns sha2.
    let sub1 = h
        .writer
        .submit_task(&SubmitTaskInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            head_sha: sha1.clone(),
            summary: "First attempt".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    let sub2 = h
        .writer
        .submit_task(&SubmitTaskInput {
            task_id: task.id.clone(),
            actor: "claude".to_string(),
            head_sha: sha2.clone(),
            summary: "Fixed failing test".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert_ne!(sub1.submission_id, sub2.submission_id);
    let latest = h
        .reader
        .latest_submission(&task.id)
        .await
        .unwrap()
        .expect("latest submission present");
    assert_eq!(latest.submission_id, sub2.submission_id);
    assert_eq!(latest.head_sha, sha2);

    let art_pass = h
        .writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: task.id.clone(),
            kind: EvidenceArtifactKind::ReviewGate,
            gate_name: "cargo-test".to_string(),
            head_sha: sha2.clone(),
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 0,
            passed: true,
            stdout_sha256: sha256_hex(b"ok. 12 passed"),
            stderr_sha256: sha256_hex(b""),
            output_snippet: "ok. 12 passed".to_string(),
            duration_ms: 310,
            actor: "review-gate".to_string(),
            review_round: Some(1),
            cwd: String::new(),
            now: None,
        })
        .await
        .unwrap();
    assert!(art_pass.passed);

    let sha2_artifacts = h
        .reader
        .list_evidence_artifacts(&task.id, Some(&sha2), 10)
        .await
        .unwrap();
    assert_eq!(sha2_artifacts.len(), 1);
    assert_eq!(sha2_artifacts[0].artifact_id, art_pass.artifact_id);

    let all_artifacts = h
        .reader
        .list_evidence_artifacts(&task.id, None, 10)
        .await
        .unwrap();
    assert_eq!(all_artifacts.len(), 2);

    // Projection verification passes cleanly, and detects tampering in qm.task_submissions.
    let ok_report = h.reader.verify_projections().await.unwrap();
    assert!(
        ok_report.ok,
        "unexpected mismatches: {:?}",
        ok_report.mismatches
    );

    h.admin
        .execute(
            "UPDATE qm.task_submissions SET head_sha = $1 WHERE submission_id = $2",
            &[&"f".repeat(40), &sub2.submission_id],
        )
        .await
        .unwrap();
    let tampered = h.reader.verify_projections().await.unwrap();
    assert!(!tampered.ok);
    assert!(tampered
        .mismatches
        .iter()
        .any(|m| m.table == "qm.task_submissions" && m.key == sub2.submission_id));

    let _ = h
        .admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT3_LOCK_KEY])
        .await;
}
