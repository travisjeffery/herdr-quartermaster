//! End-to-end Axum HTTP/SSE/auth/idempotency + mock-runner crash recovery
//! integration tests on an isolated throwaway Postgres cluster.

use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex as StdMutex};
use std::time::Duration;

use async_trait::async_trait;
use axum::body::Body;
use axum::extract::ConnectInfo;
use axum::http::{header, Method, Request, StatusCode};
use futures_util::StreamExt;
use qm_assistant::{
    AssistantRunner, ConnectorRegistry, DraftExecutor, RunnerError, RunnerEvent, RunnerSessionInfo,
    RunnerTurnOutcome, RunnerTurnRequest, TurnCoordinator,
};
use qm_core::{AssistantConfig, InputState, RunnerKind, RunnerProcessFence};
use qm_desk_server::{
    build_router, AppState, AuthConfig, PasskeyManager, TailscalePeer, TailscaleWhoisVerifier,
    WebAuthnConfig,
};
use qm_store::{clean_posix_path, ConnectConfig, Store, WriteStore, DEFAULT_PG_SOCKET};
use serde_json::{json, Value};
use tokio::sync::{mpsc, Notify};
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

    // 1. Bare names on PATH (prefer siblings of initdb when present).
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

    // 2. `pg_config --bindir` (pg_config on PATH or under common install paths).
    let common_dirs = common_pg_bin_dirs();
    let config_dirs = pg_config_bindirs(&path_entries, &common_dirs);
    for dir in &config_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }

    // 3. Common install paths (highest version first).
    for dir in &common_dirs {
        if let Some(bins) = binaries_in_dir(dir) {
            return Some(bins);
        }
    }

    // 4. Fallback if binaries are split across candidate directories.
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
            eprintln!("skipping {test_name}: PostgreSQL initdb/pg_ctl/createdb not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-desk-test-{tag}-{pid}-{seq}"));
        let pgdata = root_dir.join("data");
        let socket_dir = root_dir.join("sock");
        let log_file = root_dir.join("pg.log");

        assert_ne!(
            clean_posix_path(&socket_dir.to_string_lossy()),
            clean_posix_path(DEFAULT_PG_SOCKET)
        );
        let _ = std::fs::remove_dir_all(&root_dir);
        std::fs::create_dir_all(&socket_dir).unwrap();

        let user = std::env::var("USER")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| "tj".into());
        let dbname = format!("qm_desk_test_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "--auth=trust",
                "--no-locale",
                "--encoding=UTF8",
            ])
            .output()
            .unwrap_or_else(|e| panic!("spawn initdb ({}): {e}", bins.initdb.display()));
        assert!(
            init.status.success(),
            "initdb failed: {}",
            String::from_utf8_lossy(&init.stderr)
        );

        let opts = format!(
            "-k {} -h '' -F -c listen_addresses='' -c fsync=off -c synchronous_commit=off",
            socket_dir.display()
        );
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
            .unwrap_or_else(|e| panic!("spawn pg_ctl ({}): {e}", bins.pg_ctl.display()));
        assert!(
            start.status.success(),
            "pg_ctl start failed: {}\nlog: {}",
            String::from_utf8_lossy(&start.stderr),
            std::fs::read_to_string(&log_file).unwrap_or_default()
        );

        let cluster = Self {
            root_dir,
            pgdata,
            socket_dir,
            pg_ctl: bins.pg_ctl,
            user,
            dbname,
        };

        let createdb = Command::new(&bins.createdb)
            .args([
                "-h",
                cluster.socket_dir.to_str().unwrap(),
                "-U",
                &cluster.user,
                &cluster.dbname,
            ])
            .output()
            .unwrap_or_else(|e| panic!("spawn createdb ({}): {e}", bins.createdb.display()));
        assert!(
            createdb.status.success(),
            "createdb failed: {}",
            String::from_utf8_lossy(&createdb.stderr)
        );

        Some(cluster)
    }

    fn connect_config(&self) -> ConnectConfig {
        ConnectConfig {
            host: self.socket_dir.to_string_lossy().to_string(),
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
                "stop",
            ])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

/// Fake Tailscale `whois` verifier for middleware tests.
struct MockWhois {
    allowed_ip: IpAddr,
    device_name: String,
}

#[async_trait]
impl TailscaleWhoisVerifier for MockWhois {
    async fn whois(&self, ip: IpAddr) -> Result<TailscalePeer, String> {
        if ip == self.allowed_ip {
            Ok(TailscalePeer {
                device_name: self.device_name.clone(),
                dns_name: format!("{}.shire-mizar.ts.net", self.device_name),
                login_name: "travis@example.com".to_string(),
                tailscale_ip: ip.to_string(),
            })
        } else {
            Err(format!("unknown tailnet peer {ip}"))
        }
    }
}

/// Controllable mock runner recording every delivery count and supporting mid-turn crash injection.
struct MockRunner {
    deliveries: AtomicUsize,
    delivered_log: Arc<StdMutex<Vec<(String, String)>>>,
    crash_next: AtomicBool,
    hold_turn: AtomicBool,
    turn_started: Notify,
    release_turn: Notify,
}

impl MockRunner {
    fn new() -> Self {
        Self {
            deliveries: AtomicUsize::new(0),
            delivered_log: Arc::new(StdMutex::new(Vec::new())),
            crash_next: AtomicBool::new(false),
            hold_turn: AtomicBool::new(false),
            turn_started: Notify::new(),
            release_turn: Notify::new(),
        }
    }

    fn deliveries(&self) -> usize {
        self.deliveries.load(Ordering::SeqCst)
    }

    fn delivered_log(&self) -> Vec<(String, String)> {
        self.delivered_log.lock().unwrap().clone()
    }
}

#[async_trait]
impl AssistantRunner for MockRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Agy
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        RunnerSessionInfo {
            runner_kind: RunnerKind::Agy,
            model: "mock-neon".to_string(),
            session_id: Some("mock-sess-1".to_string()),
            fence: Some(RunnerProcessFence {
                pid: 9999,
                start_time_ticks: 12345,
            }),
            supports_steering: false,
            alive: true,
        }
    }

    async fn run_turn(
        &self,
        req: RunnerTurnRequest,
        event_tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        self.deliveries.fetch_add(1, Ordering::SeqCst);
        self.delivered_log
            .lock()
            .unwrap()
            .push((req.input_id.clone(), req.lane.clone()));
        self.turn_started.notify_waiters();

        let _ = event_tx.send(RunnerEvent::TextDelta("Hello ".to_string()));
        let _ = event_tx.send(RunnerEvent::TextDelta("from mock!".to_string()));

        if self.hold_turn.load(Ordering::SeqCst) {
            self.release_turn.notified().await;
        }

        if self.crash_next.swap(false, Ordering::SeqCst) {
            return Err(RunnerError::Crashed {
                reason: "mock runner killed mid-turn".to_string(),
                exited_fence: Some(RunnerProcessFence {
                    pid: 9999,
                    start_time_ticks: 12345,
                }),
            });
        }

        Ok(RunnerTurnOutcome {
            assistant_text: format!("Hello from mock! (echo: {})", req.input_id),
            tools: Vec::new(),
            input_tokens: 12,
            output_tokens: 8,
            session_id: Some("mock-sess-1".to_string()),
        })
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        self.release_turn.notify_waiters();
        Ok(())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        Ok(Some(RunnerProcessFence {
            pid: 9999,
            start_time_ticks: 12345,
        }))
    }

    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError> {
        Ok(Arc::new(MockRunner {
            deliveries: AtomicUsize::new(0),
            delivered_log: Arc::clone(&self.delivered_log),
            crash_next: AtomicBool::new(false),
            hold_turn: AtomicBool::new(false),
            turn_started: Notify::new(),
            release_turn: Notify::new(),
        }))
    }
}

fn attach_peer(mut req: Request<Body>, ip: IpAddr) -> Request<Body> {
    req.extensions_mut()
        .insert(ConnectInfo(SocketAddr::new(ip, 50000)));
    req
}

#[tokio::test]
async fn desk_server_auth_middleware_csrf_and_idempotency() {
    let Some(pg) = EphemeralPg::start("auth", "desk_server_auth_middleware_csrf_and_idempotency")
    else {
        return;
    };
    let cfg = pg.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();
    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg).await.unwrap();

    let runner = Arc::new(MockRunner::new());
    let coord = TurnCoordinator::start(writer.clone(), runner.clone(), AssistantConfig::default())
        .await
        .unwrap();

    let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
    let other_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 99));
    let auth = Arc::new(AuthConfig::tailscale(
        Arc::new(MockWhois {
            allowed_ip,
            device_name: "desktop".to_string(),
        }),
        vec!["desktop".to_string()],
    ));
    let draft_executor = Arc::new(DraftExecutor::new(
        writer.clone(),
        Arc::new(ConnectorRegistry::new()),
    ));
    let passkeys = PasskeyManager::new(writer.clone(), WebAuthnConfig::default()).unwrap();
    let app = build_router(AppState {
        coordinator: coord,
        draft_executor,
        passkeys,
        watch_engine: None,
        watch_control: None,
        notifier: None,
        host_resolver: None,
        reader,
        writer,
        auth,
        herdr_socket_path: None,
    });

    // 1. Unknown Tailscale IP -> 403 Forbidden (fail-closed).
    let req = attach_peer(
        Request::builder()
            .uri("/desk/status")
            .body(Body::empty())
            .unwrap(),
        other_ip,
    );
    let res = app.clone().oneshot(req).await.unwrap();
    assert_eq!(res.status(), StatusCode::FORBIDDEN);

    // 2. Allowlisted Tailscale device -> 200 OK on /desk with nonce CSP!
    let req = attach_peer(
        Request::builder().uri("/desk").body(Body::empty()).unwrap(),
        allowed_ip,
    );
    let res = app.clone().oneshot(req).await.unwrap();
    assert_eq!(res.status(), StatusCode::OK);
    let csp = res
        .headers()
        .get(header::CONTENT_SECURITY_POLICY)
        .unwrap()
        .to_str()
        .unwrap()
        .to_string();
    assert!(csp.contains("script-src 'nonce-"));
    assert!(csp.contains("default-src 'none'"));

    // 3. Cross-origin POST rejected with 403 CSRF guard.
    let req = attach_peer(
        Request::builder()
            .method(Method::POST)
            .uri("/desk/messages")
            .header(header::HOST, "desktop.shire-mizar.ts.net:8642")
            .header(header::ORIGIN, "https://attacker.example")
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(
                json!({"input_id":"inp-csrf","text":"hi"}).to_string(),
            ))
            .unwrap(),
        allowed_ip,
    );
    let res = app.clone().oneshot(req).await.unwrap();
    assert_eq!(res.status(), StatusCode::FORBIDDEN);

    // 4. Same-origin idempotent POST /desk/messages: 202 -> 200 (deduped) -> 409 (conflict).
    let body_str = json!({"input_id":"inp-idem-1","text":"hello world"}).to_string();
    let mk_post = |b: String| {
        attach_peer(
            Request::builder()
                .method(Method::POST)
                .uri("/desk/messages")
                .header(header::HOST, "desktop.shire-mizar.ts.net:8642")
                .header(header::ORIGIN, "https://desktop.shire-mizar.ts.net:8642")
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(b))
                .unwrap(),
            allowed_ip,
        )
    };
    let r1 = app
        .clone()
        .oneshot(mk_post(body_str.clone()))
        .await
        .unwrap();
    assert_eq!(r1.status(), StatusCode::ACCEPTED);

    let r2 = app.clone().oneshot(mk_post(body_str)).await.unwrap();
    assert_eq!(r2.status(), StatusCode::OK);
    let r2_bytes = axum::body::to_bytes(r2.into_body(), 65536).await.unwrap();
    let r2_json: Value = serde_json::from_slice(&r2_bytes).unwrap();
    assert_eq!(r2_json["deduped"], json!(true));

    let conflict_body = json!({"input_id":"inp-idem-1","text":"mutated payload"}).to_string();
    let r3 = app.clone().oneshot(mk_post(conflict_body)).await.unwrap();
    assert_eq!(r3.status(), StatusCode::CONFLICT);
}

#[tokio::test]
async fn e2e_sse_resume_last_event_id_and_mock_runner_crash_uncertain_zero_resend() {
    let Some(pg) = EphemeralPg::start(
        "e2e",
        "e2e_sse_resume_last_event_id_and_mock_runner_crash_uncertain_zero_resend",
    ) else {
        return;
    };
    let cfg = pg.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();
    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    let runner1 = Arc::new(MockRunner::new());
    let coord1 =
        TurnCoordinator::start(writer.clone(), runner1.clone(), AssistantConfig::default())
            .await
            .unwrap();
    let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
    let auth = Arc::new(AuthConfig::tailscale(
        Arc::new(MockWhois {
            allowed_ip,
            device_name: "desktop".to_string(),
        }),
        vec!["desktop".to_string()],
    ));
    let draft_executor = Arc::new(DraftExecutor::new(
        writer.clone(),
        Arc::new(ConnectorRegistry::new()),
    ));
    let passkeys = PasskeyManager::new(writer.clone(), WebAuthnConfig::default()).unwrap();
    let app = build_router(AppState {
        coordinator: coord1.clone(),
        draft_executor: draft_executor.clone(),
        passkeys: passkeys.clone(),
        watch_engine: None,
        watch_control: None,
        notifier: None,
        host_resolver: None,
        reader: reader.clone(),
        writer: writer.clone(),
        auth: auth.clone(),
        herdr_socket_path: None,
    });

    // Bind ephemeral local TCP port so we can open real HTTP/SSE streams.
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server_task = tokio::spawn(async move {
        let _ = axum::serve(
            listener,
            app.into_make_service_with_connect_info::<SocketAddr>(),
        )
        .await;
    });

    // 1. Admit prompt and wait for turn completion.
    let r1 = coord1
        .admit_message(qm_assistant::AdmitMessageRequest {
            input_id: "inp-sse-1".to_string(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Normal,
            text: "stream me deltas".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-sse-1".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    assert!(!r1.deduped);

    // Wait until input completes.
    for _ in 0..50 {
        let inp = writer.get_desk_input("inp-sse-1").await.unwrap();
        if inp.state == InputState::Completed {
            break;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(
        writer.get_desk_input("inp-sse-1").await.unwrap().state,
        InputState::Completed
    );

    // Snapshot to discover stream_id and all emitted events.
    let snap = reader
        .desk_stream_snapshot(&coord1.thread().thread_id, 100)
        .await
        .unwrap();
    assert!(
        snap.events.len() >= 5,
        "expected admitted + turn + deltas + complete"
    );
    let mid_event = &snap.events[2];
    let resume_cursor = mid_event.cursor();

    // 2. Reconnect to /desk/events with Last-Event-ID = mid_event.cursor() over oneshot
    // and assert we receive the exact remaining events (zero lost, zero duplicated!).
    let sse_app = build_router(AppState {
        coordinator: coord1.clone(),
        draft_executor,
        passkeys,
        watch_engine: None,
        watch_control: None,
        notifier: None,
        host_resolver: None,
        reader: reader.clone(),
        writer: writer.clone(),
        auth: auth.clone(),
        herdr_socket_path: None,
    });
    let sse_req = attach_peer(
        Request::builder()
            .uri("/desk/events")
            .header("last-event-id", &resume_cursor)
            .body(Body::empty())
            .unwrap(),
        allowed_ip,
    );
    let sse_res = sse_app.clone().oneshot(sse_req).await.unwrap();
    assert_eq!(sse_res.status(), StatusCode::OK);

    let expected_remaining: Vec<i64> = snap
        .events
        .iter()
        .filter(|e| e.seq > mid_event.seq)
        .map(|e| e.seq)
        .collect();
    let mut body_stream = sse_res.into_body().into_data_stream();
    let mut received_seqs = Vec::new();
    let mut buf = String::new();
    let collect_deadline = tokio::time::sleep(Duration::from_secs(2));
    tokio::pin!(collect_deadline);
    while received_seqs.len() < expected_remaining.len() {
        tokio::select! {
            _ = &mut collect_deadline => break,
            chunk = body_stream.next() => {
                let Some(Ok(bytes)) = chunk else { break };
                buf.push_str(&String::from_utf8_lossy(&bytes));
                while let Some(pos) = buf.find("\n\n") {
                    let frame = buf[..pos].to_string();
                    buf.drain(..pos + 2);
                    for line in frame.lines() {
                        if let Some(data) = line.strip_prefix("data:") {
                            if let Ok(v) = serde_json::from_str::<Value>(data.trim()) {
                                if let Some(seq) = v.get("seq").and_then(Value::as_i64) {
                                    received_seqs.push(seq);
                                }
                            }
                        }
                    }
                }
            }
        }
    }
    assert_eq!(
        received_seqs, expected_remaining,
        "Last-Event-ID resume must deliver exact remaining events with zero loss/duplication"
    );

    // 3. Stale/mismatched stream_id cursor returns 410 Gone (reset_required).
    let stale_req = attach_peer(
        Request::builder()
            .uri("/desk/events?cursor=str-000000000000:0")
            .body(Body::empty())
            .unwrap(),
        allowed_ip,
    );
    let stale_res = sse_app.clone().oneshot(stale_req).await.unwrap();
    assert_eq!(stale_res.status(), StatusCode::GONE);

    // 4. Mock runner crash mid-turn -> restart TurnCoordinator -> input is Uncertain & ZERO auto-resend!
    runner1.hold_turn.store(true, Ordering::SeqCst);
    runner1.crash_next.store(true, Ordering::SeqCst);
    let deliveries_before = runner1.deliveries();
    coord1
        .admit_message(qm_assistant::AdmitMessageRequest {
            input_id: "inp-crash-e2e".to_string(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Normal,
            text: "do risky work".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-crash-e2e".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();

    // Wait for mock runner to start the turn, then simulate crash!
    tokio::time::timeout(Duration::from_secs(2), runner1.turn_started.notified())
        .await
        .expect("runner started turn");
    assert_eq!(runner1.deliveries(), deliveries_before + 1);

    // Release turn so runner returns RunnerError::Crashed mid-turn.
    runner1.hold_turn.store(false, Ordering::SeqCst);
    runner1.release_turn.notify_waiters();

    for _ in 0..50 {
        let inp = writer.get_desk_input("inp-crash-e2e").await.unwrap();
        if inp.state == InputState::Uncertain {
            break;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(
        writer.get_desk_input("inp-crash-e2e").await.unwrap().state,
        InputState::Uncertain
    );

    // Restart a brand-new TurnCoordinator with a fresh mock runner (0 deliveries).
    let runner2 = Arc::new(MockRunner::new());
    let coord2 =
        TurnCoordinator::start(writer.clone(), runner2.clone(), AssistantConfig::default())
            .await
            .unwrap();
    tokio::time::sleep(Duration::from_millis(100)).await;

    // HARD INVARIANT: input remains Uncertain and runner2 recorded ZERO re-deliveries!
    assert_eq!(
        writer.get_desk_input("inp-crash-e2e").await.unwrap().state,
        InputState::Uncertain
    );
    assert_eq!(
        runner2.deliveries(),
        0,
        "restarted TurnCoordinator MUST NOT auto-resend Uncertain input"
    );

    // Explicit reconcile with retry_new_id creates a new input_id and dispatches THAT one once.
    let rec = coord2
        .reconcile_input(
            "inp-crash-e2e",
            qm_core::ReconcileAction::RetryNewId,
            "verified safe to retry",
            Some("inp-crash-e2e-retry"),
        )
        .await
        .unwrap();
    assert_eq!(rec.reconciled.state, InputState::Reconciled);
    assert_eq!(
        rec.retry_input.as_ref().unwrap().input_id,
        "inp-crash-e2e-retry"
    );

    for _ in 0..50 {
        let inp = writer.get_desk_input("inp-crash-e2e-retry").await.unwrap();
        if inp.state == InputState::Completed {
            break;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(
        writer
            .get_desk_input("inp-crash-e2e-retry")
            .await
            .unwrap()
            .state,
        InputState::Completed
    );
    assert_eq!(runner2.deliveries(), 1);

    let _ = addr;
    server_task.abort();
}

#[tokio::test]
async fn startup_recovery_resumes_admitted_and_queued_inputs_and_never_resends_running() {
    let Some(pg) = EphemeralPg::start(
        "recover",
        "startup_recovery_resumes_admitted_and_queued_inputs_and_never_resends_running",
    ) else {
        return;
    };
    let cfg = pg.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();
    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg).await.unwrap();

    let asst_cfg = AssistantConfig::default();
    let thread = writer
        .ensure_default_desk_thread(asst_cfg.runner, &asst_cfg.model)
        .await
        .unwrap();

    // Seed pre-crash database state simulating an abrupt daemon crash mid-turn:
    // 1) A `running` input with an active turn -> MUST become Uncertain, ZERO auto-resend.
    writer
        .admit_desk_input(&qm_store::AdmitDeskInputRequest {
            input_id: "inp-rec-running".to_string(),
            thread_id: thread.thread_id.clone(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Normal,
            text_body: "was running when daemon died".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-running".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    let started = writer
        .start_desk_turn(&qm_store::StartDeskTurnRequest {
            thread_id: thread.thread_id.clone(),
            input_id: "inp-rec-running".to_string(),
            lane: "main".to_string(),
            runner_kind: RunnerKind::Agy,
            model: asst_cfg.model.clone(),
            runner_session_id: "sess-old".to_string(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-running".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();

    // 2) A `steering` input bound to that turn -> MUST become Uncertain, ZERO auto-resend.
    writer
        .admit_desk_input(&qm_store::AdmitDeskInputRequest {
            input_id: "inp-rec-steering".to_string(),
            thread_id: thread.thread_id.clone(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Normal,
            text_body: "was steering when daemon died".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-steering".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    writer
        .set_desk_input_state(
            "inp-rec-steering",
            InputState::Steering,
            Some("main"),
            Some(&started.turn.turn_id),
            None,
        )
        .await
        .unwrap();

    // 3) Two `queued` main-lane inputs waiting in FIFO order.
    for id in ["inp-rec-q1", "inp-rec-q2"] {
        tokio::time::sleep(Duration::from_millis(5)).await;
        writer
            .admit_desk_input(&qm_store::AdmitDeskInputRequest {
                input_id: id.to_string(),
                thread_id: thread.thread_id.clone(),
                client_id: "test".to_string(),
                source: qm_core::InputSource::Operator,
                mode: qm_core::InputMode::Queue,
                text_body: format!("queued message {id}"),
                reply_to: None,
                attachment_ids: Vec::new(),
                causation_event_id: None,
                root_correlation_id: id.to_string(),
                causal_depth: 0,
            })
            .await
            .unwrap();
        writer
            .set_desk_input_state(id, InputState::Queued, Some("main"), None, None)
            .await
            .unwrap();
    }

    // 4) An `admitted` main-lane input that never moved to `queued` before crash.
    tokio::time::sleep(Duration::from_millis(5)).await;
    writer
        .admit_desk_input(&qm_store::AdmitDeskInputRequest {
            input_id: "inp-rec-admitted".to_string(),
            thread_id: thread.thread_id.clone(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Normal,
            text_body: "admitted right before crash".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-admitted".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();

    // 5) A `queued` parallel-lane input and an `admitted` parallel-lane input.
    tokio::time::sleep(Duration::from_millis(5)).await;
    writer
        .admit_desk_input(&qm_store::AdmitDeskInputRequest {
            input_id: "inp-rec-par-q".to_string(),
            thread_id: thread.thread_id.clone(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Parallel,
            text_body: "parallel queued before crash".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-par-q".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();
    writer
        .set_desk_input_state(
            "inp-rec-par-q",
            InputState::Queued,
            Some("parallel-4"),
            None,
            None,
        )
        .await
        .unwrap();

    tokio::time::sleep(Duration::from_millis(5)).await;
    writer
        .admit_desk_input(&qm_store::AdmitDeskInputRequest {
            input_id: "inp-rec-par-adm".to_string(),
            thread_id: thread.thread_id.clone(),
            client_id: "test".to_string(),
            source: qm_core::InputSource::Operator,
            mode: qm_core::InputMode::Parallel,
            text_body: "parallel admitted before crash".to_string(),
            reply_to: None,
            attachment_ids: Vec::new(),
            causation_event_id: None,
            root_correlation_id: "inp-rec-par-adm".to_string(),
            causal_depth: 0,
        })
        .await
        .unwrap();

    // Start a brand-new TurnCoordinator against the existing DB state.
    let runner = Arc::new(MockRunner::new());
    let _coord = TurnCoordinator::start(writer.clone(), runner.clone(), asst_cfg)
        .await
        .unwrap();

    let expected_resumed = [
        "inp-rec-q1",
        "inp-rec-q2",
        "inp-rec-admitted",
        "inp-rec-par-q",
        "inp-rec-par-adm",
    ];
    for _ in 0..150 {
        let mut all_done = true;
        for id in expected_resumed {
            if writer.get_desk_input(id).await.unwrap().state != InputState::Completed {
                all_done = false;
                break;
            }
        }
        if all_done {
            break;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }

    // 1. Running and steering inputs MUST be Uncertain with ZERO deliveries.
    assert_eq!(
        writer
            .get_desk_input("inp-rec-running")
            .await
            .unwrap()
            .state,
        InputState::Uncertain
    );
    assert_eq!(
        writer
            .get_desk_input("inp-rec-steering")
            .await
            .unwrap()
            .state,
        InputState::Uncertain
    );

    // 2. All queued & admitted inputs MUST have completed.
    for id in expected_resumed {
        assert_eq!(
            writer.get_desk_input(id).await.unwrap().state,
            InputState::Completed,
            "expected recovered input {id} to complete"
        );
    }

    // 3. Verify runner delivery log: zero auto-resend for running/steering,
    // exact FIFO order for main lane, and parallel lanes dispatched on parallel-*.
    let log = runner.delivered_log();
    assert!(
        !log.iter()
            .any(|(id, _)| id == "inp-rec-running" || id == "inp-rec-steering"),
        "running/steering inputs must NEVER be auto-resent, log={log:?}"
    );

    let main_deliveries: Vec<&str> = log
        .iter()
        .filter(|(_, lane)| lane == "main")
        .map(|(id, _)| id.as_str())
        .collect();
    assert_eq!(
        main_deliveries,
        vec!["inp-rec-q1", "inp-rec-q2", "inp-rec-admitted"],
        "main-lane recovered inputs must run in exact admission order without duplicates"
    );

    let par_deliveries: Vec<(&str, &str)> = log
        .iter()
        .filter(|(_, lane)| lane.starts_with("parallel-"))
        .map(|(id, lane)| (id.as_str(), lane.as_str()))
        .collect();
    assert_eq!(
        par_deliveries.len(),
        2,
        "expected exactly 2 parallel deliveries, got {par_deliveries:?}"
    );
    let par_q_lane = par_deliveries
        .iter()
        .find(|(id, _)| *id == "inp-rec-par-q")
        .map(|(_, lane)| *lane);
    let par_adm_lane = par_deliveries
        .iter()
        .find(|(id, _)| *id == "inp-rec-par-adm")
        .map(|(_, lane)| *lane);
    assert_eq!(par_q_lane, Some("parallel-4"));
    assert!(
        matches!(par_adm_lane, Some(lane) if lane.starts_with("parallel-") && lane != "parallel-4"),
        "expected recovered admitted parallel input on a distinct parallel-* lane, got {par_adm_lane:?}"
    );

    // 4. Verify `admitted` inputs transitioned through `queued` before running.
    let snap = reader
        .desk_stream_snapshot(&thread.thread_id, 200)
        .await
        .unwrap();
    for admitted_id in ["inp-rec-admitted", "inp-rec-par-adm"] {
        let states: Vec<&str> = snap
            .events
            .iter()
            .filter(|e| {
                e.kind == qm_core::StreamEventKind::InputState
                    && e.input_id.as_deref() == Some(admitted_id)
            })
            .filter_map(|e| e.payload.get("state").and_then(Value::as_str))
            .collect();
        assert_eq!(
            states,
            vec!["queued", "running", "completed"],
            "expected valid FSM transition Admitted -> Queued -> Running -> Completed for {admitted_id}"
        );
    }
}
