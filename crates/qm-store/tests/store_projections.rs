use qm_store::{
    clean_posix_path, sha256_hex, AnswerMessageInput, AskQuestionInput, AttachFenceState,
    AttestCloseInput, AttestationInput, AttestedCriterionInput, BranchCleanupOutcome,
    BroadcastInput, ClaimTaskInput, CleanupOverallOutcome, CleanupTrigger, ConnectConfig,
    CreateTaskInput, CriterionEvaluation, CriterionStatus, DispatchMode, EvaluateCloseInput,
    EvaluationInput, HerdrCleanupAction, HerdrCleanupOutcome, OperatorCloseInput,
    RecordCleanupInput, RecordDispatchAttachInput, RecordDispatchFailureInput, RecordDispatchInput,
    RecordScheduleStuckInput, SendTellInput, SetHoldInput, Store, StoreError, TaskCleanupReport,
    WeakCriteriaCloseInput, WeakCriteriaInput, WorktreeCleanupOutcome, WriteStore,
    CURRENT_SCHEMA_VERSION, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, DEP_BLOCKS,
    DEP_RELATED, MIGRATIONS, TASK_KIND_COUNCIL_HELPER, TASK_KIND_REVIEW_HELPER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const PROJ_TEST_DB: &str = "quartermaster_v1_projections_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const PROJ_TEST_LOCK_KEY: i64 = 0x514d_5631_5052_4f4a;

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

struct ProjHarness {
    reader: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _driver: tokio::task::JoinHandle<()>,
}

impl ProjHarness {
    async fn connect_raw_or_skip(
        test_name: &str,
    ) -> Option<(
        ConnectConfig,
        tokio_postgres::Client,
        tokio::task::JoinHandle<()>,
    )> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, PROJ_TEST_DB)
            .await
            .expect("ensure projections test db")
        {
            eprintln!("skipping {test_name}: could not connect to scratch postgres at {host}");
            return None;
        }
        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(PROJ_TEST_DB);
        pg_cfg.user(&user);
        let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect proj admin");
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });

        admin
            .execute("SELECT pg_advisory_lock($1)", &[&PROJ_TEST_LOCK_KEY])
            .await
            .expect("acquire proj test lock");
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .expect("reset qm schema");

        let cfg = ConnectConfig::new(host, PROJ_TEST_DB, user);
        Some((cfg, admin, driver))
    }

    async fn connect_fresh_or_skip(test_name: &str) -> Option<Self> {
        let (cfg, admin, driver) = Self::connect_raw_or_skip(test_name).await?;
        let writer = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect writer unchecked");
        writer.migrate().await.expect("run migrations");
        let reader = Store::connect(cfg).await.expect("connect reader");
        Some(Self {
            reader,
            writer,
            admin,
            _driver: driver,
        })
    }
}

#[tokio::test]
async fn migration_0003_backfills_all_five_projections_and_verifies_parity() {
    let Some((cfg, admin, _driver)) =
        ProjHarness::connect_raw_or_skip("migration_0003_backfills_all_five_projections").await
    else {
        return;
    };

    // Apply ONLY migrations 0001 and 0002 to simulate an existing pre-0003 database.
    for mig in MIGRATIONS.iter().filter(|m| m.version <= 2) {
        let checksum = sha256_hex(mig.sql.as_bytes());
        admin
            .batch_execute(mig.sql)
            .await
            .expect("apply pre-0003 migration");
        admin
            .execute(
                "INSERT INTO qm.schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)",
                &[&mig.version, &mig.name, &checksum],
            )
            .await
            .expect("record pre-0003 migration");
    }

    // Seed pre-0003 tasks, events, and legacy metadata hook deliveries.
    admin
        .batch_execute(
            "
            INSERT INTO qm.close_verdicts (id, task_id, kind, actor, reason, evidence)
            VALUES ('vrd-000000000001', 't-closed1', 'operator', 'tj', 'done', '{}'::jsonb);

            INSERT INTO qm.tasks (id, title, status, repo, acceptance_criteria, close_verdict_id, close_reason, closed_at)
            VALUES
                ('t-active1', 'Active task', 'in_progress', 'repo-a', '- Ship feature', NULL, '', NULL),
                ('t-active2', 'Active task 2', 'in_progress', 'repo-a', '- Ship feature 2', NULL, '', NULL),
                ('t-closed1', 'Closed task', 'closed', 'repo-a', '- Done', 'vrd-000000000001', 'done', now() - interval '2 hours'),
                ('t-sched1',  'Scheduled stuck', 'in_progress', 'repo-a', '- Run check', NULL, '', NULL),
                ('t-sched2',  'Scheduled cleared', 'in_progress', 'repo-a', '- Run check 2', NULL, '', NULL);

            INSERT INTO qm.task_labels (task_id, label)
            VALUES
                ('t-sched1', 'schedule:daily-check'),
                ('t-sched2', 'schedule:nightly-check');

            -- Historical pre-0003 conflicting active pane binding on t-active1 (older) vs t-active2 (newer):
            -- Migration 0003 backfill must resolve the historical conflict cleanly without failing!
            INSERT INTO qm.events (event_id, schema_v, kind, entity_type, entity_id, actor, payload, created_at)
            VALUES
                ('evt-000000000001', 1, 'task.dispatched', 'task', 't-active1', 'claude',
                 '{\"agent_name\":\"t-active1\",\"agent_kind\":\"claude\",\"mode\":\"work\",\"workspace_id\":\"w1\",\"pane_id\":\"w1:p1\",\"worktree_path\":\"/wt/t-active1\",\"branch\":\"tj/a1\",\"claim_fencing\":1}'::jsonb,
                 now() - interval '30 minutes'),
                ('evt-000000000002', 1, 'task.dispatched', 'task', 't-active2', 'codex',
                 '{\"agent_name\":\"t-active2\",\"agent_kind\":\"codex\",\"mode\":\"work\",\"workspace_id\":\"w1\",\"pane_id\":\"w1:p1\",\"worktree_path\":\"/wt/t-active2\",\"branch\":\"tj/a2\",\"claim_fencing\":1}'::jsonb,
                 now() - interval '25 minutes'),
                ('evt-000000000003', 1, 'task.dispatch_failed', 'task', 't-sched1', 'codex',
                 '{\"agent_name\":\"t-sched1\",\"agent_kind\":\"codex\",\"mode\":\"work\",\"workspace_id\":\"w2\",\"pane_id\":\"w2:p1\",\"worktree_path\":\"/wt/s1\",\"branch\":\"tj/s1\",\"claim_fencing\":1,\"error\":\"timeout\"}'::jsonb,
                 now() - interval '20 minutes'),
                ('evt-000000000004', 1, 'task.dispatched', 'task', 't-closed1', 'claude',
                 '{\"agent_name\":\"t-closed1\",\"agent_kind\":\"claude\",\"mode\":\"work\",\"workspace_id\":\"w3\",\"pane_id\":\"w3:p1\",\"worktree_path\":\"/wt/c1\",\"branch\":\"tj/c1\",\"claim_fencing\":1}'::jsonb,
                 now() - interval '3 hours'),
                ('evt-000000000005', 1, 'task.closed', 'task', 't-closed1', 'tj',
                 '{\"verdict_id\":\"vrd-000000000001\",\"kind\":\"operator\",\"reason\":\"done\"}'::jsonb,
                 now() - interval '2 hours'),
                ('evt-000000000006', 1, 'task.cleanup', 'task', 't-closed1', 'tj',
                 '{\"outcome\":\"skipped_live_worker\",\"dispatch_event_id\":\"evt-000000000004\",\"herdr\":[{\"action\":\"skipped_live_worker\",\"workspace_id\":\"w3\",\"pane_id\":\"w3:p1\",\"reason\":\"worker alive\"}],\"worktree\":{\"action\":\"skipped_live_worker\",\"reason\":\"worker alive\"},\"branch\":{\"action\":\"skipped_live_worker\",\"reason\":\"worker alive\"}}'::jsonb,
                 now() - interval '1 hour'),
                ('evt-000000000007', 1, 'task.verify_failed', 'task', 't-active1', 'reviewer:codex',
                 '{\"outcome\":\"failed\",\"derived\":false,\"criteria_digest\":\"aaa\",\"context_digest\":\"old_ctx\",\"criteria\":[],\"passed_criteria\":[],\"failed_criteria\":[],\"blocked_criteria\":[],\"reason\":\"failed\",\"awaiting_attestation\":false}'::jsonb,
                 now() - interval '15 minutes'),
                ('evt-000000000008', 1, 'task.verify_unverifiable', 'task', 't-active2', 'reviewer:codex',
                 '{\"outcome\":\"unverifiable\",\"derived\":false,\"criteria_digest\":\"bbb\",\"context_digest\":\"ctx_b\",\"criteria\":[],\"passed_criteria\":[],\"failed_criteria\":[],\"blocked_criteria\":[{\"criterion\":\"Ship feature 2\",\"blocked_by\":\"no creds\"}],\"reason\":\"blocked\",\"awaiting_attestation\":true}'::jsonb,
                 now() - interval '10 minutes'),
                ('evt-000000000009', 1, 'schedule.stuck', 'task', 't-sched1', 'reconciler',
                 '{\"schedule_name\":\"daily-check\",\"reason_code\":\"worker_idle_unready\",\"summary\":\"idle without ready note\"}'::jsonb,
                 now() - interval '8 minutes'),
                ('evt-000000000010', 1, 'schedule.stuck', 'task', 't-sched2', 'reconciler',
                 '{\"schedule_name\":\"nightly-check\",\"reason_code\":\"worker_exited\",\"summary\":\"worker exited\"}'::jsonb,
                 now() - interval '7 minutes'),
                ('evt-000000000011', 1, 'schedule.stuck_cleared', 'task', 't-sched2', 'reconciler',
                 '{\"reason\":\"resumed\"}'::jsonb,
                 now() - interval '5 minutes');

            INSERT INTO qm.messages (id, kind, state, from_task_id, from_actor, to_task_id, body, default_action, answer_body, answered_by, answered_at, deadline_at, metadata)
            VALUES (
                'msg-000000000001', 'question', 'answered', 't-active1', 'claude', 't-active2',
                'Which endpoint?', 'Use v1', 'Use v2', 'codex', now() - interval '5 minutes', now() + interval '30 minutes',
                '{\"hook_delivered_by_task\":{\"t-active2\":\"2026-12-25T10:00:00Z\"},\"answer_hook_delivered_by_task\":{\"t-active1\":\"2026-12-25T10:05:00Z\"}}'::jsonb
            );
            ",
        )
        .await
        .expect("seed pre-0003 fixture");

    // Apply migration 0003 now!
    let writer = WriteStore::connect_unchecked(cfg.clone())
        .await
        .expect("connect writer");
    let status = writer.migrate().await.expect("apply migrations");
    assert_eq!(
        status.versions,
        (1..=CURRENT_SCHEMA_VERSION).collect::<Vec<_>>()
    );
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);

    let reader = Store::connect(cfg).await.expect("connect reader");

    // Verify projections match event/message replay 100%.
    let report = reader
        .verify_projections()
        .await
        .expect("verify projections");
    assert!(
        report.ok,
        "expected clean parity after migration 0003 backfill, got mismatches: {:?}",
        report.mismatches
    );
    assert_eq!(report.tables.len(), 6);

    // Check catchup reads from projections cleanly.
    let catchup = reader.catchup().await.expect("catchup");
    assert_eq!(catchup.pending_cleanups.len(), 1);
    assert_eq!(catchup.pending_cleanups[0].task_id, "t-closed1");
    assert_eq!(
        catchup.pending_cleanups[0].outcome,
        CleanupOverallOutcome::SkippedLiveWorker
    );
    assert!(catchup
        .stuck_scheduled_tasks
        .iter()
        .any(|s| s.task_id == "t-sched1" && s.reason_code == "worker_idle_unready"));
    assert!(!catchup
        .stuck_scheduled_tasks
        .iter()
        .any(|s| s.task_id == "t-sched2"));

    // Verify pane lookup reads directly from qm.task_dispatches.
    let pane_hits = reader
        .list_dispatches_by_pane_ids(&["w1:p1".to_string(), "w3:p1".to_string()])
        .await
        .expect("list_dispatches_by_pane_ids");
    assert_eq!(pane_hits.len(), 2);
    let w1 = pane_hits.iter().find(|d| d.pane_id == "w1:p1").unwrap();
    assert_eq!(w1.task_id, "t-active2");
    let w3 = pane_hits.iter().find(|d| d.pane_id == "w3:p1").unwrap();
    assert_eq!(w3.task_id, "t-closed1");

    // Tamper with a projection row and confirm verify_projections catches it!
    admin
        .execute(
            "UPDATE qm.task_schedule_alerts SET active = FALSE WHERE task_id = 't-sched1'",
            &[],
        )
        .await
        .expect("tamper alert projection");
    let tampered = reader
        .verify_projections()
        .await
        .expect("verify tampered projections");
    assert!(!tampered.ok);
    assert!(tampered
        .mismatches
        .iter()
        .any(|m| m.table == "qm.task_schedule_alerts" && m.key == "t-sched1"));
}

#[tokio::test]
async fn transactional_projections_maintain_parity_across_full_lifecycle() {
    let Some(h) = ProjHarness::connect_fresh_or_skip(
        "transactional_projections_maintain_parity_across_full_lifecycle",
    )
    .await
    else {
        return;
    };

    // Confirm required indexes exist in pg_indexes.
    let idx_rows = h
        .admin
        .query(
            "SELECT indexname FROM pg_indexes WHERE schemaname = 'qm'",
            &[],
        )
        .await
        .expect("query pg_indexes");
    let idx_names: Vec<String> = idx_rows.into_iter().map(|r| r.get(0)).collect();
    for required in [
        "idx_qm_dispatches_live_pane",
        "idx_qm_dispatches_live_worktree",
        "idx_qm_task_cleanup_pending",
        "idx_qm_task_verification_awaiting",
        "idx_qm_task_schedule_alerts_active",
        "idx_qm_message_deliveries_recipient",
        "idx_qm_messages_lease_id",
        "idx_qm_events_lease_id",
    ] {
        assert!(
            idx_names.iter().any(|n| n == required),
            "missing required index {required} in {idx_names:?}"
        );
    }

    let t1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task one".to_string(),
            acceptance_criteria: "- Criterion A".to_string(),
            repo: Some("repo-a".to_string()),
            labels: vec!["schedule:nightly".to_string()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let t2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Task two".to_string(),
            acceptance_criteria: "- Criterion B".to_string(),
            repo: Some("repo-a".to_string()),
            parent: Some(t1.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Dispatch failure -> successful dispatch -> weak -> failed -> unverifiable -> attested close -> cleanup.
    let cl = h
        .writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: None,
        })
        .await
        .unwrap();
    h.writer
        .record_dispatch_failure(&RecordDispatchFailureInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            agent_name: t1.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: None,
            worktree_path: "/wt/t1".to_string(),
            branch: "tj/t1".to_string(),
            claim_fencing: cl.fencing,
            stage: "readiness".to_string(),
            attempts: 2,
            retries: Default::default(),
            error: "agent not ready".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert!(h
        .writer
        .latest_dispatch_failure(&t1.id)
        .await
        .unwrap()
        .is_some());

    let disp = h
        .writer
        .record_dispatch(&RecordDispatchInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            agent_name: t1.id.clone(),
            agent_kind: "claude".to_string(),
            model: Some("sonnet".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p2".to_string(),
            tab_id: Some("w1:t2".to_string()),
            worktree_path: "/wt/t1".to_string(),
            branch: "tj/t1".to_string(),
            claim_fencing: cl.fencing,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        })
        .await
        .unwrap();

    // Stuck alert -> clear.
    assert!(h
        .writer
        .record_schedule_stuck_transition(&RecordScheduleStuckInput {
            task_id: t1.id.clone(),
            schedule_name: "nightly".to_string(),
            reason_code: "worker_idle".to_string(),
            summary: "idle".to_string(),
            pane_state: Some("idle".to_string()),
            review_round: None,
            actor: "reconciler".to_string(),
            now: None,
        })
        .await
        .unwrap());
    // Deduplication works via projection.
    assert!(!h
        .writer
        .record_schedule_stuck_transition(&RecordScheduleStuckInput {
            task_id: t1.id.clone(),
            schedule_name: "nightly".to_string(),
            reason_code: "worker_idle".to_string(),
            summary: "idle again".to_string(),
            pane_state: Some("idle".to_string()),
            review_round: None,
            actor: "reconciler".to_string(),
            now: None,
        })
        .await
        .unwrap());
    assert!(h
        .writer
        .clear_schedule_stuck_if_active(&t1.id, "reconciler", "resumed", None)
        .await
        .unwrap());

    // Messaging + broadcast + hook drain writes to qm.message_deliveries without mutating metadata JSONB.
    let tell = h
        .writer
        .send_tell(&SendTellInput {
            to_task_id: t2.id.clone(),
            from_task_id: Some(t1.id.clone()),
            from_actor: "claude".to_string(),
            body: "Check API contract".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    let bcast = h
        .writer
        .send_broadcast(&BroadcastInput {
            plan_task_id: t1.id.clone(),
            from_task_id: Some(t1.id.clone()),
            from_actor: "coord".to_string(),
            body: "Freeze schema".to_string(),
            ttl_seconds: None,
            urgent: true,
            now: None,
        })
        .await
        .unwrap();
    let q = h
        .writer
        .ask_question(&AskQuestionInput {
            to_task_id: t1.id.clone(),
            from_task_id: Some(t2.id.clone()),
            from_actor: "codex".to_string(),
            question: "Use v2?".to_string(),
            default_action: "Use v1".to_string(),
            within_seconds: None,
            urgent: false,
            now: None,
        })
        .await
        .unwrap();
    h.writer
        .answer_message(&AnswerMessageInput {
            message_id: q.id.clone(),
            actor: "claude".to_string(),
            answer: "Yes, use v2".to_string(),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();

    let drain1 = h
        .writer
        .drain_hook_messages(&t2.id, Some("codex"), false, "codex", "post-tool-use", None)
        .await
        .unwrap();
    assert_eq!(drain1.items.len(), 3); // tell + broadcast + answer
    let drain2 = h
        .writer
        .drain_hook_messages(&t2.id, Some("codex"), false, "codex", "post-tool-use", None)
        .await
        .unwrap();
    assert!(drain2.items.is_empty());

    // Ensure metadata JSONB was NOT mutated for broadcast/tell.
    let meta_row = h
        .admin
        .query_one(
            "SELECT metadata::text FROM qm.messages WHERE id = $1",
            &[&bcast.id],
        )
        .await
        .unwrap();
    let meta_text: String = meta_row.get(0);
    assert!(
        !meta_text.contains("hook_delivered_by_task"),
        "expected hook delivery to live in qm.message_deliveries, not metadata: {meta_text}"
    );
    let deliv_count: i64 = h
        .admin
        .query_one(
            "SELECT COUNT(*) FROM qm.message_deliveries WHERE message_id = ANY($1)",
            &[&vec![tell.id.clone(), bcast.id.clone(), q.id.clone()]],
        )
        .await
        .unwrap()
        .get(0);
    assert_eq!(deliv_count, 3);

    // Verification lifecycle: weak -> failed -> add evidence -> unverifiable -> catchup sees awaiting -> attested close -> cleanup.
    h.writer
        .record_weak_criteria(&WeakCriteriaCloseInput {
            task_id: t1.id.clone(),
            actor: "reviewer:codex".to_string(),
            reason: "needs test".to_string(),
            weak: WeakCriteriaInput {
                why: "too vague".to_string(),
                suggest: vec!["Add unit test".to_string()],
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    h.writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: t1.id.clone(),
            actor: "reviewer:codex".to_string(),
            reason: "failed first".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Criterion A".to_string(),
                    status: CriterionStatus::Failed,
                    evidence: "test failed".to_string(),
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
    // Change evidence pointer so context_digest changes, then evaluate unverifiable.
    h.writer
        .add_note(&t1.id, "claude", "RAN: cargo test -> ok")
        .await
        .unwrap();
    let unv = h
        .writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: t1.id.clone(),
            actor: "reviewer:codex".to_string(),
            reason: "needs manual check".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Criterion A".to_string(),
                    status: CriterionStatus::Blocked,
                    evidence: String::new(),
                    source: String::new(),
                    blocked_by: "no prod creds".to_string(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    assert!(unv.pending_attestation.is_some());

    // Catchup surfaces awaiting attestation via projection without N+1.
    let catchup = h.reader.catchup().await.unwrap();
    assert_eq!(catchup.awaiting_attestation.len(), 1);
    assert_eq!(catchup.awaiting_attestation[0].task_id, t1.id);

    // Prime returns matching pending_attestation and latest_dispatch.
    let prime = h.reader.task_prime_data(&t1.id, 20, None).await.unwrap();
    assert!(prime.pending_attestation.is_some());
    assert_eq!(
        prime.latest_dispatch.as_ref().map(|d| d.event_id.as_str()),
        Some(disp.event_id.as_str())
    );

    // Move back from needs_me (set by record_dispatch_failure) to in_progress,
    // then attest close -> record pending cleanup -> record terminal cleaned.
    h.writer
        .set_status(&t1.id, "in_progress", "tj")
        .await
        .unwrap();
    h.writer
        .attest_close(&AttestCloseInput {
            task_id: t1.id.clone(),
            actor: "tj".to_string(),
            reason: "verified manually".to_string(),
            attestation: AttestationInput {
                criteria: vec![AttestedCriterionInput {
                    criterion: "Criterion A".to_string(),
                    evidence: "checked UI".to_string(),
                    source: "manual".to_string(),
                }],
            },
            caller_worker_task: None,
            session_token: None,
            now: None,
        })
        .await
        .unwrap();

    h.writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t1.id.clone(),
            actor: "tj".to_string(),
            report: TaskCleanupReport {
                task_id: t1.id.clone(),
                task_title: Some(t1.title.clone()),
                trigger: CleanupTrigger::PostClose,
                dry_run: false,
                noop: false,
                record_suppressed: false,
                outcome: CleanupOverallOutcome::SkippedLiveWorker,
                dispatch_event_id: Some(disp.event_id.clone()),
                dispatches_evaluated: 1,
                herdr: vec![HerdrCleanupOutcome {
                    action: HerdrCleanupAction::SkippedLiveWorker,
                    workspace_id: Some("w1".to_string()),
                    pane_id: Some("w1:p2".to_string()),
                    agent_name: Some(t1.id.clone()),
                    live_agent_status: Some("idle".to_string()),
                    shared_workspace: false,
                    reason: "within grace".to_string(),
                }],
                worktree: WorktreeCleanupOutcome::not_applicable("skipped"),
                branch: BranchCleanupOutcome::not_applicable("skipped"),
                event_id: None,
                note_seq: None,
                warnings: Vec::new(),
            },
            now: None,
        })
        .await
        .unwrap();

    let c2 = h.reader.catchup().await.unwrap();
    assert_eq!(c2.pending_cleanups.len(), 1);
    assert_eq!(c2.pending_cleanups[0].task_id, t1.id);

    h.writer
        .record_cleanup(&RecordCleanupInput {
            task_id: t1.id.clone(),
            actor: "tj".to_string(),
            report: TaskCleanupReport {
                task_id: t1.id.clone(),
                task_title: Some(t1.title.clone()),
                trigger: CleanupTrigger::Sweep,
                dry_run: false,
                noop: false,
                record_suppressed: false,
                outcome: CleanupOverallOutcome::Cleaned,
                dispatch_event_id: Some(disp.event_id.clone()),
                dispatches_evaluated: 1,
                herdr: vec![HerdrCleanupOutcome {
                    action: HerdrCleanupAction::WorkspaceClosed,
                    workspace_id: Some("w1".to_string()),
                    pane_id: Some("w1:p2".to_string()),
                    agent_name: Some(t1.id.clone()),
                    live_agent_status: None,
                    shared_workspace: false,
                    reason: "closed".to_string(),
                }],
                worktree: WorktreeCleanupOutcome::not_applicable("gone"),
                branch: BranchCleanupOutcome::not_applicable("gone"),
                event_id: None,
                note_seq: None,
                warnings: Vec::new(),
            },
            now: None,
        })
        .await
        .unwrap();

    let c3 = h.reader.catchup().await.unwrap();
    assert!(c3.pending_cleanups.is_empty());

    // Final parity check across ALL 5 projection tables.
    let verify = h.reader.verify_projections().await.unwrap();
    assert!(
        verify.ok,
        "projection parity failed after full lifecycle: {:?}",
        verify.mismatches
    );
}

#[tokio::test]
async fn concurrent_dispatch_attach_cannot_double_bind_pane_or_worktree() {
    let Some(h) = ProjHarness::connect_fresh_or_skip(
        "concurrent_dispatch_attach_cannot_double_bind_pane_or_worktree",
    )
    .await
    else {
        return;
    };

    let t1 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Race task 1".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let t2 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Race task 2".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 1. Concurrent attach_dispatch targeting the SAME pane_id from two tasks.
    let req1 = RecordDispatchAttachInput {
        dispatch: RecordDispatchInput {
            task_id: t1.id.clone(),
            actor: "claude".to_string(),
            agent_name: t1.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w99".to_string(),
            pane_id: "w99:p1".to_string(),
            tab_id: Some("w99:t1".to_string()),
            worktree_path: "/data/worktrees/repo/race-1".to_string(),
            branch: "tj/r1".to_string(),
            claim_fencing: 0,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        },
        ttl_seconds: None,
        fence: AttachFenceState::armed(Some(1234), "QUARTERMASTER_TASK matched"),
    };
    let req2 = RecordDispatchAttachInput {
        dispatch: RecordDispatchInput {
            task_id: t2.id.clone(),
            actor: "codex".to_string(),
            agent_name: t2.id.clone(),
            agent_kind: "codex".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w99".to_string(),
            pane_id: "w99:p1".to_string(),
            tab_id: Some("w99:t1".to_string()),
            worktree_path: "/data/worktrees/repo/race-2".to_string(),
            branch: "tj/r2".to_string(),
            claim_fencing: 0,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        },
        ttl_seconds: None,
        fence: AttachFenceState::armed(Some(1235), "QUARTERMASTER_TASK matched"),
    };

    let (r1, r2) = tokio::join!(
        h.writer.attach_dispatch(&req1),
        h.writer.attach_dispatch(&req2)
    );
    let winner_id = match (&r1, &r2) {
        (Ok(_), Err(StoreError::Conflict(_))) => t1.id.clone(),
        (Err(StoreError::Conflict(_)), Ok(_)) => t2.id.clone(),
        other => panic!("expected exactly one Ok and one Conflict for pane race, got {other:?}"),
    };

    // 2. Concurrent worktree binding race (with trailing slash normalization).
    let t3 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Race task 3".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let t4 = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Race task 4".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let wt_req3 = RecordDispatchAttachInput {
        dispatch: RecordDispatchInput {
            task_id: t3.id.clone(),
            actor: "claude".to_string(),
            agent_name: t3.id.clone(),
            agent_kind: "claude".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w100".to_string(),
            pane_id: "w100:p1".to_string(),
            tab_id: None,
            worktree_path: "/data/worktrees/repo/shared-wt".to_string(),
            branch: "tj/r3".to_string(),
            claim_fencing: 0,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        },
        ttl_seconds: None,
        fence: AttachFenceState::armed(Some(2000), "ok"),
    };
    let wt_req4 = RecordDispatchAttachInput {
        dispatch: RecordDispatchInput {
            task_id: t4.id.clone(),
            actor: "codex".to_string(),
            agent_name: t4.id.clone(),
            agent_kind: "codex".to_string(),
            model: None,
            mode: DispatchMode::Work,
            workspace_id: "w101".to_string(),
            pane_id: "w101:p1".to_string(),
            tab_id: None,
            worktree_path: "/data/worktrees/repo/shared-wt/".to_string(),
            branch: "tj/r4".to_string(),
            claim_fencing: 0,
            retries: Default::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: None,
        },
        ttl_seconds: None,
        fence: AttachFenceState::armed(Some(2001), "ok"),
    };
    let (r3, r4) = tokio::join!(
        h.writer.attach_dispatch(&wt_req3),
        h.writer.attach_dispatch(&wt_req4)
    );
    assert!(
        matches!(
            (&r3, &r4),
            (Ok(_), Err(StoreError::Conflict(_))) | (Err(StoreError::Conflict(_)), Ok(_))
        ),
        "expected exactly one Ok and one Conflict for worktree race, got ({r3:?}, {r4:?})"
    );

    // 3. Closing the winning task detaches its live binding so the loser can bind the pane!
    h.writer
        .close_by_operator(&OperatorCloseInput {
            task_id: winner_id.clone(),
            actor: "tj".to_string(),
            reason: "done".to_string(),
            session_token: None,
            now: None,
        })
        .await
        .unwrap();
    let retry_req = if winner_id == t1.id { &req2 } else { &req1 };
    h.writer
        .attach_dispatch(retry_req)
        .await
        .expect("pane must be bindable once prior owner closes");

    assert!(h.reader.verify_projections().await.unwrap().ok);
}

#[tokio::test]
async fn concurrent_add_dep_cannot_create_write_skew_cycle() {
    let Some(h) =
        ProjHarness::connect_fresh_or_skip("concurrent_add_dep_cannot_create_write_skew_cycle")
            .await
    else {
        return;
    };

    // Run 10 rounds of concurrent opposing add_dep(A, B) vs add_dep(B, A).
    for round in 0..10 {
        let a = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Cycle A {round}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let b = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Cycle B {round}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        let (r1, r2) = tokio::join!(
            h.writer.add_dep(&a.id, &b.id, Some(DEP_BLOCKS), "tj"),
            h.writer.add_dep(&b.id, &a.id, Some(DEP_BLOCKS), "tj"),
        );

        assert!(
            matches!(
                (&r1, &r2),
                (Ok(()), Err(StoreError::Conflict(_))) | (Err(StoreError::Conflict(_)), Ok(()))
            ),
            "round {round}: concurrent opposing add_dep must never both succeed: ({r1:?}, {r2:?})"
        );
    }

    // Also test 3-node concurrent cycle race (A->B, B->C, C->A).
    for round in 0..5 {
        let a = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Tri A {round}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let b = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Tri B {round}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();
        let c = h
            .writer
            .create_task(&CreateTaskInput {
                title: format!("Tri C {round}"),
                actor: "tj".to_string(),
                ..Default::default()
            })
            .await
            .unwrap();

        let (r1, r2, r3) = tokio::join!(
            h.writer.add_dep(&a.id, &b.id, Some(DEP_BLOCKS), "tj"),
            h.writer.add_dep(&b.id, &c.id, Some(DEP_BLOCKS), "tj"),
            h.writer.add_dep(&c.id, &a.id, Some(DEP_BLOCKS), "tj"),
        );
        let ok_count = [&r1, &r2, &r3].iter().filter(|r| r.is_ok()).count();
        let conflict_count = [&r1, &r2, &r3]
            .iter()
            .filter(|r| matches!(r, Err(StoreError::Conflict(_))))
            .count();
        assert_eq!(
            ok_count, 2,
            "round {round}: expected 2 ok edges, got ({r1:?}, {r2:?}, {r3:?})"
        );
        assert_eq!(
            conflict_count, 1,
            "round {round}: expected 1 cycle conflict"
        );
    }

    // Verify globally via SQL that ZERO blocks cycles exist in qm.task_dependencies.
    let cycle_row = h
        .admin
        .query_opt(
            "WITH RECURSIVE walk(start_id, curr_id, depth) AS ( \
                 SELECT task_id, depends_on_task_id, 1 \
                 FROM qm.task_dependencies \
                 WHERE dep_type = 'blocks' AND depends_on_task_id IS NOT NULL \
                 UNION ALL \
                 SELECT w.start_id, d.depends_on_task_id, w.depth + 1 \
                 FROM walk w \
                 JOIN qm.task_dependencies d ON d.task_id = w.curr_id \
                 WHERE d.dep_type = 'blocks' AND d.depends_on_task_id IS NOT NULL \
                   AND w.depth < 16 AND w.curr_id <> w.start_id \
             ) \
             SELECT start_id FROM walk WHERE curr_id = start_id LIMIT 1",
            &[],
        )
        .await
        .expect("check global blocks cycles");
    assert!(cycle_row.is_none(), "blocks cycle detected in database!");
}

#[tokio::test]
async fn ready_tasks_view_respects_external_blockers_claims_parent_holds_and_helper_kinds() {
    let Some(h) = ProjHarness::connect_fresh_or_skip(
        "ready_tasks_view_respects_external_blockers_claims_parent_holds_and_helper_kinds",
    )
    .await
    else {
        return;
    };

    // 1. Ordinary ready tasks in repo-a and repo-b.
    let ready_a = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Ready A".to_string(),
            repo: Some("repo-a".to_string()),
            priority: Some(1),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let ready_b = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Ready B".to_string(),
            repo: Some("repo-b".to_string()),
            priority: Some(2),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 2. External `blocks` dependency hides task from ready_tasks AND blocks dispatch preflight!
    let ext_blocked = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Externally blocked".to_string(),
            repo: Some("repo-a".to_string()),
            blocked_by: vec!["external:linear:INF-999".to_string()],
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let preflight_err = h
        .writer
        .preflight_dispatch(&ext_blocked.id, "claude", None)
        .await
        .expect_err("dispatch preflight must refuse external blocks dependency");
    assert!(matches!(preflight_err, StoreError::Conflict(_)));

    // External `related` dependency does NOT block readiness.
    let ext_related = h
        .writer
        .create_task(&CreateTaskInput {
            title: "External related".to_string(),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .add_dep(
            &ext_related.id,
            "external:linear:INF-100",
            Some(DEP_RELATED),
            "tj",
        )
        .await
        .unwrap();

    // 3. Open task created with `claimed_by` is excluded; expired claim is included.
    let claimed_open = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Claimed open".to_string(),
            repo: Some("repo-a".to_string()),
            claimed_by: Some("claude".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let expired_claim_open = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Expired claim open".to_string(),
            repo: Some("repo-a".to_string()),
            claimed_by: Some("claude".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.admin
        .execute(
            "UPDATE qm.tasks SET status = 'open', claim_expires_at = now() - interval '10 minutes' WHERE id = $1",
            &[&expired_claim_open.id],
        )
        .await
        .unwrap();

    // 4. Child and grandchild under a held parent are excluded; unholding parent exposes them.
    let held_parent = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Held epic".to_string(),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let child_of_held = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Child under held epic".to_string(),
            parent: Some(held_parent.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let grandchild_of_held = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Grandchild under held epic".to_string(),
            parent: Some(child_of_held.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .set_hold(&SetHoldInput {
            task_id: held_parent.id.clone(),
            reason: "wait for design".to_string(),
            by_actor: "tj".to_string(),
            until: None,
            now: None,
        })
        .await
        .unwrap();

    // 5. Child under a `blocked` parent is excluded.
    let blocked_parent = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Blocked epic".to_string(),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    h.writer
        .set_status(&blocked_parent.id, "blocked", "tj")
        .await
        .unwrap();
    let child_of_blocked = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Child under blocked epic".to_string(),
            parent: Some(blocked_parent.id.clone()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // 6. Helper task kinds are excluded.
    let review_helper = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Review helper".to_string(),
            task_kind: Some(TASK_KIND_REVIEW_HELPER.to_string()),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let council_helper = h
        .writer
        .create_task(&CreateTaskInput {
            title: "Council helper".to_string(),
            task_kind: Some(TASK_KIND_COUNCIL_HELPER.to_string()),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let all_ready: Vec<String> = h
        .reader
        .list_ready_tasks(100)
        .await
        .unwrap()
        .into_iter()
        .map(|t| t.id)
        .collect();

    assert!(all_ready.contains(&ready_a.id));
    assert!(all_ready.contains(&ready_b.id));
    assert!(all_ready.contains(&ext_related.id));
    assert!(all_ready.contains(&expired_claim_open.id));

    assert!(!all_ready.contains(&ext_blocked.id));
    assert!(!all_ready.contains(&claimed_open.id));
    assert!(!all_ready.contains(&held_parent.id));
    assert!(!all_ready.contains(&child_of_held.id));
    assert!(!all_ready.contains(&grandchild_of_held.id));
    assert!(!all_ready.contains(&blocked_parent.id));
    assert!(!all_ready.contains(&child_of_blocked.id));
    assert!(!all_ready.contains(&review_helper.id));
    assert!(!all_ready.contains(&council_helper.id));

    // Repo-filtered ready tasks.
    let repo_b_ready: Vec<String> = h
        .reader
        .list_ready_tasks_filtered(Some("repo-b"), 100)
        .await
        .unwrap()
        .into_iter()
        .map(|t| t.id)
        .collect();
    assert_eq!(repo_b_ready, vec![ready_b.id.clone()]);

    // Clearing the parent hold exposes parent, child, and grandchild.
    h.writer.clear_hold(&held_parent.id, "tj").await.unwrap();
    let after_unhold: Vec<String> = h
        .reader
        .list_ready_tasks(100)
        .await
        .unwrap()
        .into_iter()
        .map(|t| t.id)
        .collect();
    assert!(after_unhold.contains(&held_parent.id));
    assert!(after_unhold.contains(&child_of_held.id));
    assert!(after_unhold.contains(&grandchild_of_held.id));

    // Removing the external blocker makes ext_blocked ready!
    h.writer
        .remove_dep(&ext_blocked.id, "external:linear:INF-999", None, "tj")
        .await
        .unwrap();
    let after_ext_rm: Vec<String> = h
        .reader
        .list_ready_tasks(100)
        .await
        .unwrap()
        .into_iter()
        .map(|t| t.id)
        .collect();
    assert!(after_ext_rm.contains(&ext_blocked.id));
}

#[tokio::test]
async fn cleanup_sweep_advisory_lock_serializes_concurrent_sweeps() {
    let Some(h) = ProjHarness::connect_fresh_or_skip(
        "cleanup_sweep_advisory_lock_serializes_concurrent_sweeps",
    )
    .await
    else {
        return;
    };

    let lock1 = h
        .writer
        .try_acquire_cleanup_sweep_lock()
        .await
        .expect("acquire first cleanup sweep lock")
        .expect("first cleanup sweep lock must succeed");

    // Second concurrent acquire fails fast with Ok(None).
    let lock2 = h
        .writer
        .try_acquire_cleanup_sweep_lock()
        .await
        .expect("try second cleanup sweep lock");
    assert!(
        lock2.is_none(),
        "second cleanup sweep lock must return None while first is held"
    );

    // Releasing the first lock allows a subsequent sweep to acquire it cleanly.
    lock1.release().await;
    let lock3 = h
        .writer
        .try_acquire_cleanup_sweep_lock()
        .await
        .expect("acquire cleanup sweep lock after release")
        .expect("lock must succeed after release");
    lock3.release().await;
}
