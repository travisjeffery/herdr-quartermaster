//! End-to-end Sprint 4 integration tests for:
//! - Memory Graph API (`/v1/memory/search`, `/v1/memory/nodes`, `/v1/memory/nodes/:id/supersede`,
//!   `/v1/memory/proposals`, `/v1/memory/proposals/:id/{approve,dismiss}`) behind Tailscale auth + CSRF
//! - Progressive Skills API (`/v1/skills`, `/v1/skills/:name` with traced `skill.loaded` event)
//! - `TurnCoordinator` + `ContextAssembler` wired to Tier 0 pinned preferences, Tier 2 hybrid
//!   memory + progressive skill catalog, and `quartermaster-memory` proposal interception
//! - Causal Provenance Trace Explorer (`/v1/traces`, `/v1/traces/:correlation_id`, `?format=otel|jsonl`)
//! - Multi-Candidate delegation from chat (`dispatch <task_id> --candidates 3`) + `/v1/candidates/:run_id`
//!   + `/v1/candidates/:run_id/select` (operator-only, zero external send/merge)
//! - Offline Replay Evaluation (`run_offline_replay_eval` scoring assistant latency, token budget,
//!   fast-path hit rate, and approval friction)
//!
//! Uses a throwaway Postgres cluster discovered via `pg_config` helper; never
//! touches `/run/user/1000/qm-pg` and never sends real notifications or external calls.

use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex as StdMutex};
use std::time::SystemTime;

use async_trait::async_trait;
use axum::body::Body;
use axum::extract::ConnectInfo;
use axum::http::{header, Method, Request, StatusCode};
use qm_assistant::{
    AssistantRunner, ConnectorRegistry, DraftExecutor, RunnerError, RunnerEvent, RunnerSessionInfo,
    RunnerTurnOutcome, RunnerTurnRequest, TurnCoordinator,
};
use qm_core::{
    AssistantConfig, CreateTaskInput, DraftConnector, PolicyClass, RecordCandidateGateInput,
    RunnerKind, RunnerProcessFence, WatchOnTrigger, WatchProbeKind,
};
use qm_desk_server::{
    build_router, AppState, AuthConfig, PasskeyManager, TailscalePeer, TailscaleWhoisVerifier,
    WebAuthnConfig,
};
use qm_orchestrator::run_offline_replay_eval;
use qm_store::{
    clean_posix_path, ConnectConfig, CreateDraftInput, CreateWatchInput, Store, WriteStore,
    DEFAULT_PG_SOCKET,
};
use serde_json::{json, Value};
use tokio::sync::mpsc;
use tower::ServiceExt;

static CLUSTER_SEQ: AtomicU64 = AtomicU64::new(1);

struct PgBinaries {
    initdb: PathBuf,
    pg_ctl: PathBuf,
    createdb: PathBuf,
}

fn is_executable_file(path: &Path) -> bool {
    let Ok(meta) = std::fs::metadata(path) else {
        return false;
    };
    if !meta.is_file() {
        return false;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        meta.permissions().mode() & 0o111 != 0
    }
    #[cfg(not(unix))]
    {
        true
    }
}

fn absolutize(path: PathBuf) -> PathBuf {
    if path.is_absolute() {
        path
    } else if let Ok(cwd) = std::env::current_dir() {
        cwd.join(path)
    } else {
        path
    }
}

fn path_dirs() -> Vec<PathBuf> {
    std::env::var_os("PATH")
        .map(|v| std::env::split_paths(&v).collect())
        .unwrap_or_default()
}

fn find_in_dirs(name: &str, dirs: &[PathBuf]) -> Option<PathBuf> {
    dirs.iter().find_map(|dir| {
        let cand = absolutize(dir.join(name));
        is_executable_file(&cand).then_some(cand)
    })
}

fn binaries_in_dir(dir: &Path) -> Option<PgBinaries> {
    let initdb = absolutize(dir.join("initdb"));
    let pg_ctl = absolutize(dir.join("pg_ctl"));
    let createdb = absolutize(dir.join("createdb"));
    if is_executable_file(&initdb) && is_executable_file(&pg_ctl) && is_executable_file(&createdb) {
        Some(PgBinaries {
            initdb,
            pg_ctl,
            createdb,
        })
    } else {
        None
    }
}

fn versioned_bin_dirs(parent: &Path, prefix: &str) -> Vec<PathBuf> {
    let Ok(entries) = std::fs::read_dir(parent) else {
        return Vec::new();
    };
    let mut found: Vec<(Vec<u64>, PathBuf)> = entries
        .flatten()
        .filter_map(|entry| {
            let name = entry.file_name();
            let name = name.to_str()?;
            let ver_str = name.strip_prefix(prefix)?;
            if ver_str.is_empty() {
                return None;
            }
            let ver: Option<Vec<u64>> = ver_str.split('.').map(|p| p.parse::<u64>().ok()).collect();
            let ver = ver?;
            let bin_dir = entry.path().join("bin");
            bin_dir.is_dir().then_some((ver, bin_dir))
        })
        .collect();
    found.sort_by(|a, b| b.0.cmp(&a.0));
    found.into_iter().map(|(_, dir)| dir).collect()
}

fn common_pg_bin_dirs() -> Vec<PathBuf> {
    let mut dirs = Vec::new();
    dirs.extend(versioned_bin_dirs(Path::new("/usr/lib/postgresql"), ""));
    dirs.extend(versioned_bin_dirs(Path::new("/usr"), "pgsql-"));
    dirs.push(PathBuf::from("/usr/local/pgsql/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/opt/homebrew/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/opt/homebrew/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/opt/homebrew/bin"));
    dirs.extend(versioned_bin_dirs(
        Path::new("/usr/local/opt"),
        "postgresql@",
    ));
    dirs.push(PathBuf::from("/usr/local/opt/postgresql/bin"));
    dirs.push(PathBuf::from("/usr/local/bin"));
    dirs
}

fn pg_config_bindirs(path_entries: &[PathBuf], common_dirs: &[PathBuf]) -> Vec<PathBuf> {
    let mut pg_configs = Vec::new();
    if let Some(p) = find_in_dirs("pg_config", path_entries) {
        pg_configs.push(p);
    }
    for dir in common_dirs {
        let cand = absolutize(dir.join("pg_config"));
        if is_executable_file(&cand) && !pg_configs.contains(&cand) {
            pg_configs.push(cand);
        }
    }
    let mut bindirs = Vec::new();
    for pg_config in pg_configs {
        let Ok(out) = Command::new(&pg_config).arg("--bindir").output() else {
            continue;
        };
        if !out.status.success() {
            continue;
        }
        let dir = String::from_utf8_lossy(&out.stdout).trim().to_string();
        if dir.is_empty() {
            continue;
        }
        let dir = absolutize(PathBuf::from(dir));
        if dir.is_dir() && !bindirs.contains(&dir) {
            bindirs.push(dir);
        }
    }
    bindirs
}

fn find_pg_binaries() -> Option<PgBinaries> {
    let path_entries = path_dirs();
    if let Some(initdb) = find_in_dirs("initdb", &path_entries) {
        if let Some(parent) = initdb.parent() {
            if let Some(bins) = binaries_in_dir(parent) {
                return Some(bins);
            }
        }
        if let (Some(pg_ctl), Some(createdb)) = (
            find_in_dirs("pg_ctl", &path_entries),
            find_in_dirs("createdb", &path_entries),
        ) {
            return Some(PgBinaries {
                initdb,
                pg_ctl,
                createdb,
            });
        }
    }

    let common_dirs = common_pg_bin_dirs();
    let config_dirs = pg_config_bindirs(&path_entries, &common_dirs);
    for dir in &config_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    for dir in &common_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }
    let all_dirs: Vec<PathBuf> = path_entries
        .into_iter()
        .chain(config_dirs)
        .chain(common_dirs)
        .collect();
    Some(PgBinaries {
        initdb: find_in_dirs("initdb", &all_dirs)?,
        pg_ctl: find_in_dirs("pg_ctl", &all_dirs)?,
        createdb: find_in_dirs("createdb", &all_dirs)?,
    })
}

struct EphemeralPg {
    root_dir: PathBuf,
    pgdata: PathBuf,
    socket_dir: PathBuf,
    pg_ctl: PathBuf,
    user: String,
    dbname: String,
}

impl EphemeralPg {
    fn start(tag: &str, test_name: &str) -> Option<Self> {
        let Some(bins) = find_pg_binaries() else {
            if std::env::var_os("CI").is_some() {
                panic!("{test_name}: PostgreSQL binaries (initdb/pg_ctl/createdb) not found on CI");
            }
            eprintln!("skipping {test_name}: PostgreSQL binaries not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-s4-api-{tag}-{pid}-{seq}"));
        let pgdata = root_dir.join("data");
        let socket_dir = root_dir.join("sock");
        let log_file = root_dir.join("pg.log");

        assert_ne!(
            clean_posix_path(&socket_dir.to_string_lossy()),
            clean_posix_path(DEFAULT_PG_SOCKET),
            "tests must never touch live /run/user/1000/qm-pg"
        );
        let _ = std::fs::remove_dir_all(&root_dir);
        std::fs::create_dir_all(&socket_dir).unwrap();

        let user = std::env::var("USER")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "tj".into());
        let dbname = format!("qm_s4_api_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "-A",
                "trust",
                "--encoding=UTF8",
            ])
            .output()
            .expect("initdb");
        assert!(init.status.success());

        let opts = format!("-k {} -h ''", socket_dir.display());
        let start = Command::new(&bins.pg_ctl)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-l",
                log_file.to_str().unwrap(),
                "-o",
                &opts,
                "-w",
                "start",
            ])
            .output()
            .expect("pg_ctl start");
        assert!(start.status.success());

        let create = Command::new(&bins.createdb)
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("createdb");
        assert!(create.status.success());

        Some(Self {
            root_dir,
            pgdata,
            socket_dir,
            pg_ctl: bins.pg_ctl,
            user,
            dbname,
        })
    }

    fn connect_config(&self) -> ConnectConfig {
        ConnectConfig {
            host: self.socket_dir.to_string_lossy().into_owned(),
            dbname: self.dbname.clone(),
            user: self.user.clone(),
            max_pool_size: 4,
        }
    }
}

impl Drop for EphemeralPg {
    fn drop(&mut self) {
        let _ = Command::new(&self.pg_ctl)
            .args([
                "-D",
                self.pgdata.to_str().unwrap(),
                "-m",
                "immediate",
                "-w",
                "stop",
            ])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

// ---------------------------------------------------------------------------
// Test Fakes (Tailscale whois + Capturing Mock AssistantRunner)
// ---------------------------------------------------------------------------

struct FakeWhois;

#[async_trait]
impl TailscaleWhoisVerifier for FakeWhois {
    async fn whois(&self, peer_ip: IpAddr) -> Result<TailscalePeer, String> {
        if peer_ip == IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17)) {
            Ok(TailscalePeer {
                device_name: "desktop".into(),
                dns_name: "desktop.shire-mizar.ts.net".into(),
                login_name: "tj@example.com".into(),
                tailscale_ip: peer_ip.to_string(),
            })
        } else {
            Err("unknown tailscale peer".into())
        }
    }
}

struct CapturingMockRunner {
    captured_prompts: Arc<StdMutex<Vec<(String, String)>>>,
    reply_text: Arc<StdMutex<String>>,
}

impl CapturingMockRunner {
    fn new(reply: impl Into<String>) -> Self {
        Self {
            captured_prompts: Arc::new(StdMutex::new(Vec::new())),
            reply_text: Arc::new(StdMutex::new(reply.into())),
        }
    }
}

#[async_trait]
impl AssistantRunner for CapturingMockRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Agy
    }

    fn supports_steering(&self) -> bool {
        false
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        RunnerSessionInfo {
            runner_kind: RunnerKind::Agy,
            model: "gemini-4-neon-high".into(),
            supports_steering: false,
            alive: true,
            session_id: Some("mock-sess-1".into()),
            fence: None,
        }
    }

    async fn run_turn(
        &self,
        req: RunnerTurnRequest,
        events_tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        self.captured_prompts
            .lock()
            .unwrap()
            .push((req.system_prompt, req.user_prompt));
        let text = self.reply_text.lock().unwrap().clone();
        let _ = events_tx.send(RunnerEvent::TextDelta(text.clone()));
        Ok(RunnerTurnOutcome {
            assistant_text: text,
            tools: Vec::new(),
            input_tokens: 450,
            output_tokens: 120,
            session_id: Some("mock-sess-1".into()),
        })
    }

    async fn steer(&self, _text: &str) -> Result<bool, RunnerError> {
        Ok(false)
    }

    async fn clear_queue(&self) -> Result<Vec<String>, RunnerError> {
        Ok(Vec::new())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        Ok(None)
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        Ok(())
    }

    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError> {
        Ok(Arc::new(Self {
            captured_prompts: Arc::clone(&self.captured_prompts),
            reply_text: Arc::clone(&self.reply_text),
        }))
    }
}

fn authed_req(method: Method, uri: &str, body: Option<Value>, with_csrf: bool) -> Request<Body> {
    let mut builder = Request::builder()
        .method(method)
        .uri(uri)
        .header(header::HOST, "desktop.shire-mizar.ts.net:8642");
    if with_csrf {
        builder = builder.header("x-desk-csrf", "1");
    }
    if body.is_some() {
        builder = builder.header(header::CONTENT_TYPE, "application/json");
    }
    let payload = body
        .map(|v| Body::from(v.to_string()))
        .unwrap_or_else(Body::empty);
    let mut req = builder.body(payload).unwrap();
    req.extensions_mut().insert(ConnectInfo(SocketAddr::new(
        IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17)),
        55555,
    )));
    req
}

async fn read_json(res: axum::response::Response) -> (StatusCode, Value) {
    let status = res.status();
    let bytes = axum::body::to_bytes(res.into_body(), 1024 * 1024)
        .await
        .unwrap();
    let val = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
    (status, val)
}

#[tokio::test]
async fn sprint4_end_to_end_memory_skills_traces_candidates_and_eval() {
    let Some(pg) = EphemeralPg::start("e2e", "sprint4_end_to_end") else {
        return;
    };
    let cfg = pg.connect_config();
    let unchecked = WriteStore::connect_unchecked(cfg.clone()).await.unwrap();
    unchecked.migrate().await.unwrap();

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    // Prepare a temporary read-only skills directory with 2 sample skills.
    let skills_dir = pg.root_dir.join("skills");
    std::fs::create_dir_all(skills_dir.join("pr-review")).unwrap();
    std::fs::create_dir_all(skills_dir.join("daily-infra-report")).unwrap();
    std::fs::write(
        skills_dir.join("pr-review").join("SKILL.md"),
        "---\nname: pr-review\ndescription: Review a live GitHub PR at exact head.\ntriggers: [review PR]\n---\n# Full Skill Playbook Body\nInspect diff carefully.\n",
    )
    .unwrap();
    std::fs::write(
        skills_dir.join("daily-infra-report").join("SKILL.md"),
        "---\nname: daily-infra-report\ndescription: Summarize daily infrastructure work.\n---\n# Daily Report\nCollect PRs.\n",
    )
    .unwrap();

    // Configure mock runner emitting a `quartermaster-memory` proposal block.
    let runner = Arc::new(CapturingMockRunner::new(
        "Got it, proposing a memory update for your review.\n\
```quartermaster-memory\n\
{\n\
  \"kind\": \"preference\",\n\
  \"canonical_key\": \"pref:editor\",\n\
  \"summary\": \"Prefer Helix over Vim for Rust\",\n\
  \"body\": \"Operator mentioned switching to Helix.\"\n\
}\n\
```",
    ));
    let captured_prompts = Arc::clone(&runner.captured_prompts);

    let asst_cfg = AssistantConfig {
        skills_dir: Some(skills_dir.display().to_string()),
        ..Default::default()
    };
    let coordinator = TurnCoordinator::start(writer.clone(), runner, asst_cfg)
        .await
        .unwrap();

    let draft_executor = Arc::new(DraftExecutor::new(
        writer.clone(),
        Arc::new(ConnectorRegistry::new()),
    ));
    let passkeys = PasskeyManager::new(writer.clone(), WebAuthnConfig::default()).unwrap();
    let auth = Arc::new(AuthConfig::tailscale(
        Arc::new(FakeWhois),
        vec!["desktop".into()],
    ));

    let app = build_router(AppState {
        coordinator: Arc::clone(&coordinator),
        draft_executor,
        passkeys,
        watch_engine: None,
        watch_control: None,
        notifier: None,
        host_resolver: None,
        reader: reader.clone(),
        writer: writer.clone(),
        auth,
        herdr_socket_path: None,
    });

    // -----------------------------------------------------------------------
    // 1. Auth & CSRF enforcement on Sprint 4 routes
    // -----------------------------------------------------------------------
    let mut unauth_req = Request::builder()
        .method(Method::GET)
        .uri("/v1/memory/search?q=test")
        .body(Body::empty())
        .unwrap();
    unauth_req
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::new(
            IpAddr::V4(Ipv4Addr::new(100, 99, 99, 99)),
            44444,
        )));
    let res = app.clone().oneshot(unauth_req).await.unwrap();
    assert_eq!(res.status(), StatusCode::FORBIDDEN);

    let mut csrf_bad = authed_req(
        Method::POST,
        "/v1/memory/nodes",
        Some(json!({"kind":"fact","summary":"blocked cross-origin"})),
        false,
    );
    csrf_bad
        .headers_mut()
        .insert(header::ORIGIN, "https://evil.example".parse().unwrap());
    let no_csrf = app.clone().oneshot(csrf_bad).await.unwrap();
    assert_eq!(no_csrf.status(), StatusCode::FORBIDDEN);

    // -----------------------------------------------------------------------
    // 2. Memory Graph API: create, pin, supersede, untrusted proposal gating
    // -----------------------------------------------------------------------
    let (st, old_node) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                "/v1/memory/nodes",
                Some(json!({
                    "kind": "preference",
                    "canonical_key": "pref:editor",
                    "summary": "OLD_EDITOR_PREF_EMACS",
                    "pinned": true
                })),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::CREATED);
    let old_id = old_node["node_id"].as_str().unwrap().to_string();

    // Supersede it atomically via POST /v1/memory/nodes/:id/supersede.
    let (st, sup_res) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                &format!("/v1/memory/nodes/{old_id}/supersede"),
                Some(json!({
                    "summary": "ACTIVE_EDITOR_PREF_NEOVIM",
                    "body": "Use Neovim for Rust editing."
                })),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(sup_res["superseded_node"]["status"], "superseded");
    assert_eq!(sup_res["new_node"]["status"], "active");
    let active_editor_id = sup_res["new_node"]["node_id"].as_str().unwrap().to_string();

    // Untrusted external write MUST create a pending proposal (202), never active memory!
    let (st, ext_prop) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                "/v1/memory/nodes",
                Some(json!({
                    "kind": "fact",
                    "summary": "External untrusted Slack mention",
                    "source_untrusted": true
                })),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::ACCEPTED);
    assert_eq!(ext_prop["state"], "pending");
    let ext_prop_id = ext_prop["proposal_id"].as_str().unwrap().to_string();

    // Dismiss the untrusted proposal.
    let (st, dismissed) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                &format!("/v1/memory/proposals/{ext_prop_id}/dismiss"),
                Some(json!({"reason": "noise"})),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(dismissed["state"], "dismissed");

    // -----------------------------------------------------------------------
    // 3. Chat turn verifies Tier 0/2 ContextAssembler + `quartermaster-memory` proposal
    // -----------------------------------------------------------------------
    let (st, admitted) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                "/desk/messages",
                Some(json!({
                    "input_id": "inp-s4-corr-01",
                    "client_id": "test",
                    "text": "Review my editor preferences and pr-review skill",
                    "mode": "normal"
                })),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::ACCEPTED);
    assert_eq!(admitted["input"]["input_id"], "inp-s4-corr-01");

    // Wait for background main-lane turn to finish and create pending memory proposal.
    let mut pending_props = Vec::new();
    for _ in 0..50 {
        let (_, props_val) = read_json(
            app.clone()
                .oneshot(authed_req(
                    Method::GET,
                    "/v1/memory/proposals?state=pending",
                    None,
                    false,
                ))
                .await
                .unwrap(),
        )
        .await;
        if let Some(arr) = props_val.as_array() {
            if !arr.is_empty() {
                pending_props = arr.clone();
                break;
            }
        }
        tokio::time::sleep(std::time::Duration::from_millis(40)).await;
    }
    assert_eq!(pending_props.len(), 1);
    let prop_id = pending_props[0]["proposal_id"]
        .as_str()
        .unwrap()
        .to_string();
    let source_turn_id = pending_props[0]["source_turn_id"]
        .as_str()
        .unwrap()
        .to_string();

    // Verify exact prompts received by runner:
    // - Tier 0 contains active pinned preference (`ACTIVE_EDITOR_PREF_NEOVIM`), NEVER superseded (`OLD_EDITOR_PREF_EMACS`)!
    // - Tier 2 contains `[quartermaster.skills-catalog]` frontmatter (NOT `# Full Skill Playbook Body`) and `[quartermaster.memory-graph]`!
    {
        let prompts = captured_prompts.lock().unwrap();
        assert_eq!(prompts.len(), 1);
        let (sys, usr) = &prompts[0];
        assert!(sys.contains("ACTIVE_EDITOR_PREF_NEOVIM"));
        assert!(!sys.contains("OLD_EDITOR_PREF_EMACS"));
        assert!(!usr.contains("OLD_EDITOR_PREF_EMACS"));
        assert!(usr.contains("[quartermaster.skills-catalog]"));
        assert!(usr.contains("pr-review"));
        assert!(!usr.contains("# Full Skill Playbook Body"));
    }

    // Operator approves the assistant-proposed replacement -> atomically supersedes `active_editor_id`!
    let (st, app_res) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                &format!("/v1/memory/proposals/{prop_id}/approve"),
                Some(json!({"pin": true})),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(app_res["proposal"]["state"], "approved");
    assert_eq!(app_res["superseded_node"]["node_id"], active_editor_id);
    assert_eq!(app_res["superseded_node"]["status"], "superseded");
    assert_eq!(app_res["node"]["summary"], "Prefer Helix over Vim for Rust");

    // -----------------------------------------------------------------------
    // 4. Progressive Skills API (frontmatter catalog + traced on-demand body)
    // -----------------------------------------------------------------------
    let (st, skills_cat) = read_json(
        app.clone()
            .oneshot(authed_req(Method::GET, "/v1/skills", None, false))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(skills_cat["count"], 2);

    let (st, skill_doc) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::GET,
                &format!("/v1/skills/pr-review?source_turn_id={source_turn_id}&root_correlation_id=inp-s4-corr-01"),
                None,
                false,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert!(skill_doc["skill"]["body"]
        .as_str()
        .unwrap()
        .contains("# Full Skill Playbook Body"));
    assert!(skill_doc["trace_event_id"]
        .as_str()
        .unwrap()
        .starts_with("evt-"));

    // -----------------------------------------------------------------------
    // 5. Causal Provenance Trace Explorer (`/v1/traces/:correlation_id`)
    // -----------------------------------------------------------------------
    let task = writer
        .create_task(&CreateTaskInput {
            title: "Sprint 4 candidate task".into(),
            actor: "operator".into(),
            ..Default::default()
        })
        .await
        .unwrap();

    // Link a draft action and a watch to `source_turn_id` + `task.id` under `inp-s4-corr-01`.
    let _draft = writer
        .create_draft(&CreateDraftInput {
            connector: DraftConnector::Slack,
            action_kind: "post_message".into(),
            risk_class: PolicyClass::Class5,
            target_summary: "#infra".into(),
            payload_json: json!({"channel": "#infra", "text": "hello"}),
            rationale: "status update".into(),
            source_turn_id: Some(source_turn_id.clone()),
            task_id: Some(task.id.clone()),
            actor: "assistant_coordinator".into(),
            expires_at: None,
            now: None,
        })
        .await
        .unwrap();

    let _watch = writer
        .arm_watch(&CreateWatchInput {
            label: "Check PR".into(),
            probe_kind: WatchProbeKind::TaskState,
            probe_spec_json: json!({"task_id": task.id, "target_status": "closed"}),
            on_trigger: WatchOnTrigger::NotifyOnly,
            interval_secs: 60,
            max_triggers: Some(1),
            wake_window: None,
            initial_cursor: None,
            task_id: Some(task.id.clone()),
            source_turn_id: Some(source_turn_id.clone()),
            root_correlation_id: "inp-s4-corr-01".into(),
            causal_depth: Some(1),
            next_check_at: None,
            expires_at: None,
            actor: "operator".into(),
            now: None,
        })
        .await
        .unwrap();

    let (st, trace_val) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::GET,
                "/v1/traces/inp-s4-corr-01",
                None,
                false,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(trace_val["root_correlation_id"], "inp-s4-corr-01");
    assert!(trace_val["turn_count"].as_u64().unwrap() >= 1);
    assert!(trace_val["draft_count"].as_u64().unwrap() >= 1);
    assert!(trace_val["watch_count"].as_u64().unwrap() >= 1);
    assert!(trace_val["task_count"].as_u64().unwrap() >= 1);
    let kinds: Vec<&str> = trace_val["spans"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|s| s["kind"].as_str())
        .collect();
    assert!(kinds.contains(&"desk_input"));
    assert!(kinds.contains(&"desk_turn"));
    assert!(kinds.contains(&"draft_action"));
    assert!(kinds.contains(&"watch"));
    assert!(kinds.contains(&"task"));
    assert!(kinds.contains(&"event")); // skill.loaded + memory proposal events!

    // OTel format check.
    let (st, otel_val) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::GET,
                "/v1/traces/inp-s4-corr-01?format=otel",
                None,
                false,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert!(otel_val["resourceSpans"].is_array());

    // -----------------------------------------------------------------------
    // 6. Multi-Candidate Workflows from chat (`dispatch <task> --candidates 3`) + winner select
    // -----------------------------------------------------------------------
    let (st, cand_msg) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                "/desk/messages",
                Some(json!({
                    "input_id": "inp-s4-cand-01",
                    "client_id": "test",
                    "text": format!("dispatch {} --candidates 3 --agent claude,codex", task.id),
                    "mode": "normal"
                })),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::ACCEPTED);
    assert_eq!(cand_msg["fast_path"], true);

    // Wait briefly for fast-path task to persist the candidate run.
    let mut run_id = String::new();
    for _ in 0..50 {
        let (_, runs_val) = read_json(
            app.clone()
                .oneshot(authed_req(
                    Method::GET,
                    &format!("/v1/candidates?task_id={}", task.id),
                    None,
                    false,
                ))
                .await
                .unwrap(),
        )
        .await;
        if let Some(arr) = runs_val.as_array() {
            if let Some(first) = arr.first() {
                run_id = first["run_id"].as_str().unwrap().to_string();
                break;
            }
        }
        tokio::time::sleep(std::time::Duration::from_millis(30)).await;
    }
    assert!(run_id.starts_with("cnd-"));

    let (st, run_detail) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::GET,
                &format!("/v1/candidates/{run_id}"),
                None,
                false,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    let cands = run_detail["run"]["candidates"].as_array().unwrap();
    assert_eq!(cands.len(), 3);
    let c1_id = cands[0]["candidate_id"].as_str().unwrap().to_string();
    let c2_id = cands[1]["candidate_id"].as_str().unwrap().to_string();

    // Record gate pass on c1 and gate fail on c2.
    writer
        .record_candidate_gate(&RecordCandidateGateInput {
            candidate_id: c1_id.clone(),
            head_sha: "a".repeat(40),
            passed: true,
            summary: "all gates passed".into(),
            artifact_ids: Vec::new(),
            actor: "gate-runner".into(),
            now: None,
        })
        .await
        .unwrap();
    writer
        .record_candidate_gate(&RecordCandidateGateInput {
            candidate_id: c2_id.clone(),
            head_sha: "b".repeat(40),
            passed: false,
            summary: "clippy failed".into(),
            artifact_ids: Vec::new(),
            actor: "gate-runner".into(),
            now: None,
        })
        .await
        .unwrap();

    // Selecting failed candidate c2 without allow_unvalidated is rejected (409).
    let (st, _) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                &format!("/v1/candidates/{run_id}/select"),
                Some(json!({"candidate_id": c2_id, "reason": "bad pick"})),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::CONFLICT);

    // Selecting passing candidate c1 succeeds as operator (never merges or sends externally).
    let (st, selected) = read_json(
        app.clone()
            .oneshot(authed_req(
                Method::POST,
                &format!("/v1/candidates/{run_id}/select"),
                Some(json!({"candidate_id": c1_id, "reason": "cleanest diff"})),
                true,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(selected["state"], "selected");
    assert_eq!(selected["winner_candidate_id"], c1_id);

    // -----------------------------------------------------------------------
    // 7. Offline Replay Eval (`run_offline_replay_eval`)
    // -----------------------------------------------------------------------
    let eval_report =
        run_offline_replay_eval(&reader, &pg.root_dir, None, None, 100, SystemTime::now())
            .await
            .unwrap();
    let am = eval_report
        .assistant_metrics
        .expect("assistant replay metrics populated");
    assert!(am.turns_total >= 2);
    assert!(am.fast_path_turns >= 1);
    assert!(am.fast_path_hit_rate > 0.0);
    assert_eq!(am.total_input_tokens, 450);
    assert_eq!(am.total_output_tokens, 120);
    assert_eq!(am.drafts_total, 1);
    assert_eq!(am.memory_proposals_total, 2);
    assert_eq!(am.memory_proposals_approved, 1);
}
