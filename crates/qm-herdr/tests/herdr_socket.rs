use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use qm_core::{
    build_pane_metadata, DispatchMode, PaneMetadataInput, WorktreePreserveReason,
    HERDR_METADATA_SOURCE, TOKEN_QM_MODE, TOKEN_QM_REPO, TOKEN_QM_STATE, TOKEN_QM_STATUS,
    TOKEN_QM_TASK, TOKEN_QM_TITLE,
};
use qm_herdr::{
    delete_merged_branch, evaluate_agent_readiness, git_common_dir, inspect_branch_for_deletion,
    inspect_git_checkout, inspect_worktree_for_cleanup, is_transient_readiness_error,
    list_git_worktrees, prepare_task_worktree, remove_clean_merged_worktree,
    start_and_deliver_prompt, transient_readiness_error_kind, AgentReadiness, BranchDeleteOutcome,
    BranchMergeStatus, HerdrBackend, HerdrError, HerdrSocketClient, LaunchFailureStage,
    OpenPaneRequest, PaneFenceProbe, ReadinessPolicy, SocketHerdrBackend, StartAgentRequest,
    WorktreeInspection, TRANSIENT_RPC_CODE_AGENT_NOT_READY, TRANSIENT_RPC_CODE_AGENT_PANE_BUSY,
};
use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::UnixListener;

fn scratch_dir(tag: &str) -> PathBuf {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!("qm-herdr-{tag}-{}-{nanos}", std::process::id()));
    fs::create_dir_all(&dir).unwrap();
    dir
}

#[derive(Debug, Clone)]
struct RecordedRequest {
    id: String,
    method: String,
    params: Value,
}

type Handler =
    Arc<dyn Fn(&str, &Value) -> Result<Value, (&'static str, &'static str)> + Send + Sync>;

struct FakeHerdrServer {
    socket_path: PathBuf,
    dir: PathBuf,
    requests: Arc<Mutex<Vec<RecordedRequest>>>,
    handle: tokio::task::JoinHandle<()>,
}

impl FakeHerdrServer {
    async fn start(tag: &str, handler: Handler) -> Self {
        let dir = scratch_dir(tag);
        let socket_path = dir.join("herdr.sock");
        let listener = UnixListener::bind(&socket_path).expect("bind fake herdr unix socket");
        let requests = Arc::new(Mutex::new(Vec::new()));
        let reqs_clone = Arc::clone(&requests);

        let handle = tokio::spawn(async move {
            loop {
                let Ok((stream, _)) = listener.accept().await else {
                    break;
                };
                let handler = Arc::clone(&handler);
                let reqs = Arc::clone(&reqs_clone);
                tokio::spawn(async move {
                    let (reader, mut writer) = stream.into_split();
                    let mut buf_reader = BufReader::new(reader);
                    let mut line = String::new();
                    if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
                        return;
                    }
                    let Ok(req) = serde_json::from_str::<Value>(&line) else {
                        return;
                    };
                    let id = req["id"].as_str().unwrap_or("").to_string();
                    let method = req["method"].as_str().unwrap_or("").to_string();
                    let params = req["params"].clone();
                    reqs.lock().unwrap().push(RecordedRequest {
                        id: id.clone(),
                        method: method.clone(),
                        params: params.clone(),
                    });
                    let resp = match handler(&method, &params) {
                        Ok(result) => json!({ "id": id, "result": result }),
                        Err((code, msg)) => json!({
                            "id": id,
                            "error": { "code": code, "message": msg }
                        }),
                    };
                    let mut out = serde_json::to_vec(&resp).unwrap();
                    out.push(b'\n');
                    let _ = writer.write_all(&out).await;
                    let _ = writer.flush().await;
                });
            }
        });

        Self {
            socket_path,
            dir,
            requests,
            handle,
        }
    }

    fn recorded(&self) -> Vec<RecordedRequest> {
        self.requests.lock().unwrap().clone()
    }
}

impl Drop for FakeHerdrServer {
    fn drop(&mut self) {
        self.handle.abort();
        let _ = fs::remove_dir_all(&self.dir);
    }
}

#[tokio::test]
async fn socket_client_exercises_protocol_frames_against_fake_server() {
    let srv = FakeHerdrServer::start(
        "proto",
        Arc::new(|method, _params| match method {
            "ping" => Ok(json!({ "type": "pong" })),
            "agent.list" => Ok(json!({
                "type": "agent_list",
                "agents": [{
                    "name": "t-abc123",
                    "agent": "claude",
                    "agent_status": "idle",
                    "pane_id": "w1:p1",
                    "tab_id": "w1:t1",
                    "workspace_id": "w1",
                    "cwd": "/data/worktrees/repo/t-abc123",
                    "focused": false,
                    "state_change_seq": 7
                }]
            })),
            "agent.get" => Ok(json!({
                "type": "agent_info",
                "agent": {
                    "name": "t-abc123",
                    "agent": "claude",
                    "agent_status": "working",
                    "pane_id": "w1:p1",
                    "tab_id": "w1:t1",
                    "workspace_id": "w1"
                }
            })),
            "workspace.list" => Ok(json!({
                "type": "workspace_list",
                "workspaces": [{
                    "workspace_id": "w1",
                    "label": "t-abc123",
                    "focused": false,
                    "pane_count": 1,
                    "tab_count": 1,
                    "active_tab_id": "w1:t1",
                    "worktree": {
                        "repo_key": "repo",
                        "repo_name": "repo",
                        "repo_root": "/src/repo",
                        "checkout_path": "/data/worktrees/repo/t-abc123",
                        "is_linked_worktree": true
                    }
                }]
            })),
            "workspace.create" => Ok(json!({
                "type": "workspace_created",
                "workspace": { "workspace_id": "w2", "label": "t-def456" },
                "tab": { "tab_id": "w2:t1", "workspace_id": "w2", "label": "shell" },
                "root_pane": { "pane_id": "w2:p1", "workspace_id": "w2", "tab_id": "w2:t1", "cwd": "/data/worktrees/repo/t-def456" }
            })),
            "tab.create" => Ok(json!({
                "type": "tab_created",
                "tab": { "tab_id": "w1:t2", "workspace_id": "w1", "label": "verify" },
                "root_pane": { "pane_id": "w1:p2", "workspace_id": "w1", "tab_id": "w1:t2" }
            })),
            "pane.list" => Ok(json!({
                "type": "pane_list",
                "panes": [{ "pane_id": "w1:p1", "workspace_id": "w1", "tab_id": "w1:t1", "agent": "claude", "cwd": "/data/worktrees/repo/t-abc123" }]
            })),
            "worktree.list" => Ok(json!({
                "type": "worktree_list",
                "worktrees": [{ "path": "/data/worktrees/repo/t-abc123", "branch": "tj/t-abc123", "is_linked_worktree": true, "open_workspace_id": "w1" }]
            })),
            "worktree.open" => Ok(json!({
                "type": "worktree_opened",
                "already_open": true,
                "workspace": { "workspace_id": "w1", "label": "t-abc123" },
                "tab": { "tab_id": "w1:t1", "workspace_id": "w1" },
                "root_pane": { "pane_id": "w1:p1", "workspace_id": "w1", "tab_id": "w1:t1" },
                "worktree": { "path": "/data/worktrees/repo/t-abc123", "branch": "tj/t-abc123", "is_linked_worktree": true }
            })),
            "agent.start" => Ok(json!({
                "type": "agent_started",
                "agent": {
                    "name": "t-def456",
                    "agent": "codex",
                    "agent_status": "idle",
                    "pane_id": "w2:p1",
                    "tab_id": "w2:t1",
                    "workspace_id": "w2"
                },
                "argv": ["codex", "--model", "gpt-6-astra"]
            })),
            "agent.prompt" => Ok(json!({
                "type": "agent_prompted",
                "agent": {
                    "name": "t-def456",
                    "agent": "codex",
                    "agent_status": "working",
                    "pane_id": "w2:p1",
                    "tab_id": "w2:t1",
                    "workspace_id": "w2"
                }
            })),
            "tab.rename" | "agent.focus" | "agent.rename" | "workspace.focus"
            | "workspace.close" | "pane.focus" | "pane.send_input" => Ok(json!({})),
            _ => Err(("unknown_method", "not implemented")),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path);
    client.ping().await.unwrap();

    let agents = client.agent_list().await.unwrap();
    assert_eq!(agents.len(), 1);
    assert_eq!(agents[0].name.as_deref(), Some("t-abc123"));
    assert_eq!(agents[0].pane_id, "w1:p1");

    let single = client.agent_get("t-abc123").await.unwrap();
    assert_eq!(single.agent_status, "working");

    let workspaces = client.workspace_list().await.unwrap();
    assert_eq!(workspaces.len(), 1);
    assert_eq!(
        workspaces[0].worktree.as_ref().unwrap().checkout_path,
        "/data/worktrees/repo/t-abc123"
    );

    let mut env = BTreeMap::new();
    env.insert("QUARTERMASTER_TASK".to_string(), "t-def456".to_string());
    let created = client
        .workspace_create("/data/worktrees/repo/t-def456", "t-def456", &env, false)
        .await
        .unwrap();
    assert_eq!(created.workspace_id, "w2");
    assert_eq!(created.pane_id, "w2:p1");
    assert_eq!(created.tab_id.as_deref(), Some("w2:t1"));

    let tab = client
        .tab_create("w1", "/data/worktrees/repo/t-abc123", "verify", &env, true)
        .await
        .unwrap();
    assert_eq!(tab.tab_id, "w1:t2");
    assert_eq!(tab.pane_id, "w1:p2");
    client
        .tab_rename("w2:t1", "Implement feature")
        .await
        .unwrap();

    let panes = client.pane_list(Some("w1")).await.unwrap();
    assert_eq!(panes.len(), 1);
    assert_eq!(panes[0].pane_id, "w1:p1");

    let wts = client.worktree_list("/src/repo").await.unwrap();
    assert_eq!(wts.len(), 1);
    let wt_open = client
        .worktree_open(
            "/src/repo",
            "/data/worktrees/repo/t-abc123",
            "t-abc123",
            false,
        )
        .await
        .unwrap();
    assert!(wt_open.already_open);

    let started = client
        .agent_start(
            "t-def456",
            "codex",
            "w2:p1",
            &["--model".to_string(), "gpt-6-astra".to_string()],
            30_000,
        )
        .await
        .unwrap();
    assert_eq!(started.agent.name.as_deref(), Some("t-def456"));
    assert_eq!(started.argv, vec!["codex", "--model", "gpt-6-astra"]);

    let prompted = client
        .agent_prompt("t-def456", "hello prime")
        .await
        .unwrap();
    assert_eq!(prompted.agent_status, "working");

    client.agent_focus("t-def456").await.unwrap();
    client.agent_rename("w2:p1", "t-def456").await.unwrap();
    client.pane_focus("w2:p1").await.unwrap();
    client
        .pane_send_input("w2:p1", Some("echo hi"), &["enter".to_string()])
        .await
        .unwrap();
    client.workspace_focus("w2").await.unwrap();
    client.workspace_close("w2").await.unwrap();

    let recorded = srv.recorded();
    let ws_create = recorded
        .iter()
        .find(|r| r.method == "workspace.create")
        .expect("workspace.create frame");
    assert_eq!(ws_create.id, "quartermaster");
    assert_eq!(ws_create.params["env"]["QUARTERMASTER_TASK"], "t-def456");
    assert_eq!(ws_create.params["focus"], false);

    let ag_start = recorded
        .iter()
        .find(|r| r.method == "agent.start")
        .expect("agent.start frame");
    assert_eq!(ag_start.params["name"], "t-def456");
    assert_eq!(ag_start.params["kind"], "codex");
    assert_eq!(ag_start.params["pane_id"], "w2:p1");
    assert_eq!(ag_start.params["args"], json!(["--model", "gpt-6-astra"]));

    let ag_prompt = recorded
        .iter()
        .find(|r| r.method == "agent.prompt")
        .expect("agent.prompt frame");
    assert_eq!(ag_prompt.params["target"], "t-def456");
    assert_eq!(ag_prompt.params["text"], "hello prime");
}

#[tokio::test]
async fn socket_client_surfaces_rpc_errors_missing_socket_and_timeouts() {
    let missing = HerdrSocketClient::new("/nonexistent/qm-herdr-missing.sock");
    let err = missing.ping().await.unwrap_err();
    assert!(matches!(err, HerdrError::SocketNotFound(_)));

    let srv = FakeHerdrServer::start(
        "errors",
        Arc::new(|method, _params| match method {
            "workspace.get" => Err(("workspace_not_found", "no such workspace")),
            "agent.prompt" => Err(("agent_blocked", "agent is waiting at a prompt")),
            _ => Ok(json!({})),
        }),
    )
    .await;
    let client = HerdrSocketClient::new(&srv.socket_path);
    let err = client.workspace_get("w-missing").await.unwrap_err();
    assert!(err.is_rpc_code("workspace_not_found"));
    let err2 = client.agent_prompt("t-1", "hi").await.unwrap_err();
    assert!(err2.is_rpc_code("agent_blocked"));

    // Slow server that never writes a response triggers HerdrError::Timeout.
    let slow_dir = scratch_dir("timeout");
    let slow_sock = slow_dir.join("slow.sock");
    let listener = UnixListener::bind(&slow_sock).unwrap();
    let slow_task = tokio::spawn(async move {
        if let Ok((_stream, _)) = listener.accept().await {
            tokio::time::sleep(Duration::from_secs(5)).await;
        }
    });
    let fast_client = HerdrSocketClient::new(&slow_sock).with_timeout(Duration::from_millis(80));
    let timeout_err = fast_client.ping().await.unwrap_err();
    assert!(matches!(timeout_err, HerdrError::Timeout { .. }));
    slow_task.abort();
    let _ = fs::remove_dir_all(&slow_dir);
}

#[tokio::test]
async fn focus_dispatch_falls_back_from_agent_to_pane_to_workspace() {
    let srv = FakeHerdrServer::start(
        "focus-fallback",
        Arc::new(|method, params| match method {
            "agent.focus" => Err(("agent_not_found", "exited")),
            "pane.focus" if params["pane_id"] == "w1:p-gone" => {
                Err(("pane_not_found", "pane closed"))
            }
            "pane.focus" => Ok(json!({})),
            "workspace.focus" => Ok(json!({})),
            _ => Ok(json!({})),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path);
    let via_pane = client
        .focus_dispatch("w1", "w1:p1", "t-abc123")
        .await
        .unwrap();
    assert_eq!(via_pane, "pane:w1:p1");

    let via_ws = client
        .focus_dispatch("w1", "w1:p-gone", "t-abc123")
        .await
        .unwrap();
    assert_eq!(via_ws, "workspace:w1");

    let methods: Vec<String> = srv.recorded().into_iter().map(|r| r.method).collect();
    assert_eq!(
        methods,
        vec![
            "agent.focus",
            "pane.focus",
            "agent.focus",
            "pane.focus",
            "workspace.focus",
        ]
    );
}

#[tokio::test]
async fn socket_backend_reuses_existing_workspace_with_tab_env_and_starts_agent() {
    let srv = FakeHerdrServer::start(
        "backend",
        Arc::new(|method, _params| match method {
            "workspace.list" => Ok(json!({
                "type": "workspace_list",
                "workspaces": [{
                    "workspace_id": "w-existing",
                    "label": "t-reuse1",
                    "worktree": {
                        "repo_key": "r",
                        "repo_name": "r",
                        "repo_root": "/src/r",
                        "checkout_path": "/data/worktrees/r/t-reuse1",
                        "is_linked_worktree": true
                    }
                }]
            })),
            "tab.create" => Ok(json!({
                "type": "tab_created",
                "tab": { "tab_id": "w-existing:t2", "workspace_id": "w-existing", "label": "Reuse" },
                "root_pane": { "pane_id": "w-existing:p2", "workspace_id": "w-existing", "tab_id": "w-existing:t2" }
            })),
            "agent.start" => Ok(json!({
                "type": "agent_started",
                "agent": {
                    "name": "t-reuse1",
                    "agent": "claude",
                    "agent_status": "idle",
                    "pane_id": "w-existing:p2",
                    "tab_id": "w-existing:t2",
                    "workspace_id": "w-existing"
                },
                "argv": ["claude"]
            })),
            _ => Ok(json!({})),
        }),
    )
    .await;

    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path));
    let mut env = BTreeMap::new();
    env.insert("QUARTERMASTER_TASK".to_string(), "t-reuse1".to_string());
    let opened = backend
        .open_or_reuse_pane(&OpenPaneRequest {
            worktree_path: "/data/worktrees/r/t-reuse1".to_string(),
            agent_name: "t-reuse1".to_string(),
            tab_label: "Reuse".to_string(),
            env,
            focus: false,
        })
        .await
        .unwrap();
    assert!(opened.reused_workspace);
    assert_eq!(opened.workspace_id, "w-existing");
    assert_eq!(opened.pane_id, "w-existing:p2");

    let started = backend
        .start_agent(&StartAgentRequest {
            agent_name: "t-reuse1".to_string(),
            kind: "claude".to_string(),
            pane_id: opened.pane_id,
            args: vec![],
            timeout_ms: 15_000,
        })
        .await
        .unwrap();
    assert_eq!(started.agent.pane_id, "w-existing:p2");

    let tab_req = srv
        .recorded()
        .into_iter()
        .find(|r| r.method == "tab.create")
        .expect("tab.create must be used when reusing an existing workspace");
    assert_eq!(tab_req.params["env"]["QUARTERMASTER_TASK"], "t-reuse1");
}

fn init_scratch_git_repo(dir: &Path) {
    let run = |args: &[&str]| {
        let out = Command::new("git")
            .arg("-C")
            .arg(dir)
            .args(args)
            .env_remove("GIT_DIR")
            .env_remove("GIT_WORK_TREE")
            .output()
            .expect("run git");
        assert!(
            out.status.success(),
            "git {args:?} failed: {}",
            String::from_utf8_lossy(&out.stderr)
        );
    };
    fs::create_dir_all(dir).unwrap();
    run(&["init", "-b", "main"]);
    run(&["config", "user.email", "test@example.com"]);
    run(&["config", "user.name", "Test User"]);
    fs::write(dir.join("README.md"), "hello\n").unwrap();
    run(&["add", "README.md"]);
    run(&["commit", "-m", "initial commit"]);
}

#[test]
fn prepare_task_worktree_creates_and_reuses_without_duplicating() {
    let tmp = scratch_dir("worktree");
    let repo = tmp.join("demo-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo);

    let first = prepare_task_worktree(
        &repo,
        &wt_root,
        "tj/",
        "main",
        "t-1a2b3c",
        "Build prime command",
    )
    .unwrap();
    assert!(!first.reused);
    assert!(first.path.is_dir());
    assert!(first.path.starts_with(wt_root.join("demo-repo")));
    assert_eq!(first.branch, "tj/t-1a2b3c-build-prime-command");

    // Second call for the same task reuses the existing worktree rather than duplicating.
    let second = prepare_task_worktree(
        &repo,
        &wt_root,
        "tj/",
        "main",
        "t-1a2b3c",
        "Build prime command",
    )
    .unwrap();
    assert!(second.reused);
    assert_eq!(
        fs::canonicalize(&second.path).unwrap(),
        fs::canonicalize(&first.path).unwrap()
    );
    assert_eq!(second.branch, first.branch);

    let all_wts = list_git_worktrees(&repo).unwrap();
    assert_eq!(
        all_wts.len(),
        2,
        "expected main checkout + 1 linked worktree"
    );

    let _ = fs::remove_dir_all(&tmp);
}

#[test]
fn evaluate_agent_readiness_handles_interactive_ready_launch_pending_and_statuses() {
    assert!(matches!(
        evaluate_agent_readiness("unknown", Some(false), Some(true)),
        AgentReadiness::NotReady { .. }
    ));
    assert!(matches!(
        evaluate_agent_readiness("idle", Some(false), None),
        AgentReadiness::NotReady { .. }
    ));
    assert!(matches!(
        evaluate_agent_readiness("blocked", Some(true), None),
        AgentReadiness::NotReady { .. }
    ));
    assert!(matches!(
        evaluate_agent_readiness("stopped", Some(true), None),
        AgentReadiness::NotReady { .. }
    ));
    assert!(matches!(
        evaluate_agent_readiness("unknown", None, None),
        AgentReadiness::NotReady { .. }
    ));
    assert_eq!(
        evaluate_agent_readiness("idle", Some(true), Some(false)),
        AgentReadiness::Ready
    );
    assert_eq!(
        evaluate_agent_readiness("idle", None, None),
        AgentReadiness::Ready
    );
    assert_eq!(
        evaluate_agent_readiness("unknown", Some(true), None),
        AgentReadiness::Ready
    );
}

#[tokio::test]
async fn socket_backend_waits_for_interactive_ready_and_retries_transient_agent_not_ready() {
    let start_calls = Arc::new(AtomicUsize::new(0));
    let get_calls = Arc::new(AtomicUsize::new(0));
    let prompt_calls = Arc::new(AtomicUsize::new(0));

    let sc = Arc::clone(&start_calls);
    let gc = Arc::clone(&get_calls);
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "ready-retry",
        Arc::new(move |method, _params| match method {
            "agent.start" => {
                let n = sc.fetch_add(1, Ordering::SeqCst);
                if n == 0 {
                    Err(("agent_not_ready", "shell not at prompt yet"))
                } else {
                    Ok(json!({
                        "type": "agent_started",
                        "agent": {
                            "name": "t-retry1",
                            "agent": "claude",
                            "agent_status": "unknown",
                            "pane_id": "w1:p1",
                            "tab_id": "w1:t1",
                            "workspace_id": "w1",
                            "interactive_ready": false,
                            "launch_pending": true
                        },
                        "argv": ["claude"]
                    }))
                }
            }
            "agent.get" => {
                if sc.load(Ordering::SeqCst) < 2 {
                    return Err(("agent_not_found", "not started yet"));
                }
                let n = gc.fetch_add(1, Ordering::SeqCst);
                let ready = n >= 2;
                Ok(json!({
                    "type": "agent_info",
                    "agent": {
                        "name": "t-retry1",
                        "agent": "claude",
                        "agent_status": if ready { "idle" } else { "unknown" },
                        "pane_id": "w1:p1",
                        "tab_id": "w1:t1",
                        "workspace_id": "w1",
                        "interactive_ready": ready,
                        "launch_pending": !ready
                    }
                }))
            }
            "agent.prompt" => {
                let n = pc.fetch_add(1, Ordering::SeqCst);
                if n == 0 {
                    Err(("agent_not_ready", "pane initializing"))
                } else {
                    Ok(json!({
                        "type": "agent_prompted",
                        "agent": {
                            "name": "t-retry1",
                            "agent": "claude",
                            "agent_status": "working",
                            "pane_id": "w1:p1",
                            "tab_id": "w1:t1",
                            "workspace_id": "w1",
                            "interactive_ready": true
                        }
                    }))
                }
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(25),
        timeout: Duration::from_secs(2),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);

    // Exercise the exact two-step sequence used by `qm-schedule-runner`
    // (`start_agent` then `prompt_agent`) without modifying schedule-runner.
    let started = backend
        .start_agent(&StartAgentRequest {
            agent_name: "t-retry1".to_string(),
            kind: "claude".to_string(),
            pane_id: "w1:p1".to_string(),
            args: vec![],
            timeout_ms: 15_000,
        })
        .await
        .expect("start_agent should succeed after transient agent_not_ready + readiness wait");
    assert_eq!(started.agent.pane_id, "w1:p1");

    backend
        .prompt_agent("t-retry1", "deliver prime")
        .await
        .expect("prompt_agent should succeed after transient agent_not_ready");

    assert_eq!(start_calls.load(Ordering::SeqCst), 2);
    assert!(get_calls.load(Ordering::SeqCst) >= 3);
    assert_eq!(prompt_calls.load(Ordering::SeqCst), 2);
}

#[tokio::test]
async fn start_and_deliver_prompt_recovers_when_agent_start_leaves_agent_booting_in_pane() {
    let start_calls = Arc::new(AtomicUsize::new(0));
    let get_calls = Arc::new(AtomicUsize::new(0));
    let prompt_calls = Arc::new(AtomicUsize::new(0));

    let sc = Arc::clone(&start_calls);
    let gc = Arc::clone(&get_calls);
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "booting-in-pane",
        Arc::new(move |method, _params| match method {
            "agent.start" => {
                sc.fetch_add(1, Ordering::SeqCst);
                // Herdr launched the agent into the pane, registered its name,
                // and returned agent_not_ready while startup completes.
                Err(("agent_not_ready", "agent still starting in pane"))
            }
            "agent.get" => {
                let n = gc.fetch_add(1, Ordering::SeqCst);
                let ready = n >= 2;
                Ok(json!({
                    "type": "agent_info",
                    "agent": {
                        "name": "t-boot1",
                        "agent": "claude",
                        "agent_status": if ready { "idle" } else { "unknown" },
                        "pane_id": "w2:p1",
                        "tab_id": "w2:t1",
                        "workspace_id": "w2",
                        "interactive_ready": ready
                    }
                }))
            }
            "agent.prompt" => {
                pc.fetch_add(1, Ordering::SeqCst);
                Ok(json!({
                    "type": "agent_prompted",
                    "agent": {
                        "name": "t-boot1",
                        "agent": "claude",
                        "agent_status": "working",
                        "pane_id": "w2:p1",
                        "tab_id": "w2:t1",
                        "workspace_id": "w2",
                        "interactive_ready": true
                    }
                }))
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(25),
        timeout: Duration::from_secs(2),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);
    let req = StartAgentRequest {
        agent_name: "t-boot1".to_string(),
        kind: "claude".to_string(),
        pane_id: "w2:p1".to_string(),
        args: vec![],
        timeout_ms: 15_000,
    };

    start_and_deliver_prompt(&backend, &req, "hello prime", policy)
        .await
        .expect("should wait for already-booting agent instead of failing");

    assert_eq!(
        start_calls.load(Ordering::SeqCst),
        1,
        "must not re-run agent.start when the agent is already registered and booting in the pane"
    );
    assert!(get_calls.load(Ordering::SeqCst) >= 3);
    assert_eq!(prompt_calls.load(Ordering::SeqCst), 1);
}

#[tokio::test]
async fn start_and_deliver_prompt_never_ready_fails_within_bounded_timeout() {
    let prompt_calls = Arc::new(AtomicUsize::new(0));
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "never-ready",
        Arc::new(move |method, _params| match method {
            "agent.start" => Ok(json!({
                "type": "agent_started",
                "agent": {
                    "name": "t-stuck1",
                    "agent": "claude",
                    "agent_status": "blocked",
                    "pane_id": "w3:p1",
                    "tab_id": "w3:t1",
                    "workspace_id": "w3",
                    "interactive_ready": false
                },
                "argv": ["claude"]
            })),
            "agent.get" => Ok(json!({
                "type": "agent_info",
                "agent": {
                    "name": "t-stuck1",
                    "agent": "claude",
                    "agent_status": "blocked",
                    "pane_id": "w3:p1",
                    "tab_id": "w3:t1",
                    "workspace_id": "w3",
                    "interactive_ready": false
                }
            })),
            "agent.prompt" => {
                pc.fetch_add(1, Ordering::SeqCst);
                Ok(json!({}))
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(20),
        timeout: Duration::from_millis(80),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);
    let req = StartAgentRequest {
        agent_name: "t-stuck1".to_string(),
        kind: "claude".to_string(),
        pane_id: "w3:p1".to_string(),
        args: vec![],
        timeout_ms: 15_000,
    };

    let started_at = Instant::now();
    let err = start_and_deliver_prompt(&backend, &req, "hello prime", policy)
        .await
        .expect_err("never-ready pane must fail after bounded timeout");
    let elapsed = started_at.elapsed();

    assert_eq!(err.stage, LaunchFailureStage::Readiness);
    assert!(err.attempts >= 2);
    assert!(err.error.is_rpc_code("agent_not_ready"));
    assert_eq!(
        prompt_calls.load(Ordering::SeqCst),
        0,
        "must never send prompt while pane is not ready"
    );
    assert!(
        elapsed < Duration::from_secs(2),
        "bounded timeout should fail promptly, elapsed={elapsed:?}"
    );
}

struct ChildGuard(std::process::Child);

impl Drop for ChildGuard {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[tokio::test]
async fn socket_backend_inspect_pane_probes_live_fence_and_handles_missing_and_fallback() {
    let armed_child = ChildGuard(
        Command::new("sleep")
            .arg("30")
            .env("QUARTERMASTER_TASK", "t-armed1")
            .spawn()
            .expect("spawn armed sleep helper"),
    );
    let unarmed_child = ChildGuard(
        Command::new("sleep")
            .arg("30")
            .env_remove("QUARTERMASTER_TASK")
            .spawn()
            .expect("spawn unarmed sleep helper"),
    );
    let armed_pid = armed_child.0.id();
    let unarmed_pid = unarmed_child.0.id();

    let srv = FakeHerdrServer::start(
        "inspect-pane",
        Arc::new(move |method, params| match method {
            "pane.get" => match params["pane_id"].as_str().unwrap_or("") {
                "w1:p1" => Ok(json!({
                    "type": "pane_info",
                    "pane": {
                        "pane_id": "w1:p1",
                        "workspace_id": "w1",
                        "tab_id": "w1:t1",
                        "agent": "agy",
                        "agent_status": "working",
                        "cwd": "/data/worktrees/repo/t-armed1",
                        "foreground_cwd": "/data/worktrees/repo/t-armed1",
                        "focused": false
                    }
                })),
                "w2:p1" => Ok(json!({
                    "type": "pane_info",
                    "pane": {
                        "pane_id": "w2:p1",
                        "workspace_id": "w2",
                        "tab_id": "w2:t1",
                        "agent": "agy",
                        "agent_status": "idle",
                        "cwd": "/data/worktrees/repo/t-unarm1",
                        "focused": false
                    }
                })),
                "w3:p1" => Ok(json!({
                    "type": "pane_info",
                    "pane": {
                        "pane_id": "w3:p1",
                        "workspace_id": "w3",
                        "tab_id": "w3:t1",
                        "agent": "claude",
                        "agent_status": "idle",
                        "cwd": "/data/worktrees/repo/t-unver1",
                        "focused": false
                    }
                })),
                _ => Err(("pane_not_found", "no such pane")),
            },
            "agent.list" => Ok(json!({
                "type": "agent_list",
                "agents": [{
                    "name": "t-armed1",
                    "agent": "agy",
                    "agent_status": "working",
                    "pane_id": "w1:p1",
                    "tab_id": "w1:t1",
                    "workspace_id": "w1",
                    "cwd": "/data/worktrees/repo/t-armed1"
                }]
            })),
            "workspace.get" => {
                let ws = params["workspace_id"].as_str().unwrap_or("");
                Ok(json!({
                    "type": "workspace_info",
                    "workspace": {
                        "workspace_id": ws,
                        "label": if ws == "w1" { "t-armed1" } else { "" },
                        "focused": false,
                        "pane_count": 1,
                        "tab_count": 1,
                        "active_tab_id": format!("{ws}:t1")
                    }
                }))
            }
            "pane.process_info" => match params["pane_id"].as_str().unwrap_or("") {
                "w1:p1" => Ok(json!({
                    "type": "pane_process_info",
                    "process_info": {
                        "pane_id": "w1:p1",
                        "shell_pid": armed_pid,
                        "foreground_process_group_id": armed_pid,
                        "foreground_processes": [{
                            "pid": armed_pid,
                            "name": "agy",
                            "cmdline": "agy --model model-x",
                            "argv": ["agy", "--model", "model-x"],
                            "cwd": "/data/worktrees/repo/t-armed1"
                        }]
                    }
                })),
                "w2:p1" => Ok(json!({
                    "type": "pane_process_info",
                    "process_info": {
                        "pane_id": "w2:p1",
                        "shell_pid": unarmed_pid,
                        "foreground_process_group_id": unarmed_pid,
                        "foreground_processes": [{
                            "pid": unarmed_pid,
                            "name": "agy",
                            "cmdline": "agy",
                            "argv": ["agy"],
                            "cwd": "/data/worktrees/repo/t-unarm1"
                        }]
                    }
                })),
                _ => Err(("unknown_method", "pane.process_info unsupported")),
            },
            _ => Err(("unknown_method", "unsupported")),
        }),
    )
    .await;

    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path));

    // Missing pane returns Ok(None).
    assert!(backend.inspect_pane("w999:p9").await.unwrap().is_none());

    // Armed pane observes QUARTERMASTER_TASK and argv model.
    let armed = backend
        .inspect_pane("w1:p1")
        .await
        .unwrap()
        .expect("w1:p1 must exist");
    assert_eq!(armed.workspace_id, "w1");
    assert_eq!(armed.tab_id.as_deref(), Some("w1:t1"));
    assert_eq!(armed.agent_name.as_deref(), Some("t-armed1"));
    assert_eq!(armed.agent_kind.as_deref(), Some("agy"));
    assert_eq!(armed.foreground_argv, vec!["agy", "--model", "model-x"]);
    #[cfg(target_os = "linux")]
    assert_eq!(
        armed.env_probe,
        PaneFenceProbe::Observed {
            value: Some("t-armed1".to_string()),
            pid: Some(armed_pid),
            process: "agy".to_string(),
        }
    );

    // Unarmed pane explicitly observes absence of QUARTERMASTER_TASK.
    let unarmed = backend
        .inspect_pane("w2:p1")
        .await
        .unwrap()
        .expect("w2:p1 must exist");
    #[cfg(target_os = "linux")]
    assert_eq!(
        unarmed.env_probe,
        PaneFenceProbe::Observed {
            value: None,
            pid: Some(unarmed_pid),
            process: "agy".to_string(),
        }
    );

    // Missing pane.process_info surfaces Unavailable rather than assuming armed.
    let unverified = backend
        .inspect_pane("w3:p1")
        .await
        .unwrap()
        .expect("w3:p1 must exist");
    assert!(matches!(
        unverified.env_probe,
        PaneFenceProbe::Unavailable { .. }
    ));

    // Fallback to pane.list when pane.get returns unknown_method.
    let fallback_srv = FakeHerdrServer::start(
        "inspect-fallback",
        Arc::new(|method, _params| match method {
            "pane.list" => Ok(json!({
                "type": "pane_list",
                "panes": [{
                    "pane_id": "w7:p2",
                    "workspace_id": "w7",
                    "tab_id": "w7:t2",
                    "agent": "codex",
                    "cwd": "/data/worktrees/repo/t-fb0001"
                }]
            })),
            "agent.list" => Ok(json!({ "type": "agent_list", "agents": [] })),
            "workspace.list" => Ok(json!({ "type": "workspace_list", "workspaces": [] })),
            _ => Err(("unknown_method", "unsupported")),
        }),
    )
    .await;
    let fb_backend = SocketHerdrBackend::new(HerdrSocketClient::new(&fallback_srv.socket_path));
    assert!(fb_backend.inspect_pane("w7:p9").await.unwrap().is_none());
    let fb = fb_backend
        .inspect_pane("w7:p2")
        .await
        .unwrap()
        .expect("pane.list fallback should find w7:p2");
    assert_eq!(fb.workspace_id, "w7");
    assert_eq!(fb.agent_kind.as_deref(), Some("codex"));
}

#[test]
fn inspect_git_checkout_resolves_linked_worktree_branch_and_shared_common_dir() {
    let tmp = scratch_dir("git-checkout");
    let repo = tmp.join("demo-repo");
    let other_repo = tmp.join("other-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo);
    init_scratch_git_repo(&other_repo);

    let prep =
        prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-1a2b3c", "Inspect").unwrap();
    let subdir = prep.path.join("nested/dir");
    fs::create_dir_all(&subdir).unwrap();

    let from_subdir = inspect_git_checkout(&subdir).expect("linked worktree subdir should inspect");
    assert_eq!(
        fs::canonicalize(&from_subdir.toplevel).unwrap(),
        fs::canonicalize(&prep.path).unwrap()
    );
    assert!(from_subdir.is_linked_worktree);
    assert_eq!(from_subdir.branch.as_deref(), Some(prep.branch.as_str()));
    assert_eq!(Some(from_subdir.common_dir.clone()), git_common_dir(&repo));
    assert_ne!(Some(from_subdir.common_dir), git_common_dir(&other_repo));

    let _ = fs::remove_dir_all(&tmp);
}

#[tokio::test]
async fn socket_backend_cleanup_methods_close_workspace_pane_and_handle_already_gone() {
    let srv = FakeHerdrServer::start(
        "cleanup-rpc",
        Arc::new(|method, params| match method {
            "pane.list" => {
                if params["workspace_id"] == "w-gone" {
                    Err(("workspace_not_found", "gone"))
                } else {
                    Ok(json!({
                        "type": "pane_list",
                        "panes": [{
                            "pane_id": "w1:p1",
                            "workspace_id": "w1",
                            "tab_id": "w1:t1"
                        }]
                    }))
                }
            }
            "workspace.get" => {
                if params["workspace_id"] == "w-gone" {
                    Err(("workspace_not_found", "gone"))
                } else {
                    Ok(json!({
                        "type": "workspace_info",
                        "workspace": {
                            "workspace_id": "w1",
                            "label": "t-clean1",
                            "pane_count": 1,
                            "tab_count": 1
                        }
                    }))
                }
            }
            "workspace.close" => {
                if params["workspace_id"] == "w-gone" {
                    Err(("workspace_not_found", "already gone"))
                } else {
                    Ok(json!({}))
                }
            }
            "pane.close" => {
                if params["pane_id"] == "w1:p-gone" {
                    Err(("pane_not_found", "already gone"))
                } else {
                    Ok(json!({}))
                }
            }
            "tab.close" => Ok(json!({})),
            "agent.get" => {
                if params["target"] == "t-gone" {
                    Err(("agent_not_found", "missing"))
                } else {
                    Ok(json!({
                        "type": "agent_info",
                        "agent": {
                            "name": "t-live1",
                            "agent": "claude",
                            "agent_status": "working",
                            "pane_id": "w1:p1",
                            "workspace_id": "w1"
                        }
                    }))
                }
            }
            _ => Err(("unknown_method", "unsupported")),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path);
    client.tab_close("w1:t1").await.unwrap();

    let backend = SocketHerdrBackend::new(client);
    assert!(backend
        .list_workspace_panes("w-gone")
        .await
        .unwrap()
        .is_none());
    assert_eq!(
        backend
            .list_workspace_panes("w1")
            .await
            .unwrap()
            .unwrap()
            .len(),
        1
    );
    assert!(backend.get_workspace("w-gone").await.unwrap().is_none());
    assert_eq!(
        backend
            .get_workspace("w1")
            .await
            .unwrap()
            .unwrap()
            .workspace_id,
        "w1"
    );
    assert!(backend.get_agent("t-gone").await.unwrap().is_none());
    assert_eq!(
        backend
            .get_agent("t-live1")
            .await
            .unwrap()
            .unwrap()
            .agent_status,
        "working"
    );

    assert!(backend.close_workspace("w1").await.unwrap());
    assert!(!backend.close_workspace("w-gone").await.unwrap());
    assert!(backend.close_pane("w1:p1").await.unwrap());
    assert!(!backend.close_pane("w1:p-gone").await.unwrap());

    let methods: Vec<String> = srv.recorded().into_iter().map(|r| r.method).collect();
    assert!(methods.contains(&"workspace.close".to_string()));
    assert!(methods.contains(&"pane.close".to_string()));
    assert!(methods.contains(&"tab.close".to_string()));
}

fn run_git_ok(dir: &Path, args: &[&str]) {
    let out = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(args)
        .env_remove("GIT_DIR")
        .env_remove("GIT_WORK_TREE")
        .output()
        .expect("run git");
    assert!(
        out.status.success(),
        "git -C {} {args:?} failed: {}",
        dir.display(),
        String::from_utf8_lossy(&out.stderr)
    );
}

#[test]
fn worktree_cleanup_enforces_dirty_unmerged_main_checkout_and_clean_merged_rails() {
    let tmp = scratch_dir("worktree-cleanup");
    let repo = tmp.join("demo-repo");
    let wt_root = tmp.join("worktrees");
    init_scratch_git_repo(&repo);

    // Main checkout must NEVER be approved for removal.
    let main_ins = inspect_worktree_for_cleanup(&repo, Some(&repo), "main").unwrap();
    assert!(matches!(
        main_ins,
        WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::MainCheckout,
            ..
        }
    ));

    // 1. Clean worktree with branch merged into main -> CleanMerged, removed cleanly, branch deleted.
    let wt_clean =
        prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-cln001", "Clean merged").unwrap();
    fs::write(wt_clean.path.join("merged.txt"), "shipped\n").unwrap();
    run_git_ok(&wt_clean.path, &["add", "merged.txt"]);
    run_git_ok(&wt_clean.path, &["commit", "-m", "shipped change"]);
    run_git_ok(
        &repo,
        &["merge", "--no-ff", &wt_clean.branch, "-m", "merge clean"],
    );

    let ins = inspect_worktree_for_cleanup(&wt_clean.path, Some(&repo), "main").unwrap();
    let (repo_root, toplevel) = match ins {
        WorktreeInspection::CleanMerged {
            repo_root,
            toplevel,
            ref checked_out_branch,
            ..
        } => {
            assert_eq!(
                checked_out_branch.as_deref(),
                Some(wt_clean.branch.as_str())
            );
            (repo_root, toplevel)
        }
        other => panic!("expected CleanMerged, got {other:?}"),
    };
    assert!(matches!(
        inspect_branch_for_deletion(&repo_root, &wt_clean.branch, "main", Some(&toplevel)).unwrap(),
        BranchMergeStatus::Merged { .. }
    ));
    assert!(remove_clean_merged_worktree(&repo_root, &toplevel).unwrap());
    assert!(!wt_clean.path.exists());
    assert!(matches!(
        delete_merged_branch(&repo_root, &wt_clean.branch, "main").unwrap(),
        BranchDeleteOutcome::Deleted { .. }
    ));
    assert_eq!(
        delete_merged_branch(&repo_root, &wt_clean.branch, "main").unwrap(),
        BranchDeleteOutcome::AlreadyGone
    );

    // 2. Dirty worktree (modified tracked file + untracked file) -> Preserve(Dirty).
    let wt_dirty =
        prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-drt001", "Dirty wt").unwrap();
    fs::write(wt_dirty.path.join("README.md"), "uncommitted edit\n").unwrap();
    fs::create_dir_all(wt_dirty.path.join("nested")).unwrap();
    fs::write(wt_dirty.path.join("nested/untracked.txt"), "wip\n").unwrap();
    let dirty_ins = inspect_worktree_for_cleanup(&wt_dirty.path, Some(&repo), "main").unwrap();
    match dirty_ins {
        WorktreeInspection::Preserve {
            reason,
            dirty,
            unmerged,
            detail,
            ..
        } => {
            assert_eq!(reason, WorktreePreserveReason::Dirty);
            assert!(dirty);
            assert!(!unmerged);
            assert!(detail.contains("modified") && detail.contains("untracked"));
        }
        other => panic!("expected Preserve(Dirty), got {other:?}"),
    }

    // 3. Clean but unmerged worktree -> Preserve(Unmerged), branch preserved.
    let wt_unmerged =
        prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-unm001", "Unmerged wt").unwrap();
    fs::write(wt_unmerged.path.join("wip.txt"), "not merged yet\n").unwrap();
    run_git_ok(&wt_unmerged.path, &["add", "wip.txt"]);
    run_git_ok(&wt_unmerged.path, &["commit", "-m", "unmerged commit"]);
    let unm_ins = inspect_worktree_for_cleanup(&wt_unmerged.path, Some(&repo), "main").unwrap();
    match unm_ins {
        WorktreeInspection::Preserve {
            reason,
            dirty,
            unmerged,
            ..
        } => {
            assert_eq!(reason, WorktreePreserveReason::Unmerged);
            assert!(!dirty);
            assert!(unmerged);
        }
        other => panic!("expected Preserve(Unmerged), got {other:?}"),
    }
    assert!(matches!(
        delete_merged_branch(&repo, &wt_unmerged.branch, "main").unwrap(),
        BranchDeleteOutcome::Preserved { .. }
    ));

    // 4. Both dirty AND unmerged -> Preserve(Both).
    fs::write(wt_unmerged.path.join("extra.tmp"), "dirty too\n").unwrap();
    let both_ins = inspect_worktree_for_cleanup(&wt_unmerged.path, Some(&repo), "main").unwrap();
    assert!(matches!(
        both_ins,
        WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::Both,
            dirty: true,
            unmerged: true,
            ..
        }
    ));

    // 5. Switched branch inside worktree + stale local `main` behind `origin/main` +
    //    main repo checkout sitting on an unrelated branch: must still detect merged
    //    against `origin/main` and safely delete the merged branch!
    let bare_origin = tmp.join("origin.git");
    run_git_ok(&tmp, &["init", "--bare", bare_origin.to_str().unwrap()]);
    run_git_ok(
        &repo,
        &["remote", "add", "origin", bare_origin.to_str().unwrap()],
    );
    run_git_ok(&repo, &["push", "-u", "origin", "main"]);

    let wt_switched =
        prepare_task_worktree(&repo, &wt_root, "tj/", "main", "t-sw0001", "Switched").unwrap();
    run_git_ok(&wt_switched.path, &["checkout", "-b", "tj/switched-pr"]);
    fs::write(wt_switched.path.join("pr.txt"), "pr work\n").unwrap();
    run_git_ok(&wt_switched.path, &["add", "pr.txt"]);
    run_git_ok(&wt_switched.path, &["commit", "-m", "pr commit"]);

    // While unmerged, MUST preserve even though the initial dispatch branch is at main!
    let unm_switched =
        inspect_worktree_for_cleanup(&wt_switched.path, Some(&repo), "main").unwrap();
    assert!(matches!(
        unm_switched,
        WorktreeInspection::Preserve {
            reason: WorktreePreserveReason::Unmerged,
            ..
        }
    ));

    // Simulate PR merging into origin/main while local `main` stays stale AND
    // main repo checkout moves to another branch.
    run_git_ok(
        &wt_switched.path,
        &["push", "origin", "tj/switched-pr:main"],
    );
    run_git_ok(&repo, &["fetch", "origin"]);
    run_git_ok(&repo, &["checkout", "-b", "unrelated-operator-branch"]);

    let merged_switched =
        inspect_worktree_for_cleanup(&wt_switched.path, Some(&repo), "main").unwrap();
    match merged_switched {
        WorktreeInspection::CleanMerged {
            repo_root,
            toplevel,
            checked_out_branch,
            main_ref,
            ..
        } => {
            assert_eq!(checked_out_branch.as_deref(), Some("tj/switched-pr"));
            assert_eq!(main_ref, "refs/remotes/origin/main");
            assert!(remove_clean_merged_worktree(&repo_root, &toplevel).unwrap());
            assert!(matches!(
                delete_merged_branch(&repo_root, "tj/switched-pr", "main").unwrap(),
                BranchDeleteOutcome::Deleted { .. }
            ));
            assert!(matches!(
                delete_merged_branch(&repo_root, &wt_switched.branch, "main").unwrap(),
                BranchDeleteOutcome::Deleted { .. }
            ));
        }
        other => panic!("expected CleanMerged against origin/main, got {other:?}"),
    }

    // Protected branch `main` is never deleted.
    assert!(matches!(
        delete_merged_branch(&repo, "main", "main").unwrap(),
        BranchDeleteOutcome::Preserved { .. }
    ));

    let _ = fs::remove_dir_all(&tmp);
}

#[test]
fn transient_readiness_error_classification_covers_agent_not_ready_and_agent_pane_busy() {
    let busy = HerdrError::Rpc {
        method: "agent.start".to_string(),
        code: "agent_pane_busy".to_string(),
        message: "agent target pane w1:p1 is not an available shell".to_string(),
    };
    assert_eq!(
        transient_readiness_error_kind(&busy),
        Some(TRANSIENT_RPC_CODE_AGENT_PANE_BUSY)
    );
    assert!(is_transient_readiness_error(&busy));

    let not_ready = HerdrError::Rpc {
        method: "agent.prompt".to_string(),
        code: "agent_not_ready".to_string(),
        message: "pane still initializing".to_string(),
    };
    assert_eq!(
        transient_readiness_error_kind(&not_ready),
        Some(TRANSIENT_RPC_CODE_AGENT_NOT_READY)
    );
    assert!(is_transient_readiness_error(&not_ready));

    for perm_code in ["agent_blocked", "pane_not_found", "unknown_method"] {
        let err = HerdrError::Rpc {
            method: "agent.start".to_string(),
            code: perm_code.to_string(),
            message: "permanent error".to_string(),
        };
        assert_eq!(transient_readiness_error_kind(&err), None);
        assert!(!is_transient_readiness_error(&err));
    }

    let proto = HerdrError::Protocol("broken json".to_string());
    assert_eq!(transient_readiness_error_kind(&proto), None);
    assert!(!is_transient_readiness_error(&proto));
}

#[tokio::test]
async fn start_and_deliver_prompt_retries_transient_agent_pane_busy_at_start_and_prompt() {
    let start_calls = Arc::new(AtomicUsize::new(0));
    let prompt_calls = Arc::new(AtomicUsize::new(0));

    let sc = Arc::clone(&start_calls);
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "pane-busy-retry",
        Arc::new(move |method, _params| match method {
            "agent.start" => {
                let n = sc.fetch_add(1, Ordering::SeqCst);
                if n < 2 {
                    Err((
                        "agent_pane_busy",
                        "agent target pane w1:p1 is not an available shell",
                    ))
                } else {
                    Ok(json!({
                        "type": "agent_started",
                        "agent": {
                            "name": "t-busy01",
                            "agent": "agy",
                            "agent_status": "idle",
                            "pane_id": "w1:p1",
                            "tab_id": "w1:t1",
                            "workspace_id": "w1",
                            "interactive_ready": true
                        },
                        "argv": ["agy"]
                    }))
                }
            }
            "agent.get" => Ok(json!({
                "type": "agent_info",
                "agent": {
                    "name": "t-busy01",
                    "agent": "agy",
                    "agent_status": "idle",
                    "pane_id": "w1:p1",
                    "tab_id": "w1:t1",
                    "workspace_id": "w1",
                    "interactive_ready": true
                }
            })),
            "agent.prompt" => {
                let n = pc.fetch_add(1, Ordering::SeqCst);
                if n == 0 {
                    Err(("agent_pane_busy", "target pane busy"))
                } else {
                    Ok(json!({
                        "type": "agent_prompted",
                        "agent": {
                            "name": "t-busy01",
                            "agent": "agy",
                            "agent_status": "working",
                            "pane_id": "w1:p1",
                            "tab_id": "w1:t1",
                            "workspace_id": "w1",
                            "interactive_ready": true
                        }
                    }))
                }
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(25),
        timeout: Duration::from_secs(2),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);
    let req = StartAgentRequest {
        agent_name: "t-busy01".to_string(),
        kind: "agy".to_string(),
        pane_id: "w1:p1".to_string(),
        args: vec![],
        timeout_ms: 15_000,
    };

    let outcome = start_and_deliver_prompt(&backend, &req, "deliver prime", policy)
        .await
        .expect("transient agent_pane_busy on start and prompt must recover");

    assert_eq!(start_calls.load(Ordering::SeqCst), 3);
    assert_eq!(prompt_calls.load(Ordering::SeqCst), 2);
    assert_eq!(outcome.retries.count, 3);
    assert_eq!(
        outcome.retries.by_error_kind.get("agent_pane_busy"),
        Some(&3)
    );
}

#[tokio::test]
async fn start_and_deliver_prompt_agent_pane_busy_does_not_adopt_foreign_agent_and_stays_bounded() {
    let start_calls = Arc::new(AtomicUsize::new(0));
    let prompt_calls = Arc::new(AtomicUsize::new(0));
    let sc = Arc::clone(&start_calls);
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "pane-busy-foreign",
        Arc::new(move |method, params| match method {
            "agent.start" => {
                sc.fetch_add(1, Ordering::SeqCst);
                Err((
                    "agent_pane_busy",
                    "agent target pane w9:p1 is not an available shell",
                ))
            }
            "agent.get" => {
                let target = params["target"].as_str().unwrap_or("");
                if target == "w9:p1" {
                    // Simulate a foreign idle agent occupying the pane.
                    Ok(json!({
                        "type": "agent_info",
                        "agent": {
                            "name": "other-agent",
                            "agent": "claude",
                            "agent_status": "idle",
                            "pane_id": "w9:p1",
                            "tab_id": "w9:t1",
                            "workspace_id": "w9",
                            "interactive_ready": true
                        }
                    }))
                } else {
                    Err(("agent_not_found", "not found"))
                }
            }
            "agent.prompt" => {
                pc.fetch_add(1, Ordering::SeqCst);
                Ok(json!({}))
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(20),
        timeout: Duration::from_millis(80),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);
    let req = StartAgentRequest {
        agent_name: "t-busy02".to_string(),
        kind: "agy".to_string(),
        pane_id: "w9:p1".to_string(),
        args: vec![],
        timeout_ms: 15_000,
    };

    let started_at = Instant::now();
    let err = start_and_deliver_prompt(&backend, &req, "never deliver", policy)
        .await
        .expect_err("persistent agent_pane_busy must fail within retry bound");
    let elapsed = started_at.elapsed();

    assert_eq!(err.stage, LaunchFailureStage::AgentStart);
    assert!(err.error.is_rpc_code("agent_pane_busy"));
    assert!(err.attempts >= 2);
    assert!(err.retries.count >= 1);
    assert_eq!(
        err.retries.by_error_kind.get("agent_pane_busy"),
        Some(&err.retries.count)
    );
    assert_eq!(
        start_calls.load(Ordering::SeqCst) as u32,
        err.attempts,
        "every retry on agent_pane_busy must re-attempt agent.start"
    );
    assert_eq!(
        prompt_calls.load(Ordering::SeqCst),
        0,
        "must never prompt when agent.start only returned agent_pane_busy"
    );
    assert!(
        elapsed < Duration::from_secs(2),
        "retry bound must fail promptly, elapsed={elapsed:?}"
    );
}

#[tokio::test]
async fn socket_backend_start_and_prompt_retry_transient_agent_pane_busy() {
    let start_calls = Arc::new(AtomicUsize::new(0));
    let prompt_calls = Arc::new(AtomicUsize::new(0));
    let sc = Arc::clone(&start_calls);
    let pc = Arc::clone(&prompt_calls);

    let srv = FakeHerdrServer::start(
        "socket-busy-retry",
        Arc::new(move |method, _params| match method {
            "agent.start" => {
                let n = sc.fetch_add(1, Ordering::SeqCst);
                if n < 2 {
                    Err((
                        "agent_pane_busy",
                        "agent target pane w5:p1 is not an available shell",
                    ))
                } else {
                    Ok(json!({
                        "type": "agent_started",
                        "agent": {
                            "name": "t-busy03",
                            "agent": "claude",
                            "agent_status": "idle",
                            "pane_id": "w5:p1",
                            "tab_id": "w5:t1",
                            "workspace_id": "w5",
                            "interactive_ready": true
                        },
                        "argv": ["claude"]
                    }))
                }
            }
            "agent.get" => Ok(json!({
                "type": "agent_info",
                "agent": {
                    "name": "t-busy03",
                    "agent": "claude",
                    "agent_status": "idle",
                    "pane_id": "w5:p1",
                    "tab_id": "w5:t1",
                    "workspace_id": "w5",
                    "interactive_ready": true
                }
            })),
            "agent.prompt" => {
                let n = pc.fetch_add(1, Ordering::SeqCst);
                if n == 0 {
                    Err(("agent_pane_busy", "target pane busy"))
                } else {
                    Ok(json!({
                        "type": "agent_prompted",
                        "agent": {
                            "name": "t-busy03",
                            "agent": "claude",
                            "agent_status": "working",
                            "pane_id": "w5:p1",
                            "tab_id": "w5:t1",
                            "workspace_id": "w5",
                            "interactive_ready": true
                        }
                    }))
                }
            }
            _ => Ok(json!({})),
        }),
    )
    .await;

    let policy = ReadinessPolicy {
        initial_backoff: Duration::from_millis(10),
        max_backoff: Duration::from_millis(25),
        timeout: Duration::from_secs(2),
    };
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&srv.socket_path))
        .with_readiness_policy(policy);

    let started = backend
        .start_agent(&StartAgentRequest {
            agent_name: "t-busy03".to_string(),
            kind: "claude".to_string(),
            pane_id: "w5:p1".to_string(),
            args: vec![],
            timeout_ms: 15_000,
        })
        .await
        .expect("SocketHerdrBackend::start_agent should retry transient agent_pane_busy");
    assert_eq!(started.agent.pane_id, "w5:p1");

    backend
        .prompt_agent("t-busy03", "hello")
        .await
        .expect("SocketHerdrBackend::prompt_agent should retry transient agent_pane_busy");

    assert_eq!(start_calls.load(Ordering::SeqCst), 3);
    assert_eq!(prompt_calls.load(Ordering::SeqCst), 2);
}

#[tokio::test]
async fn socket_client_reports_pane_metadata_and_detects_scrollback() {
    let srv = FakeHerdrServer::start(
        "pane-metadata",
        Arc::new(|method, params| match method {
            "pane.report_metadata" => Ok(json!({})),
            "pane.get" if params["pane_id"] == "w1:p-scrolled" => Ok(json!({
                "type": "pane_info",
                "pane": {
                    "pane_id": "w1:p-scrolled",
                    "workspace_id": "w1",
                    "tab_id": "w1:t1",
                    "focused": false,
                    "agent_status": "idle",
                    "revision": 2,
                    "scroll": {
                        "offset_from_bottom": 12,
                        "max_offset_from_bottom": 40,
                        "viewport_rows": 50
                    }
                }
            })),
            "pane.get" => Ok(json!({
                "type": "pane_info",
                "pane": {
                    "pane_id": "w1:p1",
                    "workspace_id": "w1",
                    "tab_id": "w1:t1",
                    "focused": false,
                    "agent_status": "idle",
                    "revision": 1,
                    "scroll": {
                        "offset_from_bottom": 0,
                        "max_offset_from_bottom": 0,
                        "viewport_rows": 50
                    }
                }
            })),
            _ => Err(("unknown_method", "not implemented")),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path);
    let meta = build_pane_metadata(&PaneMetadataInput {
        task_id: "t-meta01",
        title: "Report task metadata",
        status: "in_progress",
        repo: None,
        mode: Some(DispatchMode::Work),
        is_held: false,
        review_round: None,
        display_agent: Some("t-meta01"),
    });
    client.pane_report_metadata("w1:p1", &meta).await.unwrap();

    assert!(client.pane_is_scrolled("w1:p-scrolled").await.unwrap());
    assert!(!client.pane_is_scrolled("w1:p1").await.unwrap());

    let rec = srv.recorded();
    let frame = rec
        .iter()
        .find(|r| r.method == "pane.report_metadata")
        .expect("pane.report_metadata RPC frame");
    assert_eq!(frame.params["pane_id"], "w1:p1");
    assert_eq!(frame.params["source"], HERDR_METADATA_SOURCE);
    assert_eq!(frame.params["title"], "t-meta01 · Report task metadata");
    assert_eq!(frame.params["display_agent"], "t-meta01");
    assert!(frame.params.get("ttl_ms").is_none());
    assert_eq!(frame.params["tokens"][TOKEN_QM_TASK], "t-meta01");
    assert_eq!(
        frame.params["tokens"][TOKEN_QM_TITLE],
        "Report task metadata"
    );
    assert_eq!(frame.params["tokens"][TOKEN_QM_REPO], Value::Null);
    assert_eq!(frame.params["tokens"][TOKEN_QM_STATUS], "in_progress");
    assert_eq!(frame.params["tokens"][TOKEN_QM_MODE], "work");
    assert_eq!(frame.params["tokens"][TOKEN_QM_STATE], "in progress");

    // Backend treats unknown_method on pane.report_metadata as a clean no-op.
    let minimal_srv = FakeHerdrServer::start(
        "pane-metadata-unknown",
        Arc::new(|_method, _params| Err(("unknown_method", "unsupported"))),
    )
    .await;
    let backend = SocketHerdrBackend::new(HerdrSocketClient::new(&minimal_srv.socket_path));
    backend
        .report_pane_metadata("w1:p1", &meta)
        .await
        .expect("unknown_method should degrade cleanly");
    assert!(!backend.is_pane_scrolled("w1:p1").await.unwrap());
}

#[tokio::test]
async fn socket_client_sets_and_clears_recent_agent_view() {
    let srv = FakeHerdrServer::start(
        "agent-view",
        Arc::new(|method, params| match method {
            "agent.view.set" => Ok(json!({
                "type": "agent_view",
                "active": true,
                "source": params["source"],
                "label": params["label"],
            })),
            "agent.view.clear" => Ok(json!({
                "type": "agent_view",
                "active": false,
            })),
            _ => Err(("unknown_method", "not implemented")),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path);
    let set_status = client
        .agent_view_set_recent(HERDR_METADATA_SOURCE, "Recent")
        .await
        .unwrap();
    assert!(set_status.active);
    assert_eq!(set_status.source.as_deref(), Some(HERDR_METADATA_SOURCE));
    assert_eq!(set_status.label.as_deref(), Some("Recent"));

    let clear_status = client
        .agent_view_clear(Some(HERDR_METADATA_SOURCE))
        .await
        .unwrap();
    assert!(!clear_status.active);

    let rec = srv.recorded();
    let set_frame = rec
        .iter()
        .find(|r| r.method == "agent.view.set")
        .expect("agent.view.set frame");
    assert_eq!(set_frame.params["source"], HERDR_METADATA_SOURCE);
    assert_eq!(set_frame.params["label"], "Recent");
    assert_eq!(
        set_frame.params["sort"],
        json!([{ "field": "state_change_seq", "order": "desc" }])
    );

    let clear_frame = rec
        .iter()
        .find(|r| r.method == "agent.view.clear")
        .expect("agent.view.clear frame");
    assert_eq!(clear_frame.params["source"], HERDR_METADATA_SOURCE);
}

#[tokio::test]
async fn socket_client_reuses_persistent_connections_and_pools_concurrent_rpcs() {
    let dir = scratch_dir("persistent-pool");
    let socket_path = dir.join("herdr.sock");
    let listener = UnixListener::bind(&socket_path).expect("bind persistent fake herdr");
    let accepts = Arc::new(AtomicUsize::new(0));
    let accepts_bg = Arc::clone(&accepts);

    let handle = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            accepts_bg.fetch_add(1, Ordering::SeqCst);
            tokio::spawn(async move {
                let (reader, mut writer) = stream.into_split();
                let mut buf_reader = BufReader::new(reader);
                loop {
                    let mut line = String::new();
                    match buf_reader.read_line(&mut line).await {
                        Ok(0) | Err(_) => break,
                        Ok(_) => {
                            let Ok(req) = serde_json::from_str::<Value>(&line) else {
                                break;
                            };
                            let id = req["id"].as_str().unwrap_or("");
                            let resp = json!({ "id": id, "result": { "type": "pong" } });
                            let mut out = serde_json::to_vec(&resp).unwrap();
                            out.push(b'\n');
                            if writer.write_all(&out).await.is_err()
                                || writer.flush().await.is_err()
                            {
                                break;
                            }
                        }
                    }
                }
            });
        }
    });

    let client = HerdrSocketClient::new(&socket_path).with_pool_size(4);

    // 1. Sequential RPCs reuse a single persistent Unix socket connection.
    for _ in 0..10 {
        client.ping().await.unwrap();
    }
    let seq_stats = client.pool_stats();
    assert_eq!(accepts.load(Ordering::SeqCst), 1);
    assert_eq!(seq_stats.connects, 1);
    assert_eq!(seq_stats.reuses, 9);
    assert_eq!(seq_stats.reconnects, 0);
    assert_eq!(seq_stats.idle_connections, 1);

    // 2. Concurrent RPCs scale up to pool size and get reused on subsequent waves.
    let mut futs = Vec::new();
    for _ in 0..8 {
        let c = client.clone();
        futs.push(tokio::spawn(async move { c.ping().await }));
    }
    for f in futs {
        f.await.unwrap().unwrap();
    }
    let after_wave1 = client.pool_stats();
    assert!(after_wave1.idle_connections <= 4);

    let connects_before_wave2 = after_wave1.connects;
    let reuses_before_wave2 = after_wave1.reuses;
    let mut futs2 = Vec::new();
    for _ in 0..4 {
        let c = client.clone();
        futs2.push(tokio::spawn(async move { c.ping().await }));
    }
    for f in futs2 {
        f.await.unwrap().unwrap();
    }
    let after_wave2 = client.pool_stats();
    assert!(
        after_wave2.reuses > reuses_before_wave2,
        "pooled connections must be reused across waves"
    );
    assert!(
        after_wave2.connects <= connects_before_wave2 + 4,
        "pool should bound new connections"
    );

    handle.abort();
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn socket_client_transparently_reconnects_on_single_request_server_eof() {
    // FakeHerdrServer closes after each single RPC (simulating server restart or
    // non-persistent server). The pooled client must transparently reconnect.
    let srv = FakeHerdrServer::start(
        "reconnect-eof",
        Arc::new(|method, _params| match method {
            "ping" => Ok(json!({ "type": "pong" })),
            _ => Err(("unknown_method", "unsupported")),
        }),
    )
    .await;

    let client = HerdrSocketClient::new(&srv.socket_path).with_pool_size(2);
    for _ in 0..5 {
        client.ping().await.unwrap();
    }
    let stats = client.pool_stats();
    assert_eq!(stats.connects, 5);
    assert_eq!(stats.reconnects, 4);
    assert_eq!(stats.reuses, 0);
}
