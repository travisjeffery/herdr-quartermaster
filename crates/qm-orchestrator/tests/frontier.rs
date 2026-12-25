//! End-to-end integration tests for Sprint 5 Frontier orchestrator pipelines:
//! - T3.1: `execute_command_with_receipt` -> `qm.evidence_artifacts` -> bound `evaluate_close`
//! - T3.2: `execute_multi_candidate_dispatch` -> deterministic gate filtering ->
//!   single comparative reviewer -> `execute_candidate_select_and_cleanup`
//! - T3.3: `load_enriched_task_trace` & `run_offline_replay_eval` with local hook telemetry

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_herdr::{
    AgentInfo, BoxFuture, HerdrBackend, HerdrError, InspectedPane, OpenPaneRequest, OpenedPane,
    ReadinessPolicy, RunningAgent, StartAgentRequest, StartedAgent,
};
use qm_orchestrator::{
    execute_candidate_evaluate_and_review, execute_candidate_select_and_cleanup,
    execute_command_with_receipt, execute_multi_candidate_dispatch, load_enriched_task_trace,
    record_hook_tool_telemetry, run_offline_replay_eval, CandidateEvaluateRequest,
    ExecReceiptRequest, GateCommandOutput, GateRunner, GitCandidateWorktreePreparer,
    MultiCandidateDispatchRequest, OrchestratorError,
};
use qm_store::{
    clean_posix_path, verify_evidence_artifact_receipt, CandidateRunState, CandidateState,
    ConnectConfig, CreateTaskInput, CriterionEvaluation, CriterionStatus, EvaluateCloseInput,
    EvaluationInput, HookToolSample, LoopGuardConfig, PaneMetadata, QmConfig, ReviewGateCommand,
    ReviewGateSection, SelectCandidateWinnerInput, Store, WriteStore, DEFAULT_PG_DB,
    DEFAULT_PG_SOCKET, DEFAULT_PG_USER,
};
use tokio_postgres::{Config as PgConfig, NoTls};

const FRONTIER_TEST_DB: &str = "quartermaster_v1_frontier_orch_test";
const CREATE_DB_LOCK_KEY: i64 = 0x514d_5631_4442_0001;
const FRONTIER_LOCK_KEY: i64 = 0x514d_5631_4652_4e54;

fn scratch_socket_or_skip(test_name: &str) -> Option<(String, String)> {
    let host = match std::env::var("QM_PG_SOCKET") {
        Ok(v) if !v.trim().is_empty() => v.trim().to_string(),
        _ => {
            eprintln!("skipping {test_name}: QM_PG_SOCKET not set");
            return None;
        }
    };
    assert_ne!(clean_posix_path(&host), clean_posix_path(DEFAULT_PG_SOCKET));
    let user = std::env::var("QM_PG_USER")
        .ok()
        .filter(|v| !v.trim().is_empty())
        .unwrap_or_else(|| DEFAULT_PG_USER.to_string());
    Some((host, user))
}

async fn setup_db(test_name: &str) -> Option<(tokio_postgres::Client, Store, WriteStore)> {
    let (host, user) = scratch_socket_or_skip(test_name)?;
    assert_ne!(FRONTIER_TEST_DB, DEFAULT_PG_DB);
    let mut cfg = PgConfig::new();
    cfg.host(&host).user(&user).dbname("postgres");
    let (client, conn) = cfg.connect(NoTls).await.expect("connect postgres");
    tokio::spawn(async move {
        let _ = conn.await;
    });
    client
        .execute("SELECT pg_advisory_lock($1)", &[&CREATE_DB_LOCK_KEY])
        .await
        .unwrap();
    let exists = client
        .query_opt(
            "SELECT 1 FROM pg_database WHERE datname = $1",
            &[&FRONTIER_TEST_DB],
        )
        .await
        .unwrap()
        .is_some();
    if !exists {
        client
            .batch_execute(&format!("CREATE DATABASE \"{FRONTIER_TEST_DB}\""))
            .await
            .unwrap();
    }
    let _ = client
        .execute("SELECT pg_advisory_unlock($1)", &[&CREATE_DB_LOCK_KEY])
        .await;

    let mut admin_cfg = PgConfig::new();
    admin_cfg.host(&host).user(&user).dbname(FRONTIER_TEST_DB);
    let (admin, aconn) = admin_cfg.connect(NoTls).await.unwrap();
    tokio::spawn(async move {
        let _ = aconn.await;
    });
    admin
        .execute("SELECT pg_advisory_lock($1)", &[&FRONTIER_LOCK_KEY])
        .await
        .unwrap();
    admin
        .batch_execute("DROP SCHEMA IF EXISTS qm CASCADE;")
        .await
        .unwrap();

    let cc = ConnectConfig {
        host,
        user,
        dbname: FRONTIER_TEST_DB.to_string(),
        max_pool_size: 4,
    };
    let unchecked = WriteStore::connect_unchecked(cc.clone()).await.unwrap();
    unchecked.migrate().await.unwrap();
    let writer = WriteStore::connect(cc.clone()).await.unwrap();
    let reader = Store::connect(cc).await.unwrap();
    Some((admin, reader, writer))
}

#[derive(Default)]
struct FakeHerdrState {
    next_id: usize,
    opened: Vec<OpenPaneRequest>,
    prompts: Vec<(String, String)>,
    closed_panes: Vec<String>,
    running: Vec<RunningAgent>,
}

#[derive(Default, Clone)]
struct FakeHerdr {
    state: Arc<Mutex<FakeHerdrState>>,
}

impl HerdrBackend for FakeHerdr {
    fn find_running_agent<'a>(
        &'a self,
        agent_name: &'a str,
        pane_id: Option<&'a str>,
    ) -> BoxFuture<'a, Result<Option<RunningAgent>, HerdrError>> {
        let found = self
            .state
            .lock()
            .unwrap()
            .running
            .iter()
            .find(|r| r.name == agent_name || pane_id == Some(r.pane_id.as_str()))
            .cloned();
        Box::pin(async move { Ok(found) })
    }

    fn inspect_pane<'a>(
        &'a self,
        _pane_id: &'a str,
    ) -> BoxFuture<'a, Result<Option<InspectedPane>, HerdrError>> {
        Box::pin(async move { Ok(None) })
    }

    fn open_or_reuse_pane<'a>(
        &'a self,
        req: &'a OpenPaneRequest,
    ) -> BoxFuture<'a, Result<OpenedPane, HerdrError>> {
        let mut st = self.state.lock().unwrap();
        st.next_id += 1;
        let idx = st.next_id;
        st.opened.push(req.clone());
        let ws = format!("w{idx}");
        let pane = format!("w{idx}:p1");
        let tab = format!("w{idx}:t1");
        Box::pin(async move {
            Ok(OpenedPane {
                workspace_id: ws,
                pane_id: pane,
                tab_id: Some(tab),
                reused_workspace: false,
            })
        })
    }

    fn start_agent<'a>(
        &'a self,
        req: &'a StartAgentRequest,
    ) -> BoxFuture<'a, Result<StartedAgent, HerdrError>> {
        let mut st = self.state.lock().unwrap();
        let ws = req.pane_id.split(':').next().unwrap_or("w1").to_string();
        st.running.push(RunningAgent {
            name: req.agent_name.clone(),
            agent_kind: req.kind.clone(),
            status: "idle".to_string(),
            workspace_id: ws.clone(),
            pane_id: req.pane_id.clone(),
            tab_id: String::new(),
            cwd: None,
        });
        let name = req.agent_name.clone();
        let kind = req.kind.clone();
        let pane_id = req.pane_id.clone();
        let argv = req.args.clone();
        Box::pin(async move {
            Ok(StartedAgent {
                agent: AgentInfo {
                    name: Some(name),
                    agent: Some(kind),
                    agent_status: "idle".to_string(),
                    pane_id,
                    tab_id: String::new(),
                    workspace_id: ws,
                    cwd: None,
                    focused: false,
                    state_change_seq: 1,
                },
                argv,
            })
        })
    }

    fn prompt_agent<'a>(
        &'a self,
        agent_name: &'a str,
        prompt: &'a str,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        self.state
            .lock()
            .unwrap()
            .prompts
            .push((agent_name.to_string(), prompt.to_string()));
        Box::pin(async move { Ok(()) })
    }

    fn focus_dispatch<'a>(
        &'a self,
        _workspace_id: &'a str,
        _pane_id: &'a str,
        _agent_name: &'a str,
    ) -> BoxFuture<'a, Result<String, HerdrError>> {
        Box::pin(async move { Ok("focused".to_string()) })
    }

    fn close_pane<'a>(&'a self, pane_id: &'a str) -> BoxFuture<'a, Result<bool, HerdrError>> {
        let mut st = self.state.lock().unwrap();
        st.closed_panes.push(pane_id.to_string());
        st.running.retain(|r| r.pane_id != pane_id);
        Box::pin(async move { Ok(true) })
    }

    fn close_workspace<'a>(
        &'a self,
        _workspace_id: &'a str,
    ) -> BoxFuture<'a, Result<bool, HerdrError>> {
        Box::pin(async move { Ok(true) })
    }

    fn report_pane_metadata<'a>(
        &'a self,
        _pane_id: &'a str,
        _meta: &'a PaneMetadata,
    ) -> BoxFuture<'a, Result<(), HerdrError>> {
        Box::pin(async move { Ok(()) })
    }
}

/// Gate runner that passes whenever `answer.txt` in the checked-out workdir contains `"PASS"`.
struct MarkerGateRunner;

impl GateRunner for MarkerGateRunner {
    fn run_command<'a>(
        &'a self,
        workdir: &'a Path,
        _cmd: &'a str,
        _timeout: Duration,
    ) -> BoxFuture<'a, Result<GateCommandOutput, OrchestratorError>> {
        let content = fs::read_to_string(workdir.join("answer.txt")).unwrap_or_default();
        let passed = content.contains("PASS");
        Box::pin(async move {
            Ok(GateCommandOutput {
                exit_code: if passed { 0 } else { 1 },
                stdout: if passed {
                    b"gate passed\n".to_vec()
                } else {
                    Vec::new()
                },
                stderr: if passed {
                    Vec::new()
                } else {
                    b"answer.txt missing PASS\n".to_vec()
                },
                duration_ms: 12,
                timed_out: false,
            })
        })
    }
}

fn init_temp_repo(tag: &str) -> (PathBuf, PathBuf, PathBuf) {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let base =
        std::env::temp_dir().join(format!("qm-frontier-{tag}-{}-{nanos}", std::process::id()));
    let repo = base.join("demo");
    let wt_root = base.join("worktrees");
    fs::create_dir_all(&repo).unwrap();
    let git = |dir: &Path, args: &[&str]| {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .output()
            .unwrap();
        assert!(
            out.status.success(),
            "git {:?} failed: {}",
            args,
            String::from_utf8_lossy(&out.stderr)
        );
    };
    git(&repo, &["init", "-b", "main"]);
    git(&repo, &["config", "user.name", "Test"]);
    git(&repo, &["config", "user.email", "test@example.com"]);
    fs::write(repo.join("answer.txt"), "INITIAL\n").unwrap();
    git(&repo, &["add", "answer.txt"]);
    git(&repo, &["commit", "-m", "initial commit"]);
    (base, repo, wt_root)
}

#[tokio::test]
async fn frontier_end_to_end_receipts_candidates_traces_and_replay_eval() {
    let Some((admin, reader, writer)) =
        setup_db("frontier_end_to_end_receipts_candidates_traces_and_replay_eval").await
    else {
        return;
    };

    let (base, repo, wt_root) = init_temp_repo("e2e");
    let state_dir = base.join("state");
    fs::create_dir_all(&state_dir).unwrap();

    let mut cfg = QmConfig::default();
    cfg.repos
        .insert("demo".to_string(), repo.to_string_lossy().to_string());
    cfg.review_gates.insert(
        "demo".to_string(),
        ReviewGateSection {
            require_clean_worktree: false,
            git_diff_check: false,
            timeout_seconds: Some(30),
            commands: vec![ReviewGateCommand {
                name: "marker-check".to_string(),
                cmd: "check-marker".to_string(),
                timeout_seconds: Some(15),
            }],
        },
    );

    let task = writer
        .create_task(&CreateTaskInput {
            title: "Frontier speculative task".to_string(),
            acceptance_criteria: "- Marker check passes\n".to_string(),
            repo: Some("demo".to_string()),
            actor: "tj".to_string(),
            ..Default::default()
        })
        .await
        .unwrap();

    // -----------------------------------------------------------------------
    // T3.1: Execute real commands with cryptographic receipts
    // -----------------------------------------------------------------------
    let pass_exec = execute_command_with_receipt(
        Some(&writer),
        &ExecReceiptRequest {
            task_id: Some(task.id.clone()),
            argv: vec![
                "sh".to_string(),
                "-c".to_string(),
                "echo receipt-ok".to_string(),
            ],
            cwd: repo.clone(),
            head_sha: None,
            gate_name: "smoke".to_string(),
            actor: "claude".to_string(),
            timeout: Duration::from_secs(10),
            record_receipt: true,
        },
    )
    .await
    .unwrap();
    assert!(pass_exec.passed);
    assert_eq!(pass_exec.exit_code, 0);
    assert_eq!(pass_exec.head_sha.len(), 40);
    let receipt = pass_exec.artifact.expect("receipt persisted");
    assert!(verify_evidence_artifact_receipt(&receipt).unwrap());

    // -----------------------------------------------------------------------
    // T3.2: Multi-candidate fan-out -> gate filter -> comparative review -> select & cleanup
    // -----------------------------------------------------------------------
    let herdr = FakeHerdr::default();
    let cand_worktrees = GitCandidateWorktreePreparer;
    let fast_policy = ReadinessPolicy {
        timeout: Duration::from_secs(2),
        initial_backoff: Duration::from_millis(1),
        max_backoff: Duration::from_millis(5),
    };

    let fanout = execute_multi_candidate_dispatch(
        &writer,
        &cfg,
        &wt_root,
        &herdr,
        &cand_worktrees,
        &MultiCandidateDispatchRequest {
            task_id: task.id.clone(),
            count: 3,
            agent_kind: Some("claude".to_string()),
            model: None,
            candidate_agents: vec!["claude".to_string(), "codex".to_string()],
            candidate_models: vec!["opus".to_string(), "gpt-5".to_string()],
            focus: false,
            actor: Some("tj".to_string()),
            ttl_seconds: None,
            notes_limit: 10,
            readiness: fast_policy,
            agy_settings_path: None,
        },
        |_prime, slot, total, wt, branch, _fencing| {
            format!("candidate {}/{total} at {wt} ({branch})", slot.index)
        },
    )
    .await
    .unwrap();
    assert_eq!(fanout.launched, 3);
    assert_eq!(fanout.failed, 0);
    assert_eq!(fanout.run.candidates.len(), 3);

    // Commit PASS on c1 and c3, FAIL on c2 inside their isolated real git worktrees.
    let commit_answer = |wt_path: &str, body: &str, msg: &str| {
        let p = Path::new(wt_path);
        fs::write(p.join("answer.txt"), body).unwrap();
        assert!(Command::new("git")
            .arg("-C")
            .arg(p)
            .args(["add", "answer.txt"])
            .status()
            .unwrap()
            .success());
        assert!(Command::new("git")
            .arg("-C")
            .arg(p)
            .args(["commit", "-m", msg])
            .status()
            .unwrap()
            .success());
    };
    commit_answer(
        &fanout.run.candidates[0].worktree_path,
        "PASS c1\n",
        "c1 pass",
    );
    commit_answer(
        &fanout.run.candidates[1].worktree_path,
        "FAIL c2\n",
        "c2 fail",
    );
    commit_answer(
        &fanout.run.candidates[2].worktree_path,
        "PASS c3\n",
        "c3 pass",
    );

    let eval_report = execute_candidate_evaluate_and_review(
        &writer,
        &cfg,
        &wt_root,
        &herdr,
        &MarkerGateRunner,
        &CandidateEvaluateRequest {
            task_id: task.id.clone(),
            reviewer_role: "reviewer".to_string(),
            reviewer_agent: Some("codex".to_string()),
            reviewer_model: Some("gpt-5".to_string()),
            actor: "tj".to_string(),
            focus: false,
            no_dispatch: false,
            skip_gates: false,
            notes_limit: 10,
            readiness: fast_policy,
            state_dir: state_dir.clone(),
        },
        |_prime, run, passing, _prep| {
            let ids: Vec<&str> = passing.iter().map(|p| p.candidate_id.as_str()).collect();
            format!("COMPARE {} passing={}", run.run_id, ids.join(","))
        },
    )
    .await
    .unwrap();
    assert_eq!(eval_report.passing_count, 2);
    assert_eq!(eval_report.failed_count, 1);
    assert!(eval_report.reviewer_dispatched);
    assert_eq!(eval_report.run.state, CandidateRunState::Reviewing);

    // Verify comparative reviewer prompt received ONLY c1 and c3 (excluding gate-failed c2).
    let prompts = herdr.state.lock().unwrap().prompts.clone();
    let cmp_prompt = prompts
        .iter()
        .find(|(name, _)| name == &format!("rev-{}-cmp", task.id))
        .expect("comparative reviewer prompted");
    assert!(cmp_prompt
        .1
        .contains(&fanout.run.candidates[0].candidate_id));
    assert!(!cmp_prompt
        .1
        .contains(&fanout.run.candidates[1].candidate_id));
    assert!(cmp_prompt
        .1
        .contains(&fanout.run.candidates[2].candidate_id));

    // Select c3 as winner and clean up losers c1 & c2!
    let c1_path = PathBuf::from(&fanout.run.candidates[0].worktree_path);
    let c2_path = PathBuf::from(&fanout.run.candidates[1].worktree_path);
    let c3_path = PathBuf::from(&fanout.run.candidates[2].worktree_path);
    let sel = execute_candidate_select_and_cleanup(
        &writer,
        &cfg,
        &herdr,
        &cand_worktrees,
        &SelectCandidateWinnerInput {
            task_id: task.id.clone(),
            candidate_id: fanout.run.candidates[2].candidate_id.clone(),
            actor: "reviewer:codex:cmp".to_string(),
            reason: "c3 is simplest".to_string(),
            allow_unvalidated: false,
            now: None,
        },
        true,
    )
    .await
    .unwrap();
    assert_eq!(sel.run.state, CandidateRunState::Selected);
    assert_eq!(sel.cleaned_losers.len(), 2);
    assert!(sel
        .cleaned_losers
        .iter()
        .all(|c| c.cleaned && c.pane_closed && c.worktree_removed && c.branch_deleted));
    assert!(!c1_path.exists());
    assert!(!c2_path.exists());
    assert!(
        c3_path.exists(),
        "winning candidate worktree must stay intact"
    );
    assert_eq!(sel.run.candidates[0].state, CandidateState::Cleaned);
    assert_eq!(sel.run.candidates[1].state, CandidateState::Cleaned);
    assert_eq!(sel.run.candidates[2].state, CandidateState::Winner);

    // Close the task using the verified T3.1 command receipt under --require-receipts!
    let close_res = writer
        .evaluate_close_with_options(
            &EvaluateCloseInput {
                task_id: task.id.clone(),
                actor: "reviewer:codex".to_string(),
                reason: "winner verified".to_string(),
                evaluation: EvaluationInput {
                    criteria: vec![CriterionEvaluation {
                        criterion: "Marker check passes".to_string(),
                        status: CriterionStatus::Passed,
                        evidence: "command receipt verified".to_string(),
                        source: receipt.artifact_id.clone(),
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
    assert!(close_res.closed);

    // -----------------------------------------------------------------------
    // T3.3: Enriched task trace & offline replay eval with local hook telemetry
    // -----------------------------------------------------------------------
    let _ = record_hook_tool_telemetry(
        &state_dir,
        &task.id,
        &HookToolSample {
            tool_name: "Bash".to_string(),
            target: "cargo test".to_string(),
            is_error: false,
            cwd: None,
        },
        Some("abc123:clean"),
        &LoopGuardConfig::default(),
        SystemTime::now(),
    );

    let trace = load_enriched_task_trace(&reader, &state_dir, &task.id)
        .await
        .unwrap();
    assert!(trace.spans.iter().any(|s| s.name == "task.lifecycle"));
    assert!(trace
        .spans
        .iter()
        .any(|s| s.name == "evidence.command_receipt"));
    assert!(trace.spans.iter().any(|s| s.name == "candidate.selected"));
    assert!(trace.spans.iter().any(|s| s.name == "hook.telemetry"));
    assert!(trace.spans.iter().any(|s| s.name == "hook.tool.Bash"));

    let eval_rep = run_offline_replay_eval(
        &reader,
        &state_dir,
        Some("demo"),
        None,
        50,
        SystemTime::now(),
    )
    .await
    .unwrap();
    assert_eq!(eval_rep.tasks_total, 1);
    assert_eq!(eval_rep.tasks_closed, 1);
    assert_eq!(eval_rep.total_command_receipts, 1);
    assert_eq!(eval_rep.multi_candidate_tasks, 1);

    let _ = fs::remove_dir_all(&base);
    let _ = admin
        .execute("SELECT pg_advisory_unlock($1)", &[&FRONTIER_LOCK_KEY])
        .await;
}
