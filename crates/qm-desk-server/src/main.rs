//! `qm-desk`: Resident Axum HTTP/SSE/PWA + local Unix control socket server for
//! Quartermaster Desktop Assistant (Sprint 1).

use std::net::SocketAddr;
use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;

use axum::extract::Request;
use clap::Parser;
use qm_assistant::{
    AgyRunnerConfig, AgyStreamRunner, AssistantRunner, CommandHttpTransport, ConnectorRegistry,
    CronRoutineProbe, CurlWebPushTransport, DesktopNotifier, DraftExecutor, DryRunEmailAdapter,
    EmailAdapter, GhPrProbe, GhReleaseProbe, GhRunProbe, GitCandidateWorktreePreparer,
    GithubConnector, GithubConnectorConfig, GmailConnector, GmailQueryProbe, GwsEmailAdapter,
    GwsEmailConfig, HttpProbe, LinearConnector, LinearIssueProbe, McpMuxClient, McpMuxConfig,
    NotificationDispatcher, NotificationDispatcherConfig, NotionConnector,
    OrchestratorCandidateChatDispatcher, PiRpcRunner, PiRunnerConfig, ProbeRegistry,
    SlackConnector, SlackThreadProbe, TaskStateProbe, ToolPolicyInterceptor, TurnCoordinator,
    VapidKeyPair, WatchEngine, WatchEngineConfig, WebPushNotifier,
};
use qm_core::{RunnerKind, DEFAULT_DESK_BIND};
use qm_desk_server::{
    build_router, default_desk_socket_path, AppState, AuthConfig, LocalUnixPeer, PasskeyManager,
    UnixTailscaleWhois, WebAuthnConfig,
};
use qm_herdr::SocketHerdrBackend;
use qm_store::{
    default_config_path, load_config_from_path, resolve_worktree_root, ConnectConfig, Store,
    WriteStore,
};
use tokio::net::{TcpListener, UnixListener};

#[derive(Debug, Parser)]
#[command(
    name = "qm-desk",
    about = "Quartermaster Desk HTTP/SSE/PWA & local Unix control daemon",
    version
)]
struct Cli {
    /// TCP bind address (default: 127.0.0.1:8642 or [desk].bind)
    #[arg(long)]
    bind: Option<String>,

    /// Local Unix control socket path (default: $XDG_RUNTIME_DIR/quartermaster/desk.sock)
    #[arg(long)]
    socket: Option<PathBuf>,

    /// Coordinator model runner override (agy | pi)
    #[arg(long)]
    runner: Option<String>,

    /// Coordinator model override
    #[arg(long)]
    model: Option<String>,

    /// Optional config.toml path
    #[arg(long)]
    config: Option<PathBuf>,

    /// Trust X-Forwarded-For / Tailscale-User-Login headers from loopback reverse proxies (e.g. `tailscale serve`)
    #[arg(long)]
    trust_loopback_proxy_headers: bool,
}

#[tokio::main]
async fn main() -> ExitCode {
    let cli = Cli::parse();
    if let Err(err) = run(cli).await {
        eprintln!("qm-desk: {err}");
        return ExitCode::from(1);
    }
    ExitCode::SUCCESS
}

async fn run(cli: Cli) -> Result<(), Box<dyn std::error::Error>> {
    let cfg_path = match cli.config {
        Some(p) => p,
        None => default_config_path().unwrap_or_else(|_| PathBuf::from("config.toml")),
    };
    let qm_cfg = if cfg_path.exists() {
        load_config_from_path(&cfg_path)?
    } else {
        qm_core::QmConfig::default()
    };

    let mut asst_cfg = qm_cfg.assistant_config()?;
    if let Some(bind) = cli.bind.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        asst_cfg.bind_addr = bind.to_string();
    } else if asst_cfg.bind_addr.trim().is_empty() {
        asst_cfg.bind_addr = DEFAULT_DESK_BIND.to_string();
    }
    if let Some(r) = cli
        .runner
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        let parsed = RunnerKind::parse(r)?;
        if !parsed.is_model_runner() {
            return Err(format!("--runner must be agy or pi, got {parsed}").into());
        }
        asst_cfg.runner = parsed;
    }
    if let Some(m) = cli
        .model
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        asst_cfg.model = m.to_string();
    }
    if cli.trust_loopback_proxy_headers {
        asst_cfg.trust_loopback_proxy_headers = true;
    }

    let socket_path = cli
        .socket
        .or_else(|| {
            qm_cfg
                .desk
                .as_ref()
                .and_then(|d| d.socket_path.as_ref())
                .map(PathBuf::from)
        })
        .unwrap_or_else(default_desk_socket_path);

    let pg_cfg = ConnectConfig::from_env();
    let writer = WriteStore::connect(pg_cfg.clone()).await?;

    // Acquire the single-supervisor PostgreSQL session advisory lock BEFORE
    // starting TurnCoordinator so two qm-desk supervisors cannot run concurrently
    // against the same database.
    let Some(supervisor_lock) = writer.try_acquire_desk_supervisor_lock().await? else {
        return Err(format!(
            "supervisor lock conflict: another qm-desk supervisor already holds the session advisory lock on database {:?} ({})",
            pg_cfg.dbname, pg_cfg.host
        )
        .into());
    };

    let reader = Store::connect(pg_cfg).await?;

    let runner: Arc<dyn AssistantRunner> = match asst_cfg.runner {
        RunnerKind::Agy => Arc::new(AgyStreamRunner::new(AgyRunnerConfig {
            model: asst_cfg.model.clone(),
            ..Default::default()
        })),
        RunnerKind::Pi => Arc::new(PiRpcRunner::new(PiRunnerConfig {
            model: asst_cfg.model.clone(),
            ..Default::default()
        })),
        RunnerKind::FastPath => unreachable!("validated model runner"),
    };

    let policy_interceptor =
        ToolPolicyInterceptor::new(writer.clone(), asst_cfg.passkey_policy_config());
    let coordinator = TurnCoordinator::start_with_policy(
        writer.clone(),
        runner,
        asst_cfg.clone(),
        policy_interceptor,
    )
    .await?;
    match resolve_worktree_root(&qm_cfg) {
        Ok(worktree_root) => {
            let herdr = Arc::new(SocketHerdrBackend::from_env(qm_cfg.herdr_socket.as_deref()));
            let worktrees = Arc::new(GitCandidateWorktreePreparer);
            coordinator.set_candidate_dispatcher(Arc::new(
                OrchestratorCandidateChatDispatcher::new(
                    writer.clone(),
                    qm_cfg.clone(),
                    worktree_root,
                    herdr,
                    worktrees,
                ),
            ));
        }
        Err(err) => {
            eprintln!(
                "qm-desk: multi-candidate launcher disabled (could not resolve worktree root: {err})"
            );
        }
    }

    // Build strictly allowlisted connector registry (refusing `admitter` at construction and call time).
    let mut registry = ConnectorRegistry::new();
    let mut mcp_cfg = McpMuxConfig {
        base_url: asst_cfg.mcp_mux_url.clone(),
        ..Default::default()
    };
    if let Some(env_path) = &asst_cfg.mcp_mux_env_file {
        if let Ok(tok) = McpMuxConfig::load_token_from_env_file(&PathBuf::from(env_path)) {
            mcp_cfg.bearer_token = tok;
        }
    }
    let mcp_client = Arc::new(McpMuxClient::new(mcp_cfg)?);
    registry.register(Arc::new(SlackConnector::new(Arc::clone(&mcp_client))));
    registry.register(Arc::new(LinearConnector::new(Arc::clone(&mcp_client))));
    registry.register(Arc::new(NotionConnector::new(Arc::clone(&mcp_client))));
    registry.register(Arc::new(GithubConnector::new(GithubConnectorConfig {
        gh_bin: asst_cfg.gh_bin.clone(),
        ..Default::default()
    })));
    let email_adapter: Arc<dyn EmailAdapter> = if asst_cfg.email_adapter == "dry_run" {
        Arc::new(DryRunEmailAdapter)
    } else {
        Arc::new(GwsEmailAdapter::new(GwsEmailConfig {
            gws_bin: asst_cfg.gws_bin.clone(),
            ..Default::default()
        }))
    };
    registry.register(Arc::new(GmailConnector::new(email_adapter)));

    let draft_executor = Arc::new(DraftExecutor::new(writer.clone(), Arc::new(registry)));
    // Hard crash-recovery invariant I2: mark any in-flight `sending` drafts `send_uncertain`.
    let _ = draft_executor.recover_on_startup().await?;

    let passkeys = PasskeyManager::new(
        writer.clone(),
        WebAuthnConfig {
            rp_id: asst_cfg.webauthn_rp_id.clone(),
            rp_origin: asst_cfg.webauthn_rp_origin.clone(),
            passkey_policy: asst_cfg.passkey_policy_config(),
            ..Default::default()
        },
    )?;

    let verifier = Arc::new(UnixTailscaleWhois::new(asst_cfg.tailscaled_socket.clone()));
    let auth = Arc::new(
        AuthConfig::tailscale(verifier, asst_cfg.allowed_devices.clone())
            .with_trust_loopback_proxy_headers(asst_cfg.trust_loopback_proxy_headers),
    );
    let herdr_socket_path = qm_cfg.herdr_socket.as_deref().map(PathBuf::from);

    // Build Sprint 3 read-only probe registry (reusing allowlisted mcp-mux client; admitter refused).
    let mut probes = ProbeRegistry::new();
    probes.register(Arc::new(GhPrProbe::new(asst_cfg.gh_bin.clone())));
    probes.register(Arc::new(GhRunProbe::new(asst_cfg.gh_bin.clone())));
    probes.register(Arc::new(GhReleaseProbe::new(asst_cfg.gh_bin.clone())));
    probes.register(Arc::new(SlackThreadProbe::new(Arc::clone(&mcp_client))));
    probes.register(Arc::new(LinearIssueProbe::new(Arc::clone(&mcp_client))));
    probes.register(Arc::new(GmailQueryProbe::new(asst_cfg.gws_bin.clone())));
    probes.register(Arc::new(HttpProbe::new(Arc::new(
        CommandHttpTransport::default(),
    ))));
    probes.register(Arc::new(TaskStateProbe::new(writer.clone())));
    probes.register(Arc::new(CronRoutineProbe));

    // Build coalesced desktop + Web Push notifier.
    let vapid_subject = asst_cfg
        .vapid_subject
        .clone()
        .unwrap_or_else(|| format!("mailto:desk@{}", asst_cfg.webauthn_rp_id));
    let vapid = asst_cfg
        .vapid_private_key_file
        .as_deref()
        .and_then(|p| VapidKeyPair::from_pem_file(&PathBuf::from(p), vapid_subject.clone()).ok());
    let desktop_notifier = DesktopNotifier::new(
        asst_cfg.notify_send_bin.clone(),
        asst_cfg.webauthn_rp_origin.clone(),
    );
    let web_push_notifier = WebPushNotifier::new(vapid, Arc::new(CurlWebPushTransport::default()));
    let notifier = Arc::new(NotificationDispatcher::new(
        writer.clone(),
        desktop_notifier,
        web_push_notifier,
        NotificationDispatcherConfig {
            cooldown_secs: asst_cfg.notify_cooldown_secs,
            quiet_hours: asst_cfg.quiet_hours.clone(),
            ..Default::default()
        },
    ));

    // Build & spawn unified Watch/Routine/Ingress control loop under the single-supervisor lock.
    let watch_engine = Arc::new(WatchEngine::new(
        writer.clone(),
        Arc::new(probes),
        Arc::clone(&notifier),
        Arc::clone(&coordinator),
        WatchEngineConfig {
            concurrency: asst_cfg.watch_concurrency,
            probe_timeout: std::time::Duration::from_secs(asst_cfg.watch_probe_timeout_secs),
            ..Default::default()
        },
    ));
    let (watch_control, watch_control_rx) = WatchEngine::control_channel();
    let (watch_shutdown_tx, watch_shutdown_rx) = tokio::sync::watch::channel(false);
    let watch_loop_handle = {
        let engine = Arc::clone(&watch_engine);
        tokio::spawn(async move {
            engine.run_loop(watch_control_rx, watch_shutdown_rx).await;
        })
    };

    let app = build_router(AppState {
        coordinator,
        draft_executor,
        passkeys,
        watch_engine: Some(watch_engine),
        watch_control: Some(watch_control),
        notifier: Some(notifier),
        host_resolver: None,
        reader,
        writer,
        auth,
        herdr_socket_path,
    });

    // Bind TCP listener.
    let bind_addr: SocketAddr = asst_cfg.bind_addr.parse()?;
    let tcp_listener = TcpListener::bind(bind_addr).await?;

    // Bind mode-0600 local Unix control socket for `quartermaster-rs desk ...`.
    if let Some(parent) = socket_path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    if socket_path.exists() {
        let _ = std::fs::remove_file(&socket_path);
    }
    let unix_listener = UnixListener::bind(&socket_path)?;
    std::fs::set_permissions(&socket_path, std::fs::Permissions::from_mode(0o600))?;

    eprintln!(
        "qm-desk listening on http://{} and unix://{}",
        bind_addr,
        socket_path.display()
    );

    // Spawn Unix control socket server injecting LocalUnixPeer into every request.
    let unix_app = app
        .clone()
        .layer(axum::middleware::from_fn(inject_local_unix_peer));
    let unix_handle = tokio::spawn(async move {
        let _ = axum::serve(unix_listener, unix_app).await;
    });

    // Run TCP Axum server with graceful shutdown on SIGINT / SIGTERM.
    let tcp_res = axum::serve(
        tcp_listener,
        app.into_make_service_with_connect_info::<SocketAddr>(),
    )
    .with_graceful_shutdown(shutdown_signal())
    .await;

    let _ = watch_shutdown_tx.send(true);
    let _ = watch_loop_handle.await;
    unix_handle.abort();
    let _ = std::fs::remove_file(&socket_path);
    supervisor_lock.release().await;

    tcp_res?;
    Ok(())
}

async fn inject_local_unix_peer(
    mut req: Request,
    next: axum::middleware::Next,
) -> axum::response::Response {
    req.extensions_mut().insert(LocalUnixPeer);
    next.run(req).await
}

async fn shutdown_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };
    #[cfg(unix)]
    let terminate = async {
        if let Ok(mut sig) =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
        {
            sig.recv().await;
        }
    };
    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        _ = ctrl_c => {},
        _ = terminate => {},
    }
}
