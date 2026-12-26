//! End-to-end Sprint 2 HTTP/Drafts/WebAuthn/Policy/Executor integration tests
//! on an isolated throwaway Postgres cluster (never touching live `/run/user/1000/qm-pg`).

use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex as StdMutex};

use async_trait::async_trait;
use axum::body::Body;
use axum::extract::ConnectInfo;
use axum::http::{header, Method, Request, StatusCode};
use qm_assistant::{
    AssistantRunner, ConnectorDeliveryOutcome, ConnectorRegistry, ConnectorVerifyOutcome,
    DraftExecutor, ExternalConnector, InterceptedToolCall, RunnerError, RunnerEvent,
    RunnerSessionInfo, RunnerTurnOutcome, RunnerTurnRequest, ToolPolicyInterceptor,
    TurnCoordinator,
};
use qm_core::{
    verify_evidence_artifact_receipt, AssistantConfig, DraftAction, DraftConnector, DraftState,
    EvidenceArtifact, PasskeyPolicy, PasskeyPolicyConfig, PolicyClass, RunnerKind,
    RunnerProcessFence, ToolCallSpec,
};
use qm_desk_server::{
    build_router, AppState, AuthConfig, BackendAuthState, BackendRegState, PasskeyBackend,
    PasskeyError, PasskeyManager, TailscalePeer, TailscaleWhoisVerifier, VerifiedPasskeyAssertion,
    WebAuthnConfig,
};
use qm_store::{
    clean_posix_path, ConnectConfig, Store, WebAuthnCredentialRecord, WriteStore, DEFAULT_PG_SOCKET,
};
use serde_json::{json, Value};
use tokio::sync::mpsc;
use tower::ServiceExt;
use uuid::Uuid;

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
                panic!("{test_name}: PostgreSQL binaries not found on CI");
            }
            eprintln!("skipping {test_name}: PostgreSQL binaries not found");
            return None;
        };

        let seq = CLUSTER_SEQ.fetch_add(1, Ordering::Relaxed);
        let pid = std::process::id();
        let root_dir = std::env::temp_dir().join(format!("qm-draft-api-{tag}-{pid}-{seq}"));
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
        let dbname = format!("qm_draft_api_{seq}");

        let init = Command::new(&bins.initdb)
            .args([
                "-D",
                pgdata.to_str().unwrap(),
                "-U",
                &user,
                "-A",
                "trust",
                "--encoding=UTF8",
                "--no-instructions",
            ])
            .output()
            .expect("spawn initdb");
        assert!(init.status.success());

        let opts = format!(
            "-k {} -h '' -c fsync=off -c synchronous_commit=off",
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
            .expect("spawn pg_ctl");
        assert!(start.status.success());

        let create = Command::new(&bins.createdb)
            .args(["-h", socket_dir.to_str().unwrap(), "-U", &user, &dbname])
            .output()
            .expect("spawn createdb");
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
            .args(["-D", self.pgdata.to_str().unwrap(), "-m", "fast", "stop"])
            .output();
        let _ = std::fs::remove_dir_all(&self.root_dir);
    }
}

struct NoopRunner;

#[async_trait]
impl AssistantRunner for NoopRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Agy
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        RunnerSessionInfo {
            runner_kind: RunnerKind::Agy,
            model: "mock".into(),
            session_id: Some("sess-1".into()),
            fence: None,
            supports_steering: false,
            alive: true,
        }
    }

    async fn run_turn(
        &self,
        _req: RunnerTurnRequest,
        _tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        Ok(RunnerTurnOutcome {
            assistant_text: "ok".into(),
            tools: Vec::new(),
            session_id: Some("sess-1".into()),
            input_tokens: 1,
            output_tokens: 1,
        })
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        Ok(())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        Ok(None)
    }

    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError> {
        Ok(Arc::new(NoopRunner))
    }
}

struct MockWhois {
    allowed_ip: IpAddr,
}

#[async_trait]
impl TailscaleWhoisVerifier for MockWhois {
    async fn whois(&self, ip: IpAddr) -> Result<TailscalePeer, String> {
        if ip == self.allowed_ip {
            Ok(TailscalePeer {
                device_name: "desktop".into(),
                dns_name: "desktop.shire-mizar.ts.net".into(),
                login_name: "travis@example.com".into(),
                tailscale_ip: ip.to_string(),
            })
        } else {
            Err(format!("unknown peer {ip}"))
        }
    }
}

/// Deterministic software PasskeyBackend verifying token binding without USB hardware.
struct FakePasskeyBackend;

impl PasskeyBackend for FakePasskeyBackend {
    fn start_registration(
        &self,
        _user_id: Uuid,
        username: &str,
        _display_name: &str,
        _existing: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendRegState), PasskeyError> {
        let nonce = Uuid::new_v4().to_string();
        Ok((
            json!({ "publicKey": { "challenge": nonce, "user": { "name": username } } }),
            BackendRegState::Custom(json!({ "nonce": nonce })),
        ))
    }

    fn finish_registration(
        &self,
        credential_json: &Value,
        state: &BackendRegState,
    ) -> Result<(String, Value), PasskeyError> {
        let BackendRegState::Custom(st) = state else {
            return Err(PasskeyError::InvalidChallenge("bad state".into()));
        };
        if credential_json.get("challenge") != st.get("nonce") {
            return Err(PasskeyError::VerificationFailed(
                "registration challenge mismatch".into(),
            ));
        }
        let cred_id = credential_json
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or("cred-test-1")
            .to_string();
        Ok((cred_id.clone(), json!({ "fake_cred_id": cred_id })))
    }

    fn start_authentication(
        &self,
        existing: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendAuthState), PasskeyError> {
        if existing.is_empty() {
            return Err(PasskeyError::NoPasskeyEnrolled);
        }
        let nonce = Uuid::new_v4().to_string();
        Ok((
            json!({ "publicKey": { "challenge": nonce } }),
            BackendAuthState::Custom(json!({ "nonce": nonce })),
        ))
    }

    fn finish_authentication(
        &self,
        credential_json: &Value,
        state: &BackendAuthState,
        existing: &[WebAuthnCredentialRecord],
    ) -> Result<VerifiedPasskeyAssertion, PasskeyError> {
        let BackendAuthState::Custom(st) = state else {
            return Err(PasskeyError::InvalidChallenge("bad state".into()));
        };
        if credential_json.get("challenge") != st.get("nonce") {
            return Err(PasskeyError::VerificationFailed(
                "assertion challenge mismatch".into(),
            ));
        }
        let cred_id = credential_json
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or_else(|| existing[0].credential_id.as_str())
            .to_string();
        Ok(VerifiedPasskeyAssertion {
            credential_id: cred_id,
            updated_passkey_json: None,
        })
    }
}

struct FakeExternalConnector {
    kind: DraftConnector,
    execute_calls: AtomicUsize,
    next_outcome: StdMutex<ConnectorDeliveryOutcome>,
    next_verify: StdMutex<ConnectorVerifyOutcome>,
}

impl FakeExternalConnector {
    fn new(kind: DraftConnector, outcome: ConnectorDeliveryOutcome) -> Self {
        Self {
            kind,
            execute_calls: AtomicUsize::new(0),
            next_outcome: StdMutex::new(outcome),
            next_verify: StdMutex::new(ConnectorVerifyOutcome::ConfirmedNotSent {
                detail: "absent externally".into(),
            }),
        }
    }

    fn calls(&self) -> usize {
        self.execute_calls.load(Ordering::SeqCst)
    }
}

#[async_trait]
impl ExternalConnector for FakeExternalConnector {
    fn connector_kind(&self) -> DraftConnector {
        self.kind
    }

    async fn execute_approved(&self, _draft: &DraftAction) -> ConnectorDeliveryOutcome {
        self.execute_calls.fetch_add(1, Ordering::SeqCst);
        self.next_outcome.lock().unwrap().clone()
    }

    async fn verify_delivery(&self, _draft: &DraftAction) -> ConnectorVerifyOutcome {
        self.next_verify.lock().unwrap().clone()
    }
}

fn attach_peer(mut req: Request<Body>, ip: IpAddr) -> Request<Body> {
    req.extensions_mut()
        .insert(ConnectInfo(SocketAddr::new(ip, 50000)));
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
async fn drafts_api_enforces_stale_digest_409_passkey_policy_receipts_and_reconcile() {
    let Some(cluster) = EphemeralPg::start("api", "drafts_api_full") else {
        return;
    };
    let cfg = cluster.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();
    let coord = TurnCoordinator::start(
        writer.clone(),
        Arc::new(NoopRunner),
        AssistantConfig::default(),
    )
    .await
    .unwrap();

    let slack_conn = Arc::new(FakeExternalConnector::new(
        DraftConnector::Slack,
        ConnectorDeliveryOutcome::Delivered {
            external_id: "1700000000.000777".into(),
            external_url: Some("https://slack.example/archives/D123/p1700000000000777".into()),
            summary: "posted to DM @alice".into(),
            raw_response: json!({ "ok": true }),
        },
    ));
    let gmail_conn = Arc::new(FakeExternalConnector::new(
        DraftConnector::Gmail,
        ConnectorDeliveryOutcome::AmbiguousFailure {
            message: "connection reset after SMTP write".into(),
        },
    ));

    let mut reg = ConnectorRegistry::new();
    reg.register(slack_conn.clone());
    reg.register(gmail_conn.clone());
    let draft_executor = Arc::new(DraftExecutor::new(writer.clone(), Arc::new(reg)));

    let passkeys = PasskeyManager::with_backend(
        writer.clone(),
        WebAuthnConfig {
            passkey_policy: PasskeyPolicyConfig::new(PasskeyPolicy::HighRisk, 7),
            ..Default::default()
        },
        Arc::new(FakePasskeyBackend),
    );

    let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
    let other_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 99));
    let auth = Arc::new(AuthConfig::tailscale(
        Arc::new(MockWhois { allowed_ip }),
        vec!["desktop".into()],
    ));

    let app = build_router(AppState {
        coordinator: coord,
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

    // 1. Policy interceptor refuses `admitter` without creating a draft.
    let interceptor = ToolPolicyInterceptor::new(writer.clone(), PasskeyPolicyConfig::default());
    let denied = interceptor
        .intercept(
            &ToolCallSpec {
                connector: "admitter".into(),
                tool_name: "request_access".into(),
                arguments: json!({ "role": "administrator" }),
                target_summary: "aws".into(),
                rationale: "test".into(),
                path_or_command: None,
            },
            None,
            None,
            "assistant",
        )
        .await
        .unwrap();
    assert!(matches!(
        denied,
        InterceptedToolCall::Denied {
            risk_class: PolicyClass::Class9,
            ..
        }
    ));

    // Intercept Slack DM (Class 5 -> session-only allowed under default HighRisk policy)
    // and Email send (Class 7 -> WebAuthn passkey required under default HighRisk policy).
    let slack_draft = match interceptor
        .intercept(
            &ToolCallSpec {
                connector: "slack".into(),
                tool_name: "conversations_add_message".into(),
                arguments: json!({ "channel": "D123", "thread_ts": "1.2", "text": "v1" }),
                target_summary: "DM @alice".into(),
                rationale: "reply".into(),
                path_or_command: None,
            },
            None,
            None,
            "assistant",
        )
        .await
        .unwrap()
    {
        InterceptedToolCall::DraftCreated {
            draft,
            requires_passkey,
            ..
        } => {
            assert!(!requires_passkey);
            draft
        }
        other => panic!("expected DraftCreated, got {other:?}"),
    };

    let email_draft = match interceptor
        .intercept(
            &ToolCallSpec {
                connector: "gmail".into(),
                tool_name: "send_email".into(),
                arguments: json!({ "to": "bob@example.com", "subject": "Hi", "body": "Body v1" }),
                target_summary: "bob@example.com".into(),
                rationale: "follow up".into(),
                path_or_command: None,
            },
            None,
            None,
            "assistant",
        )
        .await
        .unwrap()
    {
        InterceptedToolCall::DraftCreated {
            draft,
            requires_passkey,
            ..
        } => {
            assert!(requires_passkey);
            draft
        }
        other => panic!("expected DraftCreated, got {other:?}"),
    };

    // 2. Tailscale auth & CSRF guard protect /v1/drafts.
    let (st_denied, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .uri("/v1/drafts")
                    .body(Body::empty())
                    .unwrap(),
                other_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_denied, StatusCode::FORBIDDEN);

    let (st_csrf, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/reject", slack_draft.draft_id))
                    .header(header::HOST, "desktop.shire-mizar.ts.net:8642")
                    .header(header::ORIGIN, "https://evil.example.com")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from("{}"))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_csrf, StatusCode::FORBIDDEN);

    // 3. Edit Slack draft -> bumps revision to 2 -> stale-digest approve returns 409 Conflict!
    let (st_patch, patched) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::PATCH)
                    .uri(format!("/v1/drafts/{}", slack_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 1,
                            "payload_json": { "channel": "D123", "thread_ts": "1.2", "text": "v2 edited" }
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_patch, StatusCode::OK);
    let new_digest = patched["draft"]["payload_sha256"]
        .as_str()
        .unwrap()
        .to_string();
    assert_eq!(patched["draft"]["revision"], json!(2));
    assert_ne!(new_digest, slack_draft.payload_sha256);

    // Stale digest approval -> 409 Conflict, ZERO external calls!
    let (st_stale, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/approve", slack_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 2,
                            "expected_digest": slack_draft.payload_sha256
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_stale, StatusCode::CONFLICT);
    assert_eq!(slack_conn.calls(), 0);

    // 4. Valid approval for Class 5 Slack draft (session-only under default HighRisk policy) -> Sent + cryptographic receipt!
    let (st_ok, sent_body) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/approve", slack_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 2,
                            "expected_digest": new_digest
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_ok, StatusCode::OK);
    assert_eq!(sent_body["draft"]["state"], json!("sent"));
    assert_eq!(slack_conn.calls(), 1);
    let art_id = sent_body["draft"]["delivery_artifact_id"]
        .as_str()
        .expect("delivery_artifact_id must be present");
    assert!(art_id.starts_with("art-"));

    // Verify receipt over GET /v1/artifacts/:id.
    let (st_art, art_json) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .uri(format!("/v1/artifacts/{art_id}"))
                    .body(Body::empty())
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_art, StatusCode::OK);
    let artifact: EvidenceArtifact = serde_json::from_value(art_json).unwrap();
    assert!(verify_evidence_artifact_receipt(&artifact).unwrap());

    // 5. High-risk Class 7 Email draft fails closed when zero passkeys are enrolled (428 Precondition Required).
    let (st_no_pk, no_pk_body) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/approve", email_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 1,
                            "expected_digest": email_draft.payload_sha256
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_no_pk, StatusCode::PRECONDITION_REQUIRED);
    assert!(no_pk_body["error"]
        .as_str()
        .unwrap()
        .contains("passkey_required_none_enrolled"));
    assert_eq!(gmail_conn.calls(), 0);

    // 6. Enroll a passkey via /desk/auth/enroll/* and test login/logout.
    let (st_eo, enroll_opts) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/auth/enroll/options")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(json!({ "label": "Test Key" }).to_string()))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_eo, StatusCode::OK);
    let enroll_chl = enroll_opts["challenge_id"].as_str().unwrap();
    let enroll_nonce = enroll_opts["public_key_options"]["publicKey"]["challenge"]
        .as_str()
        .unwrap();

    let (st_ef, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/auth/enroll/finish")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "challenge_id": enroll_chl,
                            "credential": { "id": "cred-1", "challenge": enroll_nonce }
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_ef, StatusCode::CREATED);

    // Login sets __Host-qm_desk_session cookie; logout clears it.
    let (st_lo, login_opts) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/auth/login/options")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from("{}"))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_lo, StatusCode::OK);
    let login_res = app
        .clone()
        .oneshot(attach_peer(
            Request::builder()
                .method(Method::POST)
                .uri("/desk/auth/login/finish")
                .header(header::CONTENT_TYPE, "application/json")
                .header("x-desk-csrf", "1")
                .body(Body::from(
                    json!({
                        "challenge_id": login_opts["challenge_id"],
                        "credential": {
                            "id": "cred-1",
                            "challenge": login_opts["public_key_options"]["publicKey"]["challenge"]
                        }
                    })
                    .to_string(),
                ))
                .unwrap(),
            allowed_ip,
        ))
        .await
        .unwrap();
    assert_eq!(login_res.status(), StatusCode::OK);
    let set_cookie = login_res
        .headers()
        .get(header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .to_string();
    assert!(set_cookie.starts_with("__Host-qm_desk_session="));
    assert!(set_cookie.contains("HttpOnly"));
    assert!(set_cookie.contains("SameSite=Strict"));

    let (st_out, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/auth/logout")
                    .header(header::COOKIE, set_cookie.split(';').next().unwrap())
                    .header("x-desk-csrf", "1")
                    .body(Body::empty())
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_out, StatusCode::OK);

    // 7. Mint draft assertion challenge bound to rev 1 -> edit draft -> old challenge invalidated!
    let (st_ao1, ao1) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!(
                        "/v1/drafts/{}/assertion/options",
                        email_draft.draft_id
                    ))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from("{}"))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_ao1, StatusCode::OK);
    assert_eq!(ao1["payload_sha256"], json!(email_draft.payload_sha256));

    // Edit email draft -> rev 2.
    let (st_ep, ep) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::PATCH)
                    .uri(format!("/v1/drafts/{}", email_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 1,
                            "payload_json": { "to": "bob@example.com", "subject": "Hi", "body": "Body v2" }
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_ep, StatusCode::OK);
    let email_v2_digest = ep["draft"]["payload_sha256"].as_str().unwrap().to_string();

    // Using rev-1 challenge against rev-2 fails (invalidated on edit)!
    let (st_old_chl, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/approve", email_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 2,
                            "expected_digest": email_v2_digest,
                            "challenge_id": ao1["challenge_id"],
                            "credential": {
                                "id": "cred-1",
                                "challenge": ao1["public_key_options"]["publicKey"]["challenge"]
                            }
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_old_chl, StatusCode::BAD_REQUEST);
    assert_eq!(gmail_conn.calls(), 0);

    // 8. Mint fresh challenge for rev 2 -> approve -> ambiguous failure -> SendUncertain -> read-only reconcile!
    let (st_ao2, ao2) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!(
                        "/v1/drafts/{}/assertion/options",
                        email_draft.draft_id
                    ))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from("{}"))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_ao2, StatusCode::OK);

    let (st_unc, unc_body) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/approve", email_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "expected_revision": 2,
                            "expected_digest": email_v2_digest,
                            "challenge_id": ao2["challenge_id"],
                            "credential": {
                                "id": "cred-1",
                                "challenge": ao2["public_key_options"]["publicKey"]["challenge"]
                            }
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_unc, StatusCode::OK);
    assert_eq!(unc_body["draft"]["state"], json!("send_uncertain"));
    assert_eq!(gmail_conn.calls(), 1);

    // Reconcile via read-only connector probe (which returns ConfirmedNotSent) -> re-opens at rev 3!
    let (st_rec, rec_body) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri(format!("/v1/drafts/{}/reconcile", email_draft.draft_id))
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from("{}"))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_rec, StatusCode::OK);
    assert_eq!(rec_body["resolved"], json!(true));
    assert_eq!(rec_body["draft"]["state"], json!("pending_review"));
    assert_eq!(rec_body["draft"]["revision"], json!(3));
    assert_eq!(gmail_conn.calls(), 1);

    let persisted = reader.get_draft(&email_draft.draft_id).await.unwrap();
    assert_eq!(persisted.state, DraftState::PendingReview);
    assert_eq!(persisted.revision, 3);
}

struct ScriptedTurn {
    assistant_text: String,
    tool_events: Vec<RunnerEvent>,
}

struct ScriptedMockRunner {
    turns: StdMutex<std::collections::VecDeque<ScriptedTurn>>,
}

impl ScriptedMockRunner {
    fn new(turns: Vec<ScriptedTurn>) -> Self {
        Self {
            turns: StdMutex::new(turns.into()),
        }
    }
}

#[async_trait]
impl AssistantRunner for ScriptedMockRunner {
    fn kind(&self) -> RunnerKind {
        RunnerKind::Agy
    }

    async fn session_info(&self) -> RunnerSessionInfo {
        RunnerSessionInfo {
            runner_kind: RunnerKind::Agy,
            model: "scripted-mock".into(),
            session_id: Some("sess-scripted".into()),
            fence: None,
            supports_steering: false,
            alive: true,
        }
    }

    async fn run_turn(
        &self,
        _req: RunnerTurnRequest,
        tx: mpsc::UnboundedSender<RunnerEvent>,
    ) -> Result<RunnerTurnOutcome, RunnerError> {
        let scripted = self
            .turns
            .lock()
            .unwrap()
            .pop_front()
            .unwrap_or(ScriptedTurn {
                assistant_text: "default ok".into(),
                tool_events: Vec::new(),
            });
        for ev in scripted.tool_events {
            let _ = tx.send(ev);
        }
        let _ = tx.send(RunnerEvent::TextDelta(scripted.assistant_text.clone()));
        Ok(RunnerTurnOutcome {
            assistant_text: scripted.assistant_text,
            tools: Vec::new(),
            session_id: Some("sess-scripted".into()),
            input_tokens: 12,
            output_tokens: 24,
        })
    }

    async fn abort(&self) -> Result<(), RunnerError> {
        Ok(())
    }

    async fn rotate(&self) -> Result<Option<RunnerProcessFence>, RunnerError> {
        Ok(None)
    }

    async fn spawn_ephemeral(&self) -> Result<Arc<dyn AssistantRunner>, RunnerError> {
        Ok(Arc::new(NoopRunner))
    }
}

async fn wait_for_input_completed(
    reader: &Store,
    thread_id: &str,
    input_id: &str,
) -> Vec<qm_core::DeskStreamEvent> {
    for _ in 0..200 {
        let snap = reader.desk_stream_snapshot(thread_id, 500).await.unwrap();
        let completed = snap.events.iter().any(|ev| {
            ev.kind == qm_core::StreamEventKind::InputState
                && ev.input_id.as_deref() == Some(input_id)
                && ev.payload.get("state").and_then(Value::as_str) == Some("completed")
        });
        if completed {
            return snap.events;
        }
        tokio::time::sleep(std::time::Duration::from_millis(20)).await;
    }
    panic!("timed out waiting for input {input_id} to complete");
}

#[tokio::test]
async fn assistant_runtime_wires_policy_gate_for_drafts_denials_malformed_tools_and_fast_path() {
    let Some(cluster) = EphemeralPg::start("runtime-policy", "runtime_policy_gate") else {
        return;
    };
    let cfg = cluster.connect_config();
    WriteStore::connect_unchecked(cfg.clone())
        .await
        .unwrap()
        .migrate()
        .await
        .unwrap();

    let writer = WriteStore::connect(cfg.clone()).await.unwrap();
    let reader = Store::connect(cfg.clone()).await.unwrap();

    let slack_proposal_reply = "\
I drafted the Slack update for your review:

```quartermaster-draft
{
  \"connector\": \"slack\",
  \"tool_name\": \"conversations_add_message\",
  \"arguments\": {
    \"channel\": \"#eng\",
    \"text\": \"Release green. Authorization: Bearer super_secret_token_xyz123\",
    \"api_key\": \"sk-should-be-redacted\"
  },
  \"target_summary\": \"#eng\",
  \"rationale\": \"Share release status\"
}
```
";

    let admitter_proposal_reply = "\
Requesting admin access:

```quartermaster-draft
{
  \"connector\": \"admitter\",
  \"tool_name\": \"request_access\",
  \"arguments\": { \"role\": \"administrator\" },
  \"target_summary\": \"aws-admin\",
  \"rationale\": \"break glass\"
}
```
";

    let malformed_proposal_reply = "\
Here is a broken draft block:

```quartermaster-draft
{ not valid json Authorization: Bearer secret_leak_999
```
";

    let normal_reply = "\
Everything is green. Here is a normal code snippet:

```rust
fn main() { println!(\"hello\"); }
```
";

    let observed_write_reply = "Checked the PR status.";

    let runner = Arc::new(ScriptedMockRunner::new(vec![
        ScriptedTurn {
            assistant_text: slack_proposal_reply.into(),
            tool_events: Vec::new(),
        },
        ScriptedTurn {
            assistant_text: admitter_proposal_reply.into(),
            tool_events: Vec::new(),
        },
        ScriptedTurn {
            assistant_text: malformed_proposal_reply.into(),
            tool_events: Vec::new(),
        },
        ScriptedTurn {
            assistant_text: normal_reply.into(),
            tool_events: Vec::new(),
        },
        ScriptedTurn {
            assistant_text: observed_write_reply.into(),
            tool_events: vec![RunnerEvent::ToolStart {
                tool_name: "bash".into(),
                summary: "gh pr merge 42 --squash".into(),
            }],
        },
    ]));

    let asst_cfg = AssistantConfig::default();
    let policy_interceptor =
        ToolPolicyInterceptor::new(writer.clone(), asst_cfg.passkey_policy_config());
    let coord = TurnCoordinator::start_with_policy(
        writer.clone(),
        runner,
        asst_cfg.clone(),
        policy_interceptor,
    )
    .await
    .unwrap();

    let slack_conn = Arc::new(FakeExternalConnector::new(
        DraftConnector::Slack,
        ConnectorDeliveryOutcome::Delivered {
            external_id: "should-never-send".into(),
            external_url: None,
            summary: "must not be called".into(),
            raw_response: json!({}),
        },
    ));
    let mut reg = ConnectorRegistry::new();
    reg.register(slack_conn.clone());
    let draft_executor = Arc::new(DraftExecutor::new(writer.clone(), Arc::new(reg)));
    let passkeys = PasskeyManager::with_backend(
        writer.clone(),
        WebAuthnConfig {
            passkey_policy: asst_cfg.passkey_policy_config(),
            ..Default::default()
        },
        Arc::new(FakePasskeyBackend),
    );
    let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
    let auth = Arc::new(AuthConfig::tailscale(
        Arc::new(MockWhois { allowed_ip }),
        vec!["desktop".into()],
    ));
    let app = build_router(AppState {
        coordinator: coord.clone(),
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
    let thread_id = coord.thread().thread_id.clone();

    // 1. Turn proposing a Slack message -> exactly ONE pending_review draft, bound to source_turn_id,
    //    secrets redacted, ZERO connector deliveries, surfaced in snapshot + daemon_notice stream event.
    let (st1, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({ "input_id": "inp-slack-draft-1", "text": "post update to #eng" })
                            .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st1, StatusCode::ACCEPTED);
    let events1 = wait_for_input_completed(&reader, &thread_id, "inp-slack-draft-1").await;

    let drafts_after_1 = reader
        .list_drafts(&qm_store::DraftListFilter {
            include_terminal: true,
            limit: 50,
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(drafts_after_1.len(), 1);
    let created = &drafts_after_1[0];
    assert_eq!(created.connector, DraftConnector::Slack);
    assert_eq!(created.state, DraftState::PendingReview);
    assert_eq!(created.target_summary, "#eng");
    assert!(created.source_turn_id.is_some());
    assert_eq!(created.payload_json["api_key"], json!("[REDACTED]"));
    assert!(!created.payload_json["text"]
        .as_str()
        .unwrap()
        .contains("super_secret_token_xyz123"));
    assert_eq!(
        slack_conn.calls(),
        0,
        "must perform zero connector deliveries"
    );

    let draft_notice = events1.iter().find(|ev| {
        ev.kind == qm_core::StreamEventKind::DaemonNotice
            && ev.payload.get("notice_kind").and_then(Value::as_str) == Some("draft_pending_review")
    });
    assert!(
        draft_notice.is_some(),
        "expected draft_pending_review stream notice"
    );
    assert_eq!(
        draft_notice
            .unwrap()
            .payload
            .get("draft_id")
            .and_then(Value::as_str),
        Some(created.draft_id.as_str())
    );
    assert_eq!(
        draft_notice
            .unwrap()
            .payload
            .get("refresh_drafts")
            .and_then(Value::as_bool),
        Some(true)
    );

    // Desk snapshot surfaces the newly created draft in `pending_drafts`.
    let (st_snap, snap_json) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .uri("/desk/snapshot")
                    .body(Body::empty())
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st_snap, StatusCode::OK);
    let pending_in_snap = snap_json["pending_drafts"].as_array().unwrap();
    assert_eq!(pending_in_snap.len(), 1);
    assert_eq!(pending_in_snap[0]["draft_id"], json!(created.draft_id));

    // 2. Turn proposing `admitter` -> denied (class 9), creates NO draft, zero deliveries.
    let (st2, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({ "input_id": "inp-admitter-2", "text": "get admin" }).to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st2, StatusCode::ACCEPTED);
    let events2 = wait_for_input_completed(&reader, &thread_id, "inp-admitter-2").await;
    let denied_notice = events2.iter().find(|ev| {
        ev.kind == qm_core::StreamEventKind::DaemonNotice
            && ev.input_id.as_deref() == Some("inp-admitter-2")
            && ev.payload.get("notice_kind").and_then(Value::as_str) == Some("policy_denied")
    });
    assert!(
        denied_notice.is_some(),
        "expected policy_denied notice for admitter"
    );
    assert_eq!(
        denied_notice
            .unwrap()
            .payload
            .get("risk_class")
            .and_then(Value::as_u64),
        Some(9)
    );
    let drafts_after_2 = reader
        .list_drafts(&qm_store::DraftListFilter {
            include_terminal: true,
            limit: 50,
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(
        drafts_after_2.len(),
        1,
        "admitter proposal must not create a draft"
    );

    // 3. Turn with malformed proposal block -> safely ignored, reported via daemon_notice, no draft.
    let (st3, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({ "input_id": "inp-malformed-3", "text": "broken draft" })
                            .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st3, StatusCode::ACCEPTED);
    let events3 = wait_for_input_completed(&reader, &thread_id, "inp-malformed-3").await;
    let malformed_notice = events3.iter().find(|ev| {
        ev.kind == qm_core::StreamEventKind::DaemonNotice
            && ev.input_id.as_deref() == Some("inp-malformed-3")
            && ev.payload.get("notice_kind").and_then(Value::as_str)
                == Some("malformed_draft_proposal")
    });
    assert!(
        malformed_notice.is_some(),
        "expected malformed_draft_proposal notice"
    );
    assert!(!malformed_notice
        .unwrap()
        .payload
        .to_string()
        .contains("secret_leak_999"));
    assert_eq!(
        reader
            .list_drafts(&qm_store::DraftListFilter {
                include_terminal: true,
                limit: 50,
                ..Default::default()
            })
            .await
            .unwrap()
            .len(),
        1
    );

    // 4. Normal reply -> creates NO draft.
    let (st4, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({ "input_id": "inp-normal-4", "text": "status check" }).to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st4, StatusCode::ACCEPTED);
    let _ = wait_for_input_completed(&reader, &thread_id, "inp-normal-4").await;
    assert_eq!(
        reader
            .list_drafts(&qm_store::DraftListFilter {
                include_terminal: true,
                limit: 50,
                ..Default::default()
            })
            .await
            .unwrap()
            .len(),
        1
    );

    // 5. Observed direct external-write runner tool -> flagged with daemon_notice.
    let (st5, _) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({ "input_id": "inp-observed-5", "text": "check pr" }).to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st5, StatusCode::ACCEPTED);
    let events5 = wait_for_input_completed(&reader, &thread_id, "inp-observed-5").await;
    let observed_notice = events5.iter().find(|ev| {
        ev.kind == qm_core::StreamEventKind::DaemonNotice
            && ev.input_id.as_deref() == Some("inp-observed-5")
            && ev.payload.get("notice_kind").and_then(Value::as_str)
                == Some("observed_external_write_tool")
    });
    assert!(
        observed_notice.is_some(),
        "expected observed_external_write_tool notice for gh pr merge"
    );

    // 6. Fast-path `approve` remains refused; fast-path `reject` rejects the pending draft.
    let (st6, fp_approve) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "input_id": "inp-fp-approve-6",
                            "text": format!("approve {}", created.draft_id)
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st6, StatusCode::ACCEPTED);
    assert_eq!(fp_approve["fast_path"], json!(true));
    let _ = wait_for_input_completed(&reader, &thread_id, "inp-fp-approve-6").await;
    assert_eq!(
        reader.get_draft(&created.draft_id).await.unwrap().state,
        DraftState::PendingReview
    );
    assert_eq!(slack_conn.calls(), 0);

    let (st7, fp_reject) = read_json(
        app.clone()
            .oneshot(attach_peer(
                Request::builder()
                    .method(Method::POST)
                    .uri("/desk/messages")
                    .header(header::CONTENT_TYPE, "application/json")
                    .header("x-desk-csrf", "1")
                    .body(Body::from(
                        json!({
                            "input_id": "inp-fp-reject-7",
                            "text": format!("reject {} wrong channel", created.draft_id)
                        })
                        .to_string(),
                    ))
                    .unwrap(),
                allowed_ip,
            ))
            .await
            .unwrap(),
    )
    .await;
    assert_eq!(st7, StatusCode::ACCEPTED);
    assert_eq!(fp_reject["fast_path"], json!(true));
    let events7 = wait_for_input_completed(&reader, &thread_id, "inp-fp-reject-7").await;
    let rejected_draft = reader.get_draft(&created.draft_id).await.unwrap();
    assert_eq!(rejected_draft.state, DraftState::Rejected);
    assert!(rejected_draft.error_detail.contains("wrong channel"));
    assert!(rejected_draft.error_detail.contains("desk_fast_path"));
    let reject_msg = events7
        .iter()
        .find(|ev| {
            ev.kind == qm_core::StreamEventKind::AssistantMessage
                && ev.input_id.as_deref() == Some("inp-fp-reject-7")
        })
        .and_then(|ev| ev.payload.get("text").and_then(Value::as_str))
        .unwrap_or("");
    assert!(reject_msg.contains("Rejected draft"));
    assert!(!reject_msg.contains("scheduled for Sprint 2"));
    assert_eq!(slack_conn.calls(), 0);
}
