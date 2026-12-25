use qm_store::{
    clean_posix_path, is_valid_verdict_id, AttestCloseInput, AttestationInput,
    AttestedCriterionInput, CloseOutcome, ConnectConfig, CreateTaskInput, CriterionEvaluation,
    CriterionStatus, DomainError, EvaluateCloseInput, EvaluationInput, EvaluationOutcome,
    OperatorCloseInput, Store, StoreError, WeakCriteriaCloseInput, WeakCriteriaInput, WriteStore,
    DEFAULT_PG_DB, DEFAULT_PG_SOCKET, DEFAULT_PG_USER, DERIVED_GOAL_CRITERION, EVENT_TASK_CLOSED,
    EVENT_VERIFY_FAILED, EVENT_VERIFY_UNVERIFIABLE, EVENT_VERIFY_WEAK, VERDICT_KIND_ATTESTED,
    VERDICT_KIND_OPERATOR, VERDICT_KIND_VERIFIED,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const DEFAULT_CLOSE_TEST_DB: &str = "quartermaster_v1_close_test";
const LEGACY_FIXTURE_DB: &str = "quartermaster_phase0";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const CLOSE_TEST_LOCK_KEY: i64 = 0x514d_5631_434c_4f53;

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

struct FreshCloseHarness {
    reader: Store,
    writer: WriteStore,
    admin: tokio_postgres::Client,
    _driver: tokio::task::JoinHandle<()>,
}

impl FreshCloseHarness {
    async fn connect_fresh_or_skip(test_name: &str) -> Option<Self> {
        let (host, user) = scratch_socket_or_skip(test_name)?;
        if !ensure_database(&host, &user, DEFAULT_CLOSE_TEST_DB)
            .await
            .expect("ensure close test database")
        {
            eprintln!("skipping {test_name}: could not connect to scratch postgres at {host}");
            return None;
        }

        let mut pg_cfg = PgConfig::new();
        pg_cfg.host(&host);
        pg_cfg.dbname(DEFAULT_CLOSE_TEST_DB);
        pg_cfg.user(&user);
        let (admin, conn) = pg_cfg.connect(NoTls).await.expect("connect close admin");
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });

        admin
            .execute("SELECT pg_advisory_lock($1)", &[&CLOSE_TEST_LOCK_KEY])
            .await
            .expect("acquire exclusive close test lock");
        admin
            .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE")
            .await
            .expect("reset qm schema");

        let cfg = ConnectConfig::new(host, DEFAULT_CLOSE_TEST_DB, user);
        let writer = WriteStore::connect_unchecked(cfg.clone())
            .await
            .expect("connect unchecked writer");
        writer.migrate().await.expect("run v1 migration");
        let writer = WriteStore::connect(cfg.clone())
            .await
            .expect("connect schema-verified writer");
        let reader = Store::connect(cfg).await.expect("connect read-only Store");

        Some(Self {
            reader,
            writer,
            admin,
            _driver: driver,
        })
    }

    async fn release(self) {
        let _ = self
            .admin
            .execute("SELECT pg_advisory_unlock($1)", &[&CLOSE_TEST_LOCK_KEY])
            .await;
    }
}

macro_rules! run_fresh {
    ($name:expr, |$h:ident| $body:block) => {{
        #[allow(unused_mut)]
        if let Some(mut $h) = FreshCloseHarness::connect_fresh_or_skip($name).await {
            let result: Result<(), String> = async { $body }.await;
            $h.release().await;
            if let Err(msg) = result {
                panic!("{} failed: {msg}", $name);
            }
        }
    }};
}

fn check(cond: bool, msg: impl Into<String>) -> Result<(), String> {
    if cond {
        Ok(())
    } else {
        Err(msg.into())
    }
}

fn passed(criterion: &str, evidence: &str, source: &str) -> CriterionEvaluation {
    CriterionEvaluation {
        criterion: criterion.to_string(),
        status: CriterionStatus::Passed,
        evidence: evidence.to_string(),
        source: source.to_string(),
        blocked_by: String::new(),
    }
}

fn failed(criterion: &str, evidence: &str, source: &str) -> CriterionEvaluation {
    CriterionEvaluation {
        criterion: criterion.to_string(),
        status: CriterionStatus::Failed,
        evidence: evidence.to_string(),
        source: source.to_string(),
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

fn attested(criterion: &str, evidence: &str, source: &str) -> AttestedCriterionInput {
    AttestedCriterionInput {
        criterion: criterion.to_string(),
        evidence: evidence.to_string(),
        source: source.to_string(),
    }
}

#[tokio::test]
async fn verified_close_explicit_and_derived_criteria() {
    run_fresh!("verified_close_explicit_and_derived_criteria", |h| {
        let task = h
            .writer
            .create_task(&CreateTaskInput {
                title: "Ship healthz endpoint".to_string(),
                description: "Add /healthz returning 200".to_string(),
                acceptance_criteria: "- Unit tests pass\n1. Healthz returns 200\n".to_string(),
                actor: "tester".to_string(),
                ..Default::default()
            })
            .await
            .map_err(|e| e.to_string())?;

        // Invalid evaluations refused with no side effects.
        let missing = h
            .writer
            .evaluate_close(&EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "verifier".to_string(),
                reason: String::new(),
                evaluation: EvaluationInput {
                    criteria: vec![passed("Unit tests pass", "ok", "cargo test")],
                    weak: None,
                },
                session_token: None,
                now: None,
            })
            .await
            .expect_err("missing criterion must be refused");
        check(
            matches!(missing, StoreError::Domain(DomainError::InvalidInput(_))),
            format!("unexpected missing err: {missing:?}"),
        )?;

        let empty_src = h
            .writer
            .evaluate_close(&EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "verifier".to_string(),
                reason: String::new(),
                evaluation: EvaluationInput {
                    criteria: vec![
                        passed("Unit tests pass", "ok", "   "),
                        passed("Healthz returns 200", "200", "curl"),
                    ],
                    weak: None,
                },
                session_token: None,
                now: None,
            })
            .await
            .expect_err("empty source must be refused");
        check(
            matches!(empty_src, StoreError::Domain(DomainError::InvalidInput(_))),
            format!("unexpected empty_src err: {empty_src:?}"),
        )?;

        // Valid all-pass evaluation closes atomically.
        let res = h
            .writer
            .evaluate_close(&EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "verifier".to_string(),
                reason: "all checks green".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![
                        passed("Healthz returns 200", "HTTP 200 OK", "curl /healthz"),
                        passed("Unit tests pass", "12 passed, 0 failed", "cargo test"),
                    ],
                    weak: None,
                },
                session_token: None,
                now: None,
            })
            .await
            .map_err(|e| e.to_string())?;

        check(
            res.closed && res.outcome == CloseOutcome::Verified && res.status == "closed",
            format!("unexpected close result: {res:?}"),
        )?;
        let verdict = res.verdict.as_ref().ok_or("expected verdict")?;
        check(
            is_valid_verdict_id(&verdict.id)
                && verdict.kind == VERDICT_KIND_VERIFIED
                && verdict.actor == "verifier"
                && verdict.reason == "all checks green",
            format!("unexpected verdict: {verdict:?}"),
        )?;
        check(
            verdict.evidence["derived"] == false
                && verdict.evidence["criteria"][0]["criterion"] == "Unit tests pass"
                && verdict.evidence["criteria"][1]["criterion"] == "Healthz returns 200",
            format!("unexpected verdict evidence: {}", verdict.evidence),
        )?;

        // Verify task row, verdict lookup, notes, and event consistency.
        let detail = h
            .reader
            .task_detail(&task.id, 10)
            .await
            .map_err(|e| e.to_string())?;
        check(
            detail.status == "closed"
                && detail.closed_at.is_some()
                && detail.close_verdict_id.as_deref() == Some(verdict.id.as_str())
                && detail.close_verdict.as_ref() == Some(verdict)
                && detail.close_reason == "all checks green",
            format!("inconsistent task detail after close: {detail:?}"),
        )?;
        check(
            !detail.notes.iter().any(|n| n.body.starts_with("VERIFY:")),
            format!(
                "operational VERIFY records must stay decoupled from qm.task_notes: {:?}",
                detail.notes
            ),
        )?;

        let fetched = h
            .reader
            .get_verdict(&verdict.id)
            .await
            .map_err(|e| e.to_string())?;
        check(&fetched == verdict, "get_verdict mismatch")?;

        let verdicts = h
            .reader
            .list_verdicts(&task.id)
            .await
            .map_err(|e| e.to_string())?;
        check(verdicts == vec![verdict.clone()], "list_verdicts mismatch")?;

        let events = h
            .reader
            .list_events(0, Some("task"), Some(&task.id), 20)
            .await
            .map_err(|e| e.to_string())?;
        check(
            events.iter().any(|e| {
                e.kind == EVENT_TASK_CLOSED
                    && e.payload["verdict_id"] == verdict.id
                    && e.payload["kind"] == VERDICT_KIND_VERIFIED
            }),
            format!("missing task.closed event: {events:?}"),
        )?;

        // Task with NO acceptance_criteria closes against the single derived criterion.
        let no_crit = h
            .writer
            .create_task(&CreateTaskInput {
                title: "Clean up temp files".to_string(),
                description: "Remove stale build artifacts from /tmp/demo".to_string(),
                actor: "tester".to_string(),
                ..Default::default()
            })
            .await
            .map_err(|e| e.to_string())?;

        let derived_res = h
            .writer
            .evaluate_close(&EvaluateCloseInput {
                task_id: no_crit.id.clone(),
                actor: "verifier".to_string(),
                reason: "artifacts removed".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![passed(
                        DERIVED_GOAL_CRITERION,
                        "/tmp/demo is empty",
                        "ls -A /tmp/demo",
                    )],
                    weak: None,
                },
                session_token: None,
                now: None,
            })
            .await
            .map_err(|e| e.to_string())?;
        check(
            derived_res.closed
                && derived_res.outcome == CloseOutcome::Verified
                && derived_res.verdict.as_ref().unwrap().evidence["derived"] == true,
            format!("unexpected derived close: {derived_res:?}"),
        )?;

        Ok(())
    });
}

#[tokio::test]
async fn failed_evaluation_records_findings_and_never_overridden_by_attestation() {
    run_fresh!(
        "failed_evaluation_records_findings_and_never_overridden_by_attestation",
        |h| {
            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Fix metrics scrape".to_string(),
                    acceptance_criteria: "- Build succeeds\n- Metrics endpoint returns 200"
                        .to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            let fail_res = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: "scrape still broken".to_string(),
                    evaluation: EvaluationInput {
                        criteria: vec![
                            passed("Build succeeds", "compiled cleanly", "cargo build"),
                            failed("Metrics endpoint returns 200", "returned HTTP 503", "curl"),
                        ],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;

            check(
                !fail_res.closed
                    && fail_res.outcome == CloseOutcome::Failed
                    && fail_res.status == "open"
                    && fail_res.verdict.is_none()
                    && fail_res.pending_attestation.is_none(),
                format!("unexpected fail result: {fail_res:?}"),
            )?;

            let detail = h
                .reader
                .task_detail(&task.id, 10)
                .await
                .map_err(|e| e.to_string())?;
            check(
                detail.status == "open"
                    && detail.closed_at.is_none()
                    && detail.close_verdict_id.is_none(),
                format!("failed close must leave task open: {detail:?}"),
            )?;
            check(
                !detail.notes.iter().any(|n| n.body.starts_with("VERIFY:")),
                format!(
                    "operational VERIFY records must stay decoupled from qm.task_notes: {:?}",
                    detail.notes
                ),
            )?;
            check(
                h.reader
                    .list_verdicts(&task.id)
                    .await
                    .map_err(|e| e.to_string())?
                    .is_empty(),
                "failed evaluation must not mint a close_verdict",
            )?;

            let events = h
                .reader
                .list_events(0, Some("task"), Some(&task.id), 20)
                .await
                .map_err(|e| e.to_string())?;
            check(
                events.iter().any(|e| e.kind == EVENT_VERIFY_FAILED),
                format!("missing task.verify_failed event: {events:?}"),
            )?;

            // Direct attestation after failure is refused.
            let attest_after_fail = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: "try override".to_string(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Metrics endpoint returns 200", "200", "curl")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation after failure must be refused");
            check(
                matches!(attest_after_fail, StoreError::Conflict(_)),
                format!("expected Conflict, got {attest_after_fail:?}"),
            )?;

            // An unverifiable evaluation for the SAME unchanged criteria + evidence context
            // cannot outrank the standing failed verdict or arm attestation.
            let unv_same = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![
                            passed("Build succeeds", "compiled cleanly", "cargo build"),
                            blocked("Metrics endpoint returns 200", "network unavailable"),
                        ],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                !unv_same.closed
                    && unv_same.outcome == CloseOutcome::Unverifiable
                    && unv_same.pending_attestation.is_none()
                    && unv_same
                        .evaluation
                        .as_ref()
                        .is_some_and(|e| !e.awaiting_attestation && e.blocked_by_failure_event_id.is_some()),
                format!("unverifiable after same-context failure must not arm attestation: {unv_same:?}"),
            )?;

            let attest_override = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: "try override via unverifiable".to_string(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Metrics endpoint returns 200", "200", "curl")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation must not override a standing failure");
            check(
                matches!(attest_override, StoreError::Conflict(_)),
                format!("expected Conflict, got {attest_override:?}"),
            )?;

            // A real passing evaluation CAN always close the task.
            let pass_res = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: "fixed and verified".to_string(),
                    evaluation: EvaluationInput {
                        criteria: vec![
                            passed("Build succeeds", "compiled", "cargo build"),
                            passed("Metrics endpoint returns 200", "HTTP 200", "curl"),
                        ],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                pass_res.closed && pass_res.outcome == CloseOutcome::Verified,
                format!("verified close after failure should succeed: {pass_res:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn unverifiable_credits_passed_and_attestation_rules_enforced() {
    run_fresh!(
        "unverifiable_credits_passed_and_attestation_rules_enforced",
        |h| {
            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Deploy staging service".to_string(),
                    acceptance_criteria:
                        "- Unit tests pass\n- Staging pod is Ready\n- Alert rule is active"
                            .to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            // Add a PR pointer before evaluation so we verify non-VERIFY notes work cleanly.
            h.writer
                .add_note(
                    &task.id,
                    "worker",
                    "Opened https://github.com/oscilar/infra/pull/77",
                )
                .await
                .map_err(|e| e.to_string())?;

            let unv = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![
                            passed("Unit tests pass", "all 42 tests green", "cargo test"),
                            blocked("Staging pod is Ready", "no kubectl access"),
                            blocked("Alert rule is active", "no grafana MCP"),
                        ],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;

            check(
                !unv.closed && unv.outcome == CloseOutcome::Unverifiable && unv.status == "open",
                format!("unexpected unverifiable result: {unv:?}"),
            )?;
            let pa = unv
                .pending_attestation
                .as_ref()
                .ok_or("expected pending_attestation")?;
            check(
                pa.passed_criteria.len() == 1
                    && pa.passed_criteria[0].criterion == "Unit tests pass"
                    && pa.blocked_criteria.len() == 2
                    && pa.blocked_criteria[0].criterion == "Staging pod is Ready"
                    && pa.blocked_criteria[1].criterion == "Alert rule is active",
                format!("unexpected pending_attestation: {pa:?}"),
            )?;

            // Verification state read agrees with task_detail.
            let vstate = h
                .reader
                .task_verification_state(&task.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                vstate.pending_attestation.as_ref() == Some(pa)
                    && vstate.evaluation_history.len() == 1
                    && vstate.evaluation_history[0].kind == EVENT_VERIFY_UNVERIFIABLE,
                format!("unexpected verification state: {vstate:?}"),
            )?;

            // Unrelated prose note (not a PR/run/RAN: pointer) does not void hand-off.
            h.writer
                .add_note(&task.id, "coordinator", "Checking staging cluster now")
                .await
                .map_err(|e| e.to_string())?;

            // Refusal 1: naming an already-passed criterion.
            let err_passed = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![
                            attested("Unit tests pass", "green", "cargo test"),
                            attested("Staging pod is Ready", "2/2 Ready", "kubectl get pods"),
                            attested("Alert rule is active", "firing=0, ok", "grafana"),
                        ],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("re-attesting a passed criterion must be refused");
            check(
                matches!(err_passed, StoreError::Domain(DomainError::InvalidInput(_))),
                format!("unexpected err_passed: {err_passed:?}"),
            )?;

            // Refusal 2: missing a blocked criterion.
            let err_missing = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested(
                            "Staging pod is Ready",
                            "2/2 Ready",
                            "kubectl get pods",
                        )],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("missing a blocked criterion must be refused");
            check(
                matches!(
                    err_missing,
                    StoreError::Domain(DomainError::InvalidInput(_))
                ),
                format!("unexpected err_missing: {err_missing:?}"),
            )?;

            // Refusal 3: adding an extra criterion.
            let err_extra = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![
                            attested("Staging pod is Ready", "2/2 Ready", "kubectl"),
                            attested("Alert rule is active", "active", "grafana"),
                            attested("Extra made-up criterion", "ok", "manual"),
                        ],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("extra criterion must be refused");
            check(
                matches!(err_extra, StoreError::Domain(DomainError::InvalidInput(_))),
                format!("unexpected err_extra: {err_extra:?}"),
            )?;

            // Refusal 4: empty evidence or empty source.
            for (ev, src) in [("", "kubectl"), ("2/2 Ready", "   ")] {
                let err_blank = h
                    .writer
                    .attest_close(&AttestCloseInput {
                        task_id: task.id.clone(),
                        actor: "coordinator".to_string(),
                        reason: String::new(),
                        attestation: AttestationInput {
                            criteria: vec![
                                attested("Staging pod is Ready", ev, src),
                                attested("Alert rule is active", "active", "grafana"),
                            ],
                        },
                        caller_worker_task: None,
                        session_token: None,
                        now: None,
                    })
                    .await
                    .expect_err("blank evidence/source must be refused");
                check(
                    matches!(err_blank, StoreError::Domain(DomainError::InvalidInput(_))),
                    format!("unexpected err_blank: {err_blank:?}"),
                )?;
            }

            // Refusal 5: worker-context fence (own task AND another worker task).
            for worker_env in [task.id.clone(), "t-other1".to_string()] {
                let err_worker = h
                    .writer
                    .attest_close(&AttestCloseInput {
                        task_id: task.id.clone(),
                        actor: "coordinator".to_string(),
                        reason: String::new(),
                        attestation: AttestationInput {
                            criteria: vec![
                                attested("Staging pod is Ready", "2/2 Ready", "kubectl"),
                                attested("Alert rule is active", "active", "grafana"),
                            ],
                        },
                        caller_worker_task: Some(worker_env),
                        session_token: None,
                        now: None,
                    })
                    .await
                    .expect_err("worker context must refuse attestation");
                check(
                    matches!(err_worker, StoreError::NotAuthorized(_)),
                    format!("expected NotAuthorized, got {err_worker:?}"),
                )?;
            }

            // Exact-match attestation succeeds and closes atomically.
            let ok = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: "verified staging directly".to_string(),
                    attestation: AttestationInput {
                        criteria: vec![
                            attested("Alert rule is active", "rule state=normal", "grafana ui"),
                            attested(
                                "Staging pod is Ready",
                                "pod/svc-0 2/2 Running",
                                "kubectl -n staging get pods",
                            ),
                        ],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;

            check(
                ok.closed && ok.outcome == CloseOutcome::Attested && ok.status == "closed",
                format!("unexpected attested close: {ok:?}"),
            )?;
            let verdict = ok.verdict.as_ref().ok_or("expected attested verdict")?;
            check(
                verdict.kind == VERDICT_KIND_ATTESTED
                    && verdict.actor == "coordinator"
                    && verdict.evidence["passed_criteria"]
                        .as_array()
                        .unwrap()
                        .len()
                        == 1
                    && verdict.evidence["blocked_checks"].as_array().unwrap().len() == 2
                    && verdict.evidence["attested_criteria"]
                        .as_array()
                        .unwrap()
                        .len()
                        == 2
                    && verdict.evidence["attested_criteria"][0]["criterion"]
                        == "Staging pod is Ready"
                    && verdict.evidence["attested_criteria"][1]["criterion"]
                        == "Alert rule is active",
                format!("unexpected attested verdict evidence: {}", verdict.evidence),
            )?;

            // Operational VERIFY records stay out of qm.task_notes; verdict evidence holds attested criteria.
            let detail = h
                .reader
                .task_detail(&task.id, 10)
                .await
                .map_err(|e| e.to_string())?;
            check(
                !detail.notes.iter().any(|n| n.body.starts_with("VERIFY:")),
                format!(
                    "operational VERIFY records must stay decoupled from qm.task_notes: {:?}",
                    detail.notes
                ),
            )?;
            let attested_criteria = verdict.evidence["attested_criteria"]
                .as_array()
                .ok_or("missing attested_criteria array in verdict evidence")?;
            check(
                attested_criteria.len() == 2
                    && attested_criteria[0]["criterion"] == "Staging pod is Ready"
                    && attested_criteria[1]["criterion"] == "Alert rule is active",
                format!("unexpected attested criteria in verdict evidence: {attested_criteria:?}"),
            )?;

            // Catchup reports close_verdict_kind = "attested".
            let catchup = h.reader.catchup().await.map_err(|e| e.to_string())?;
            let recent = catchup
                .recently_closed
                .iter()
                .find(|t| t.id == task.id)
                .ok_or("attested task missing from catchup recently_closed")?;
            check(
                recent.close_verdict_kind.map(qm_store::VerdictKind::as_str)
                    == Some(VERDICT_KIND_ATTESTED),
                format!("expected attested kind in catchup: {recent:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn attestation_refused_without_prior_when_superseded_or_when_context_changes() {
    run_fresh!(
        "attestation_refused_without_prior_when_superseded_or_when_context_changes",
        |h| {
            // 1. No prior unverifiable evaluation -> refused.
            let t_none = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Never evaluated".to_string(),
                    acceptance_criteria: "- Done".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            let err_none = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: t_none.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Done", "saw it", "manual")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation with no prior evaluation must fail");
            check(
                matches!(err_none, StoreError::Conflict(_)),
                format!("expected Conflict, got {err_none:?}"),
            )?;

            // 2. Fresh failed evaluation supersedes unverifiable hand-off -> refused.
            let t_sup = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Superseded handoff".to_string(),
                    acceptance_criteria: "- Endpoint healthy".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            let u1 = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: t_sup.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![blocked("Endpoint healthy", "no curl")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(u1.pending_attestation.is_some(), "expected pending handoff")?;

            let f2 = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: t_sup.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![failed("Endpoint healthy", "500 error", "curl")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(f2.outcome == CloseOutcome::Failed, "expected failed")?;

            let err_sup = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: t_sup.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Endpoint healthy", "200", "curl")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation after superseding failure must fail");
            check(
                matches!(err_sup, StoreError::Conflict(_)),
                format!("expected Conflict, got {err_sup:?}"),
            )?;

            // 3. Evidence pointer change (new RAN: note) voids pending hand-off -> refused.
            let t_ptr = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Pointer change".to_string(),
                    acceptance_criteria: "- Service running".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: t_ptr.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![blocked("Service running", "no ssh")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .add_note(&t_ptr.id, "worker", "RAN: systemctl status svc -> active")
                .await
                .map_err(|e| e.to_string())?;

            let ptr_detail = h
                .reader
                .task_detail(&t_ptr.id, 5)
                .await
                .map_err(|e| e.to_string())?;
            check(
                ptr_detail.pending_attestation.is_none(),
                "new RAN: evidence pointer must void pending_attestation",
            )?;
            let err_ptr = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: t_ptr.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Service running", "active", "ssh")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation after evidence pointer change must fail");
            check(
                matches!(err_ptr, StoreError::Conflict(_)),
                format!("expected Conflict, got {err_ptr:?}"),
            )?;

            // 4. Criteria edit voids pending hand-off -> refused.
            let t_crit = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Criteria edit".to_string(),
                    acceptance_criteria: "- Old criterion".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: t_crit.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![blocked("Old criterion", "no access")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            h.admin
                .execute(
                    "UPDATE qm.tasks SET acceptance_criteria = '- New criterion' WHERE id = $1",
                    &[&t_crit.id],
                )
                .await
                .map_err(|e| e.to_string())?;

            let err_crit = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: t_crit.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Old criterion", "saw it", "manual")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation after criteria edit must fail");
            check(
                matches!(err_crit, StoreError::Conflict(_)),
                format!("expected Conflict, got {err_crit:?}"),
            )?;

            // 5. needs_me status refuses attestation.
            let t_needs = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Escalated task".to_string(),
                    acceptance_criteria: "- Checked".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: t_needs.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![blocked("Checked", "policy")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            h.writer
                .set_status(&t_needs.id, "needs_me", "coordinator")
                .await
                .map_err(|e| e.to_string())?;
            let err_needs = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: t_needs.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Checked", "ok", "cmd")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("attestation on needs_me task must fail");
            check(
                matches!(err_needs, StoreError::InvalidTransition(_)),
                format!("expected InvalidTransition, got {err_needs:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn weak_criteria_spends_no_failure_and_allows_strengthened_close() {
    run_fresh!(
        "weak_criteria_spends_no_failure_and_allows_strengthened_close",
        |h| {
            // Derived criteria (no acceptance_criteria) cannot be marked weak.
            let no_crit = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "No explicit criteria".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;
            let derived_weak_err = h
                .writer
                .record_weak_criteria(&WeakCriteriaCloseInput {
                    task_id: no_crit.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    weak: WeakCriteriaInput {
                        why: "missing criteria".to_string(),
                        suggest: vec![],
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("derived criterion cannot be marked weak");
            check(
                matches!(
                    derived_weak_err,
                    StoreError::Domain(DomainError::InvalidInput(_))
                ),
                format!("unexpected derived weak err: {derived_weak_err:?}"),
            )?;

            // Explicit weak criteria: standalone recording leaves task open, writes note + event, spends no failure.
            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Ship caching layer".to_string(),
                    acceptance_criteria: "- PR opened".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            let weak_res = h
                .writer
                .record_weak_criteria(&WeakCriteriaCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    weak: WeakCriteriaInput {
                        why: "opening a PR does not show caching works".to_string(),
                        suggest: vec![
                            "Cache hit integration test passes".to_string(),
                            "PR merged to main".to_string(),
                        ],
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                !weak_res.closed
                    && weak_res.outcome == CloseOutcome::Weak
                    && weak_res.status == "open",
                format!("unexpected weak result: {weak_res:?}"),
            )?;

            let events = h
                .reader
                .list_events(0, Some("task"), Some(&task.id), 20)
                .await
                .map_err(|e| e.to_string())?;
            check(
                events.iter().any(|e| e.kind == EVENT_VERIFY_WEAK)
                    && !events.iter().any(|e| e.kind == EVENT_VERIFY_FAILED),
                format!("weak must emit verify_weak and zero verify_failed: {events:?}"),
            )?;

            let notes = h
                .reader
                .list_notes(&task.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                !notes.iter().any(|n| n.body.starts_with("VERIFY:")),
                format!(
                    "operational VERIFY records must stay decoupled from qm.task_notes: {notes:?}"
                ),
            )?;
            let weak_ev = events
                .iter()
                .find(|e| e.kind == EVENT_VERIFY_WEAK)
                .ok_or("missing EVENT_VERIFY_WEAK")?;
            check(
                weak_ev.payload["weak"]["suggest"]
                    .as_array()
                    .is_some_and(|arr| {
                        arr.iter().any(|s| s == "Cache hit integration test passes")
                    }),
                format!("missing weak suggestion in verify_weak event: {weak_ev:?}"),
            )?;

            // Weak beats pass in combined evaluation too.
            let weak_beats_pass = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![passed("PR opened", "PR #12 open", "gh pr view 12")],
                        weak: Some(WeakCriteriaInput {
                            why: "still short of the goal".to_string(),
                            suggest: vec!["Cache hit integration test passes".to_string()],
                        }),
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                !weak_beats_pass.closed
                    && weak_beats_pass.outcome == CloseOutcome::Weak
                    && weak_beats_pass
                        .evaluation
                        .as_ref()
                        .is_some_and(|e| e.outcome == EvaluationOutcome::Weak),
                format!("weak must beat pass: {weak_beats_pass:?}"),
            )?;

            // Strengthen criteria -> later verified close succeeds cleanly.
            h.admin
                .execute(
                    "UPDATE qm.tasks SET acceptance_criteria = $2 WHERE id = $1",
                    &[
                        &task.id,
                        &"- Cache hit integration test passes\n- PR merged to main",
                    ],
                )
                .await
                .map_err(|e| e.to_string())?;

            let closed = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: "strengthened criteria verified".to_string(),
                    evaluation: EvaluationInput {
                        criteria: vec![
                            passed("Cache hit integration test passes", "ok", "cargo test"),
                            passed("PR merged to main", "merged sha abc123", "gh pr view 12"),
                        ],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                closed.closed && closed.outcome == CloseOutcome::Verified,
                format!("expected verified close after strengthening: {closed:?}"),
            )?;

            Ok(())
        }
    );
}

#[tokio::test]
async fn operator_close_already_closed_refusal_and_status_guard() {
    run_fresh!(
        "operator_close_already_closed_refusal_and_status_guard",
        |h| {
            let task = h
                .writer
                .create_task(&CreateTaskInput {
                    title: "Manual override task".to_string(),
                    acceptance_criteria: "- Some unchecked criterion".to_string(),
                    ..Default::default()
                })
                .await
                .map_err(|e| e.to_string())?;

            // status command still refuses direct closed.
            let direct_status = h
                .writer
                .set_status(&task.id, "closed", "tj")
                .await
                .expect_err("set_status closed must remain refused");
            check(
                matches!(
                    direct_status,
                    StoreError::Domain(DomainError::CloseNotSupported)
                ),
                format!("expected CloseNotSupported, got {direct_status:?}"),
            )?;

            // Operator close requires non-empty actor and reason.
            let no_reason = h
                .writer
                .close_by_operator(&OperatorCloseInput {
                    task_id: task.id.clone(),
                    actor: "tj".to_string(),
                    reason: "   ".to_string(),
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("operator close without reason must fail");
            check(
                matches!(no_reason, StoreError::Domain(DomainError::InvalidInput(_))),
                format!("expected InvalidInput, got {no_reason:?}"),
            )?;

            let no_actor = h
                .writer
                .close_by_operator(&OperatorCloseInput {
                    task_id: task.id.clone(),
                    actor: "".to_string(),
                    reason: "superseded".to_string(),
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("operator close without actor must fail");
            check(
                matches!(no_actor, StoreError::Domain(DomainError::InvalidInput(_))),
                format!("expected InvalidInput, got {no_actor:?}"),
            )?;

            // Operator close succeeds with no evaluation or attestation.
            let op = h
                .writer
                .close_by_operator(&OperatorCloseInput {
                    task_id: task.id.clone(),
                    actor: "tj".to_string(),
                    reason: "obsolete after architecture change".to_string(),
                    session_token: None,
                    now: None,
                })
                .await
                .map_err(|e| e.to_string())?;
            check(
                op.closed && op.outcome == CloseOutcome::Operator && op.status == "closed",
                format!("unexpected operator close: {op:?}"),
            )?;
            let verdict = op.verdict.as_ref().ok_or("expected operator verdict")?;
            check(
                verdict.kind == VERDICT_KIND_OPERATOR
                    && verdict.actor == "tj"
                    && verdict.reason == "obsolete after architecture change",
                format!("unexpected operator verdict: {verdict:?}"),
            )?;

            // Every close path refuses an already-closed task.
            let re_op = h
                .writer
                .close_by_operator(&OperatorCloseInput {
                    task_id: task.id.clone(),
                    actor: "tj".to_string(),
                    reason: "again".to_string(),
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("re-closing via operator must fail");
            check(
                matches!(re_op, StoreError::InvalidTransition(_)),
                format!("expected InvalidTransition, got {re_op:?}"),
            )?;

            let re_eval = h
                .writer
                .evaluate_close(&EvaluateCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    evaluation: EvaluationInput {
                        criteria: vec![passed("Some unchecked criterion", "ok", "cmd")],
                        weak: None,
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("re-closing via evaluate_close must fail");
            check(
                matches!(re_eval, StoreError::InvalidTransition(_)),
                format!("expected InvalidTransition, got {re_eval:?}"),
            )?;

            let re_attest = h
                .writer
                .attest_close(&AttestCloseInput {
                    task_id: task.id.clone(),
                    actor: "coordinator".to_string(),
                    reason: String::new(),
                    attestation: AttestationInput {
                        criteria: vec![attested("Some unchecked criterion", "ok", "cmd")],
                    },
                    caller_worker_task: None,
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("re-closing via attest_close must fail");
            check(
                matches!(re_attest, StoreError::InvalidTransition(_)),
                format!("expected InvalidTransition, got {re_attest:?}"),
            )?;

            let re_weak = h
                .writer
                .record_weak_criteria(&WeakCriteriaCloseInput {
                    task_id: task.id.clone(),
                    actor: "verifier".to_string(),
                    reason: String::new(),
                    weak: WeakCriteriaInput {
                        why: "weak".to_string(),
                        suggest: vec![],
                    },
                    session_token: None,
                    now: None,
                })
                .await
                .expect_err("recording weak on closed task must fail");
            check(
                matches!(re_weak, StoreError::InvalidTransition(_)),
                format!("expected InvalidTransition, got {re_weak:?}"),
            )?;

            // Still exactly one verdict on the task.
            let verdicts = h
                .reader
                .list_verdicts(&task.id)
                .await
                .map_err(|e| e.to_string())?;
            check(
                verdicts.len() == 1 && verdicts[0].id == verdict.id,
                format!("expected single operator verdict, got {verdicts:?}"),
            )?;

            Ok(())
        }
    );
}
