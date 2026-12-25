//! Postgres-backed integration tests for Sprint 5 Frontier capabilities:
//! - T3.1: Cryptographic command receipts (`qm.evidence_artifacts`, `receipt_sha256`)
//!   bound to `CriterionEvaluation.source` and `evaluation_context_digest`
//! - T3.2: Speculative multi-candidate runs (`qm.candidate_runs`, `qm.candidates`)
//! - T3.3: Structured OTel/JSONL task traces & offline replay eval harness
//! - T3.4: Rich checkpoint/resume handoff metadata (`HandoffCheckpoint`)

use std::time::{Duration, UNIX_EPOCH};

use qm_store::{
    build_task_trace, clean_posix_path, evaluate_replay_corpus, hash_session_token,
    mint_session_token, render_trace_jsonl, render_trace_otel_json, sha256_hex,
    verify_evidence_artifact_receipt, CandidateRunState, CandidateState, ClaimTaskInput,
    ConnectConfig, CreateCandidateRunInput, CreateTaskInput, CriterionEvaluation, CriterionStatus,
    DispatchMode, DispatchRetrySummary, EvaluateCloseInput, EvaluationInput, EvidenceArtifactKind,
    HandoffCheckpoint, HandoffInput, PickupHandoffInput, RecordCandidateGateInput,
    RecordCandidateInput, RecordDispatchInput, RecordEvidenceArtifactInput, RequestReviewInput,
    ReviewVerdictInput, SelectCandidateWinnerInput, SessionRole, Store, StoreError, WriteStore,
    CURRENT_SCHEMA_VERSION, DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const SPRINT5_TEST_DB: &str = "quartermaster_v1_sprint5_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const SPRINT5_LOCK_KEY: i64 = 0x514d_5631_5350_5235;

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
    let mut cfg = PgConfig::new();
    cfg.host(host).user(user).dbname("postgres");
    let (client, conn) = cfg
        .connect(NoTls)
        .await
        .map_err(|e| format!("connect postgres at {host}: {e}"))?;
    tokio::spawn(async move {
        let _ = conn.await;
    });
    client
        .execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
        .await
        .map_err(|e| format!("lock db creation: {e}"))?;
    let exists = client
        .query_opt("SELECT 1 FROM pg_database WHERE datname = $1", &[&dbname])
        .await
        .map_err(|e| format!("check database {dbname}: {e}"))?
        .is_some();
    if !exists {
        client
            .batch_execute(&format!("CREATE DATABASE \"{dbname}\""))
            .await
            .map_err(|e| format!("create database {dbname}: {e}"))?;
    }
    let _ = client
        .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
        .await;
    Ok(true)
}

async fn setup_store(test_name: &str) -> Option<(tokio_postgres::Client, Store, WriteStore)> {
    let (host, user) = scratch_socket_or_skip(test_name)?;
    ensure_database(&host, &user, SPRINT5_TEST_DB)
        .await
        .expect("create sprint5 test db");

    let mut admin_cfg = PgConfig::new();
    admin_cfg.host(&host).user(&user).dbname(SPRINT5_TEST_DB);
    let (admin, conn) = admin_cfg.connect(NoTls).await.expect("connect sprint5 db");
    tokio::spawn(async move {
        let _ = conn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&SPRINT5_LOCK_KEY])
        .await
        .expect("acquire sprint5 test lock");
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE;")
        .await
        .expect("reset schema");

    let conn_cfg = ConnectConfig {
        host: host.clone(),
        user: user.clone(),
        dbname: SPRINT5_TEST_DB.to_string(),
        max_pool_size: 4,
    };
    let unchecked = WriteStore::connect_unchecked(conn_cfg.clone())
        .await
        .expect("connect unchecked writer");
    let status = unchecked
        .migrate()
        .await
        .expect("run migrations 0001..0006");
    assert_eq!(status.max_version, CURRENT_SCHEMA_VERSION);
    let writer = WriteStore::connect(conn_cfg.clone())
        .await
        .expect("connect writer");
    let reader = Store::connect(conn_cfg).await.expect("connect reader");

    Some((admin, reader, writer))
}

#[tokio::test]
async fn t3_1_command_receipts_bind_to_criterion_source_and_context_digest() {
    let Some((admin, reader, writer)) =
        setup_store("t3_1_command_receipts_bind_to_criterion_source_and_context_digest").await
    else {
        return;
    };

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Verify receipt binding".to_string(),
            acceptance_criteria: "- All unit tests pass\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let other_task = writer
        .create_task(&CreateTaskInput {
            title: "Other task".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let prime_before = reader.task_prime_data(&task.id, 10, None).await.unwrap();

    // Record a failing command receipt and a passing command receipt.
    let head = "a".repeat(40);
    let art_fail = writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: task.id.clone(),
            kind: EvidenceArtifactKind::CommandReceipt,
            gate_name: "unit".to_string(),
            head_sha: head.clone(),
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 101,
            passed: false,
            stdout_sha256: sha256_hex(b"FAILED"),
            stderr_sha256: sha256_hex(b"err"),
            output_snippet: "FAILED".to_string(),
            duration_ms: 150,
            actor: "claude".to_string(),
            review_round: None,
            cwd: "/tmp/wt".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(art_fail.receipt_sha256.len(), 64);
    assert!(verify_evidence_artifact_receipt(&art_fail).unwrap());

    let fetched = reader
        .get_evidence_artifact(&art_fail.artifact_id)
        .await
        .unwrap();
    assert_eq!(fetched, art_fail);

    // Context digest changes when a command receipt is recorded.
    let prime_after = reader.task_prime_data(&task.id, 10, None).await.unwrap();
    assert_ne!(prime_before.context_digest, prime_after.context_digest);
    assert!(prime_after
        .evidence_pointers
        .artifact_ids
        .contains(&art_fail.artifact_id));

    // Record an artifact on a DIFFERENT task to verify cross-task isolation.
    let other_art = writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: other_task.id.clone(),
            kind: EvidenceArtifactKind::CommandReceipt,
            gate_name: String::new(),
            head_sha: head.clone(),
            command: "true".to_string(),
            argv: vec!["true".to_string()],
            exit_code: 0,
            passed: true,
            stdout_sha256: sha256_hex(b""),
            stderr_sha256: sha256_hex(b""),
            output_snippet: String::new(),
            duration_ms: 5,
            actor: "claude".to_string(),
            review_round: None,
            cwd: "/tmp/wt".to_string(),
            now: None,
        })
        .await
        .unwrap();

    // 1. Hallucinated artifact ID is rejected.
    let err_fake = writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task.id.clone(),
            actor: "verifier".to_string(),
            reason: "check".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "All unit tests pass".to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "tests passed".to_string(),
                    source: "art-deadbeef0000".to_string(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(err_fake, StoreError::Domain(_)));

    // 2. Cross-task artifact ID is rejected.
    let err_cross = writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task.id.clone(),
            actor: "verifier".to_string(),
            reason: "check".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "All unit tests pass".to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "borrowed receipt".to_string(),
                    source: other_art.artifact_id.clone(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(err_cross, StoreError::Domain(_)));

    // 3. Citing a FAILING receipt for a PASSED criterion is rejected.
    let err_fail_as_pass = writer
        .evaluate_close(&EvaluateCloseInput {
            task_id: task.id.clone(),
            actor: "verifier".to_string(),
            reason: "check".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "All unit tests pass".to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "pretended pass".to_string(),
                    source: art_fail.artifact_id.clone(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            session_token: None,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(err_fail_as_pass
        .to_string()
        .contains("cannot cite failing evidence artifact"));

    // 4. --require-receipts mode rejects plain prose sources.
    let err_prose = writer
        .evaluate_close_with_options(
            &EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "verifier".to_string(),
                reason: "check".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![CriterionEvaluation {
                        criterion: "All unit tests pass".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "trust me".to_string(),
                        source: "terminal".to_string(),
                        blocked_by: String::new(),
                    }],
                    weak: None,
                },
                session_token: None,
                now: None,
            },
            true,
        )
        .await
        .unwrap_err();
    assert!(err_prose.to_string().contains("--require-receipts"));

    // 5. Record a passing receipt and close cleanly with --require-receipts enabled!
    let art_pass = writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: task.id.clone(),
            kind: EvidenceArtifactKind::CommandReceipt,
            gate_name: "unit".to_string(),
            head_sha: head,
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 0,
            passed: true,
            stdout_sha256: sha256_hex(b"ok. 10 passed"),
            stderr_sha256: sha256_hex(b""),
            output_snippet: "ok. 10 passed".to_string(),
            duration_ms: 210,
            actor: "claude".to_string(),
            review_round: None,
            cwd: "/tmp/wt".to_string(),
            now: None,
        })
        .await
        .unwrap();

    let closed = writer
        .evaluate_close_with_options(
            &EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "verifier".to_string(),
                reason: "verified on cryptographic receipt".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![CriterionEvaluation {
                        criterion: "All unit tests pass".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "cargo test exited 0".to_string(),
                        source: art_pass.artifact_id.clone(),
                        blocked_by: String::new(),
                    }],
                    weak: None,
                },
                session_token: None,
                now: None,
            },
            true,
        )
        .await
        .unwrap();
    assert!(closed.closed);
    let verdict = closed.verdict.expect("verified verdict");
    let bound = verdict.evidence["bound_artifacts"]
        .as_array()
        .expect("bound_artifacts recorded on close verdict");
    assert_eq!(bound.len(), 1);
    assert_eq!(bound[0]["artifact_id"], art_pass.artifact_id);
    assert_eq!(bound[0]["receipt_sha256"], art_pass.receipt_sha256);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT5_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn t3_2_candidate_runs_and_session_tokens_lifecycle() {
    let Some((admin, reader, writer)) =
        setup_store("t3_2_candidate_runs_and_session_tokens_lifecycle").await
    else {
        return;
    };

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Speculative optimization".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let run = writer
        .create_candidate_run(&CreateCandidateRunInput {
            task_id: task.id.clone(),
            candidate_count: 2,
            actor: "tj".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(run.state, CandidateRunState::Running);

    // Duplicate active candidate run is refused.
    let dup = writer
        .create_candidate_run(&CreateCandidateRunInput {
            task_id: task.id.clone(),
            candidate_count: 2,
            actor: "tj".to_string(),
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(dup, StoreError::Conflict(_)));

    let tok1 = mint_session_token().unwrap();
    let c1 = writer
        .record_candidate(&RecordCandidateInput {
            run_id: run.run_id.clone(),
            task_id: task.id.clone(),
            candidate_index: 1,
            agent_name: format!("{}-c1", task.id),
            agent_kind: "claude".to_string(),
            model: Some("opus".to_string()),
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: Some("w1:t1".to_string()),
            worktree_path: "/tmp/wt-c1".to_string(),
            branch: format!("tj/{}-c1", task.id),
            head_sha: "1".repeat(40),
            state: CandidateState::Running,
            session_token_hash: Some(hash_session_token(&tok1)),
            actor: "tj".to_string(),
            now: None,
        })
        .await
        .unwrap();
    let c2 = writer
        .record_candidate(&RecordCandidateInput {
            run_id: run.run_id.clone(),
            task_id: task.id.clone(),
            candidate_index: 2,
            agent_name: format!("{}-c2", task.id),
            agent_kind: "codex".to_string(),
            model: Some("gpt-5".to_string()),
            workspace_id: "w2".to_string(),
            pane_id: "w2:p1".to_string(),
            tab_id: Some("w2:t1".to_string()),
            worktree_path: "/tmp/wt-c2".to_string(),
            branch: format!("tj/{}-c2", task.id),
            head_sha: "2".repeat(40),
            state: CandidateState::Running,
            session_token_hash: None,
            actor: "tj".to_string(),
            now: None,
        })
        .await
        .unwrap();

    // Candidate session token resolves cleanly as Worker scoped to task.
    let sess = reader
        .resolve_session_token(&tok1)
        .await
        .unwrap()
        .expect("candidate token resolves");
    assert_eq!(sess.task_id, task.id);
    assert_eq!(sess.role, SessionRole::Worker);
    assert!(sess.is_live());

    // Gate c1 failed, c2 passed.
    let g1 = writer
        .record_candidate_gate(&RecordCandidateGateInput {
            candidate_id: c1.candidate_id.clone(),
            head_sha: "1".repeat(40),
            passed: false,
            summary: "clippy failed".to_string(),
            artifact_ids: vec!["art-000000000001".to_string()],
            actor: "gate".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(g1.state, CandidateState::GateFailed);
    let g2 = writer
        .record_candidate_gate(&RecordCandidateGateInput {
            candidate_id: c2.candidate_id.clone(),
            head_sha: "2".repeat(40),
            passed: true,
            summary: "all gates passed".to_string(),
            artifact_ids: vec!["art-000000000002".to_string()],
            actor: "gate".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(g2.state, CandidateState::GatePassed);

    let rev = writer
        .mark_candidate_run_reviewing(
            &run.run_id,
            &format!("rev-{}-cmp", task.id),
            "w9:p1",
            std::slice::from_ref(&c2.candidate_id),
            "tj",
            None,
        )
        .await
        .unwrap();
    assert_eq!(rev.state, CandidateRunState::Reviewing);

    // Selecting gate-failed c1 without allow_unvalidated is refused.
    let bad_sel = writer
        .select_candidate_winner(&SelectCandidateWinnerInput {
            task_id: task.id.clone(),
            candidate_id: c1.candidate_id.clone(),
            actor: "reviewer".to_string(),
            reason: "nope".to_string(),
            allow_unvalidated: false,
            now: None,
        })
        .await
        .unwrap_err();
    assert!(matches!(bad_sel, StoreError::Conflict(_)));

    // Selecting passing c2 succeeds and marks c1 eliminated.
    let selected = writer
        .select_candidate_winner(&SelectCandidateWinnerInput {
            task_id: task.id.clone(),
            candidate_id: c2.candidate_id.clone(),
            actor: "reviewer".to_string(),
            reason: "cleaner diff and passing gates".to_string(),
            allow_unvalidated: false,
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(selected.state, CandidateRunState::Selected);
    assert_eq!(
        selected.winner_candidate_id.as_deref(),
        Some(c2.candidate_id.as_str())
    );
    assert_eq!(selected.candidates[0].state, CandidateState::Eliminated);
    assert_eq!(selected.candidates[1].state, CandidateState::Winner);

    let cleaned = writer
        .mark_candidate_cleaned(&c1.candidate_id, "removed worktree + branch", "tj", None)
        .await
        .unwrap();
    assert_eq!(cleaned.state, CandidateState::Cleaned);

    let fetched = reader
        .latest_candidate_run(&task.id)
        .await
        .unwrap()
        .expect("latest candidate run");
    assert_eq!(fetched.candidates[0].state, CandidateState::Cleaned);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT5_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn t3_3_traces_and_offline_replay_eval_from_postgres() {
    let Some((admin, reader, writer)) =
        setup_store("t3_3_traces_and_offline_replay_eval_from_postgres").await
    else {
        return;
    };

    let t0 = UNIX_EPOCH + Duration::from_secs(1_798_200_000);

    // Task A: claude/opus, passes review on round 1, zero thrashing, 1 receipt.
    let task_a = writer
        .create_task(&CreateTaskInput {
            title: "Task A first pass".to_string(),
            acceptance_criteria: "- Done\n".to_string(),
            repo: Some("repo-a".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let claim_a = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: task_a.id.clone(),
            actor: "claude".to_string(),
            ttl_seconds: None,
            now: Some(t0),
        })
        .await
        .unwrap();
    writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task_a.id.clone(),
            actor: "claude".to_string(),
            agent_name: task_a.id.clone(),
            agent_kind: "claude".to_string(),
            model: Some("opus".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w1".to_string(),
            pane_id: "w1:p1".to_string(),
            tab_id: None,
            worktree_path: "/tmp/wt-a".to_string(),
            branch: "tj/a".to_string(),
            claim_fencing: claim_a.fencing,
            retries: DispatchRetrySummary::default(),
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: Some(t0 + Duration::from_secs(60)),
        })
        .await
        .unwrap();
    let rec_a = writer
        .record_evidence_artifact(&RecordEvidenceArtifactInput {
            task_id: task_a.id.clone(),
            kind: EvidenceArtifactKind::CommandReceipt,
            gate_name: String::new(),
            head_sha: "a".repeat(40),
            command: "cargo test".to_string(),
            argv: vec!["cargo".to_string(), "test".to_string()],
            exit_code: 0,
            passed: true,
            stdout_sha256: sha256_hex(b"ok"),
            stderr_sha256: sha256_hex(b""),
            output_snippet: "ok".to_string(),
            duration_ms: 400,
            actor: "claude".to_string(),
            review_round: None,
            cwd: "/tmp/wt-a".to_string(),
            now: Some(t0 + Duration::from_secs(300)),
        })
        .await
        .unwrap();
    writer
        .request_review_round(&RequestReviewInput {
            task_id: task_a.id.clone(),
            head_sha: "a".repeat(40),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:codex".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: Some(t0 + Duration::from_secs(360)),
        })
        .await
        .unwrap();
    writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task_a.id.clone(),
            actor: "reviewer:codex".to_string(),
            head_sha: Some("a".repeat(40)),
            summary: "looks good".to_string(),
            later_items: Vec::new(),
            reason: "verified".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Done".to_string(),
                    status: CriterionStatus::Passed,
                    evidence: "tests passed".to_string(),
                    source: rec_a.artifact_id.clone(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: Some(t0 + Duration::from_secs(660)),
        })
        .await
        .unwrap();

    // Task B: codex/gpt-5, thrashes, fails round 1, passes round 2.
    let task_b = writer
        .create_task(&CreateTaskInput {
            title: "Task B thrashed then fixed".to_string(),
            acceptance_criteria: "- Done\n".to_string(),
            repo: Some("repo-b".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();
    let claim_b = writer
        .claim_for_dispatch(&ClaimTaskInput {
            task_id: task_b.id.clone(),
            actor: "codex".to_string(),
            ttl_seconds: None,
            now: Some(t0),
        })
        .await
        .unwrap();
    let mut retries_b = DispatchRetrySummary::default();
    retries_b.record("agent_not_ready");
    writer
        .record_dispatch(&RecordDispatchInput {
            task_id: task_b.id.clone(),
            actor: "codex".to_string(),
            agent_name: task_b.id.clone(),
            agent_kind: "codex".to_string(),
            model: Some("gpt-5".to_string()),
            mode: DispatchMode::Work,
            workspace_id: "w2".to_string(),
            pane_id: "w2:p1".to_string(),
            tab_id: None,
            worktree_path: "/tmp/wt-b".to_string(),
            branch: "tj/b".to_string(),
            claim_fencing: claim_b.fencing,
            retries: retries_b,
            session_token_hash: None,
            session_role: None,
            session_review_round: None,
            now: Some(t0 + Duration::from_secs(60)),
        })
        .await
        .unwrap();
    writer
        .record_task_thrashing(
            &task_b.id,
            "repeated_tool_call",
            "repeated Bash 5 times",
            20,
            5,
            "loop-guard",
            Some(t0 + Duration::from_secs(200)),
        )
        .await
        .unwrap();
    writer
        .request_review_round(&RequestReviewInput {
            task_id: task_b.id.clone(),
            head_sha: "b".repeat(40),
            pr_url: String::new(),
            reviewer_role: "reviewer".to_string(),
            reviewer_actor: "reviewer:claude".to_string(),
            requested_by: "tj".to_string(),
            max_rounds: Some(3),
            reset: false,
            session_token: None,
            now: Some(t0 + Duration::from_secs(300)),
        })
        .await
        .unwrap();
    writer
        .submit_review_verdict(&ReviewVerdictInput {
            task_id: task_b.id.clone(),
            actor: "reviewer:claude".to_string(),
            head_sha: Some("b".repeat(40)),
            summary: "broken test".to_string(),
            later_items: Vec::new(),
            reason: "failed".to_string(),
            evaluation: EvaluationInput {
                criteria: vec![CriterionEvaluation {
                    criterion: "Done".to_string(),
                    status: CriterionStatus::Failed,
                    evidence: "test fails".to_string(),
                    source: "cargo test".to_string(),
                    blocked_by: String::new(),
                }],
                weak: None,
            },
            weak_override: None,
            session_token: None,
            now: Some(t0 + Duration::from_secs(400)),
        })
        .await
        .unwrap();

    // Load single task trace and validate JSONL + OTLP/JSON outputs.
    let trace_in = reader.load_task_trace_input(&task_a.id).await.unwrap();
    let trace = build_task_trace(&trace_in);
    assert!(trace.spans.iter().any(|s| s.name == "task.lifecycle"));
    assert!(trace.spans.iter().any(|s| s.name == "dispatch.work"));
    assert!(trace
        .spans
        .iter()
        .any(|s| s.name == "evidence.command_receipt"));
    assert!(trace.spans.iter().any(|s| s.name == "review.round.1"));
    assert!(trace.spans.iter().any(|s| s.name == "close.closed"));

    let jsonl = render_trace_jsonl(&trace);
    assert_eq!(jsonl.lines().count(), trace.spans.len());
    let otel = render_trace_otel_json(&trace);
    assert_eq!(
        otel["resourceSpans"][0]["scopeSpans"][0]["spans"]
            .as_array()
            .unwrap()
            .len(),
        trace.spans.len()
    );

    // Run offline replay evaluation across the corpus.
    let corpus = reader
        .load_replay_eval_corpus(None, None, 100)
        .await
        .unwrap();
    let report = evaluate_replay_corpus(&corpus, t0 + Duration::from_secs(1000));
    assert_eq!(report.tasks_total, 2);
    assert_eq!(report.tasks_closed, 1);
    assert_eq!(report.first_pass_evaluated, 2);
    assert_eq!(report.first_pass_accepted, 1);
    assert!((report.first_pass_rate - 0.5).abs() < 1e-6);
    assert_eq!(report.thrash_count, 1);
    assert!((report.thrash_rate - 0.5).abs() < 1e-6);
    assert_eq!(report.total_command_receipts, 1);
    assert_eq!(report.median_time_to_verify_secs, Some(600));
    assert_eq!(report.by_agent_model[0].agent_kind, "claude");
    assert_eq!(report.by_agent_model[0].model, "opus");
    assert!((report.by_agent_model[0].roi_score - 1.0).abs() < 1e-6);

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT5_LOCK_KEY])
        .await;
}

#[tokio::test]
async fn t3_4_rich_handoff_checkpoint_round_trip() {
    let Some((admin, reader, writer)) =
        setup_store("t3_4_rich_handoff_checkpoint_round_trip").await
    else {
        return;
    };

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Continue parser refactor".to_string(),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    let patch = "diff --git a/src/lib.rs b/src/lib.rs\n--- a/src/lib.rs\n+++ b/src/lib.rs\n@@ -1 +1 @@\n-old\n+new\n";
    let cp = HandoffCheckpoint {
        branch: Some("tj/parser-wip".to_string()),
        head_sha: Some("c".repeat(40)),
        worktree_path: Some("/tmp/wt-parser".to_string()),
        diffstat: Some(
            " src/lib.rs | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)".to_string(),
        ),
        untracked_files: vec!["scratch.rs".to_string()],
        wip_patch: Some(patch.to_string()),
        wip_patch_sha256: Some(sha256_hex(patch.as_bytes())),
        wip_patch_truncated: false,
        failing_tests: vec!["parser::tests::handles_eof".to_string()],
        receipt_ids: vec!["art-0123456789ab".to_string()],
    };

    let msg = writer
        .create_handoff(&HandoffInput {
            to_task_id: task.id.clone(),
            from_task_id: None,
            from_actor: "claude".to_string(),
            summary: "Parser tokenizer done; EOF edge case remaining".to_string(),
            proven: "lexer unit tests pass".to_string(),
            unproven: "EOF edge case fails".to_string(),
            stopped_at: "src/parser.rs:210".to_string(),
            branch: None,
            head_sha: None,
            worktree_path: None,
            checkpoint: Some(cp.clone()),
            within_seconds: Some(3600),
            urgent: false,
            now: None,
        })
        .await
        .unwrap();

    let loaded = reader.get_message(&msg.id).await.unwrap();
    let parsed_cp = HandoffCheckpoint::from_message(&loaded).expect("checkpoint parsed");
    assert_eq!(parsed_cp, cp);

    let picked = writer
        .pickup_handoff(&PickupHandoffInput {
            message_id: msg.id.clone(),
            task_id: task.id.clone(),
            actor: "codex".to_string(),
            now: None,
        })
        .await
        .unwrap();
    assert_eq!(picked.picked_up_by_task.as_deref(), Some(task.id.as_str()));

    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&SPRINT5_LOCK_KEY])
        .await;
}
