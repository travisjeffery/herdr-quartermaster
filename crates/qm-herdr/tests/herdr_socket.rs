use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use qm_herdr::{
    list_git_worktrees, prepare_task_worktree, HerdrBackend, HerdrError, HerdrSocketClient,
    OpenPaneRequest, SocketHerdrBackend, StartAgentRequest,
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
