//! Coalesced notification dispatcher (Loop 3):
//! - [`DesktopNotifier`] via `notify-send` behind [`CommandRunner`] (mocked in tests)
//! - [`WebPushNotifier`] implementing RFC 8292 (VAPID ES256 JWT) + RFC 8291
//!   (`aes128gcm` ECDH P-256 + HKDF-SHA256 + AES-128-GCM) behind [`WebPushTransport`]
//! - [`NotificationDispatcher`] enforcing quiet hours (Invariant I6), 60s cooldown
//!   batching (up to 5 items + `+N more`), dedupe supersession, max 3 safe retries,
//!   and never blindly retrying `Unknown` delivery outcomes.
//!
//! Security: VAPID private keys live inside [`ZeroizedSecret`], never logged or
//! passed in process argv, and subscription keys (`p256dh`, `auth_secret`) are
//! never emitted in logs or API responses.

use std::fmt;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use aes_gcm::aead::Aead;
use aes_gcm::{Aes128Gcm, KeyInit};
use async_trait::async_trait;
use base64::Engine as _;
use hkdf::Hkdf;
use p256::ecdh::diffie_hellman;
use p256::ecdsa::signature::Signer;
use p256::ecdsa::{Signature, SigningKey};
use p256::elliptic_curve::sec1::ToSec1Point;
use p256::pkcs8::DecodePrivateKey;
use p256::{PublicKey, SecretKey};
use qm_core::{
    coalesce_notification_batch, truncate_to_micros, Clock, CoalescedNotificationBatch,
    NotificationCategory, NotificationCommand, NotificationEpisode, NotificationState,
    NotificationUrgency, PushSubscriptionRecord, QuietHoursConfig, SystemClock,
    DEFAULT_NOTIFY_COOLDOWN_SECS, MAX_COALESCED_NOTIFY_ITEMS,
};
use qm_store::{EnqueueNotificationInput, StoreError, WriteStore};
use serde_json::json;
use sha2::Sha256;
use tokio::sync::Mutex;
use url::Url;

use crate::connectors::{CommandRunner, TokioCommandRunner, ZeroizedSecret};
use crate::probes::{validate_public_url, HostResolver, SystemHostResolver};
use crate::runner::redact_secrets;

const B64URL: base64::engine::GeneralPurpose = base64::engine::general_purpose::URL_SAFE_NO_PAD;
const NOTIFY_SEND_TIMEOUT: Duration = Duration::from_secs(10);
const WEB_PUSH_TIMEOUT: Duration = Duration::from_secs(15);

/// Outcome of delivering a notification batch to one transport (desktop or Web Push).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DeliveryOutcome {
    /// Confirmed delivered / accepted by D-Bus or Web Push service.
    Submitted,
    /// Definite pre-delivery failure (invalid args, 4xx, dead subscription) — safe to retry up to cap.
    Failed { reason: String },
    /// Ambiguous outcome (timeout after send, 5xx, broken pipe) — NOT blindly retried.
    Unknown { reason: String },
}

// ---------------------------------------------------------------------------
// DesktopNotifier (`notify-send` behind CommandRunner)
// ---------------------------------------------------------------------------

/// Sends desktop notifications via `notify-send` through an injectable [`CommandRunner`].
#[derive(Clone)]
pub struct DesktopNotifier {
    notify_send_bin: String,
    desk_base_url: String,
    enabled: bool,
    runner: Arc<dyn CommandRunner>,
}

impl DesktopNotifier {
    pub fn new(notify_send_bin: impl Into<String>, desk_base_url: impl Into<String>) -> Self {
        Self::with_runner(notify_send_bin, desk_base_url, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(
        notify_send_bin: impl Into<String>,
        desk_base_url: impl Into<String>,
        runner: Arc<dyn CommandRunner>,
    ) -> Self {
        Self {
            notify_send_bin: notify_send_bin.into(),
            desk_base_url: desk_base_url.into(),
            enabled: true,
            runner,
        }
    }

    pub fn disabled() -> Self {
        Self {
            notify_send_bin: "notify-send".into(),
            desk_base_url: String::new(),
            enabled: false,
            runner: Arc::new(TokioCommandRunner),
        }
    }

    pub fn is_enabled(&self) -> bool {
        self.enabled
    }

    pub async fn send_batch(&self, batch: &CoalescedNotificationBatch) -> DeliveryOutcome {
        if !self.enabled {
            return DeliveryOutcome::Submitted;
        }
        let urgency = match batch.urgency {
            NotificationUrgency::Critical => "critical",
            NotificationUrgency::Normal => "normal",
            NotificationUrgency::Low => "low",
        };
        let mut full_body = redact_secrets(&batch.body);
        if !self.desk_base_url.trim().is_empty() {
            let url = format!(
                "{}{}",
                self.desk_base_url.trim_end_matches('/'),
                batch.click_path
            );
            if !full_body.is_empty() {
                full_body.push('\n');
            }
            full_body.push_str(&url);
        }
        let title = redact_secrets(&batch.title);
        let argv = vec![
            "-a".into(),
            "Quartermaster Desk".into(),
            "-u".into(),
            urgency.into(),
            title,
            full_body,
        ];

        match self
            .runner
            .run(&self.notify_send_bin, &argv, NOTIFY_SEND_TIMEOUT)
            .await
        {
            Ok(out) if !out.timed_out && out.status_code == 0 => DeliveryOutcome::Submitted,
            Ok(out) if out.timed_out => DeliveryOutcome::Unknown {
                reason: "notify-send timed out".into(),
            },
            Ok(out) => DeliveryOutcome::Failed {
                reason: format!(
                    "notify-send exited {}: {}",
                    out.status_code,
                    redact_secrets(out.stderr.trim())
                ),
            },
            Err(e) => DeliveryOutcome::Failed {
                reason: redact_secrets(&e),
            },
        }
    }
}

// ---------------------------------------------------------------------------
// W3C Web Push (RFC 8292 VAPID ES256 + RFC 8291 aes128gcm)
// ---------------------------------------------------------------------------

/// VAPID P-256 keypair with zeroized private key material.
#[derive(Clone)]
pub struct VapidKeyPair {
    private_key_bytes: ZeroizedSecret,
    /// Uncompressed 65-byte SEC1 P-256 public key encoded as base64url (no pad),
    /// passed directly to browser `PushManager.subscribe({ applicationServerKey })`.
    pub public_key_b64url: String,
    pub subject: String,
}

impl fmt::Debug for VapidKeyPair {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("VapidKeyPair")
            .field("public_key_b64url", &self.public_key_b64url)
            .field("subject", &self.subject)
            .field("private_key", &"[REDACTED]")
            .finish()
    }
}

impl VapidKeyPair {
    /// Generates an ephemeral P-256 VAPID keypair (useful for tests and dev).
    pub fn generate_ephemeral(subject: impl Into<String>) -> Result<Self, String> {
        let mut raw = [0u8; 32];
        getrandom::fill(&mut raw).map_err(|e| format!("randomness failed: {e}"))?;
        let sk = SecretKey::from_slice(&raw).map_err(|e| format!("invalid P-256 scalar: {e}"))?;
        Self::from_secret_key(&sk, subject)
    }

    /// Loads a P-256 VAPID private key from a PKCS#8 PEM file (or raw 32-byte base64url scalar).
    pub fn from_pem_file(path: &Path, subject: impl Into<String>) -> Result<Self, String> {
        let content = std::fs::read_to_string(path)
            .map_err(|e| format!("read VAPID key {}: {e}", path.display()))?;
        let trimmed = content.trim();
        let sk = if trimmed.starts_with("-----BEGIN") {
            SecretKey::from_pkcs8_pem(trimmed)
                .map_err(|e| format!("parse VAPID PKCS#8 PEM: {e}"))?
        } else {
            let bytes = B64URL
                .decode(trimmed)
                .map_err(|e| format!("decode VAPID base64url key: {e}"))?;
            SecretKey::from_slice(&bytes).map_err(|e| format!("parse VAPID scalar: {e}"))?
        };
        Self::from_secret_key(&sk, subject)
    }

    fn from_secret_key(sk: &SecretKey, subject: impl Into<String>) -> Result<Self, String> {
        let scalar_b64 = B64URL.encode(sk.to_bytes());
        let pub_bytes = sk.public_key().to_sec1_point(false);
        let public_key_b64url = B64URL.encode(pub_bytes.as_bytes());
        Ok(Self {
            private_key_bytes: ZeroizedSecret::new(scalar_b64),
            public_key_b64url,
            subject: subject.into(),
        })
    }

    fn signing_key(&self) -> Result<SigningKey, String> {
        let raw = B64URL
            .decode(self.private_key_bytes.expose())
            .map_err(|e| format!("decode private key: {e}"))?;
        SigningKey::from_slice(&raw).map_err(|e| format!("load signing key: {e}"))
    }

    /// Builds an RFC 8292 `Authorization: vapid t=<jwt>, k=<public_key>` header
    /// scoped to `endpoint`'s origin (`aud`) and expiring at `now + ttl_secs`.
    pub fn build_vapid_authorization(
        &self,
        endpoint: &str,
        now: SystemTime,
        ttl_secs: u64,
    ) -> Result<String, String> {
        let url = Url::parse(endpoint).map_err(|e| format!("invalid push endpoint URL: {e}"))?;
        let scheme = url.scheme();
        let host = url
            .host_str()
            .ok_or_else(|| "push endpoint missing host".to_string())?;
        let aud = match url.port() {
            Some(p) => format!("{scheme}://{host}:{p}"),
            None => format!("{scheme}://{host}"),
        };
        let now_secs = now.duration_since(UNIX_EPOCH).unwrap_or_default().as_secs();
        let exp = now_secs + ttl_secs.clamp(60, 12 * 3600);

        let header = B64URL.encode(r#"{"typ":"JWT","alg":"ES256"}"#);
        let claims = json!({
            "aud": aud,
            "exp": exp,
            "sub": self.subject,
        });
        let payload = B64URL.encode(serde_json::to_vec(&claims).map_err(|e| e.to_string())?);
        let signing_input = format!("{header}.{payload}");
        let sk = self.signing_key()?;
        let sig: Signature = sk.sign(signing_input.as_bytes());
        let sig_b64 = B64URL.encode(sig.to_bytes());
        Ok(format!(
            "vapid t={signing_input}.{sig_b64}, k={}",
            self.public_key_b64url
        ))
    }
}

/// Encrypts `plaintext` for a W3C Web Push subscriber using RFC 8291 (`aes128gcm`).
/// Returns the raw encrypted HTTP request body (salt[16] || rs[4] || idlen[1] || as_pub[65] || ciphertext).
pub fn encrypt_web_push_aes128gcm(
    plaintext: &[u8],
    ua_p256dh_b64url: &str,
    auth_secret_b64url: &str,
) -> Result<Vec<u8>, String> {
    let ua_pub_bytes = B64URL
        .decode(ua_p256dh_b64url.trim())
        .map_err(|e| format!("decode p256dh: {e}"))?;
    let auth_secret = B64URL
        .decode(auth_secret_b64url.trim())
        .map_err(|e| format!("decode auth_secret: {e}"))?;
    if auth_secret.len() != 16 {
        return Err(format!(
            "auth_secret must be 16 bytes, got {}",
            auth_secret.len()
        ));
    }

    let ua_public = PublicKey::from_sec1_bytes(&ua_pub_bytes)
        .map_err(|e| format!("invalid subscriber P-256 public key: {e}"))?;

    let mut eph_bytes = [0u8; 32];
    getrandom::fill(&mut eph_bytes).map_err(|e| format!("rng failed: {e}"))?;
    let eph_sk =
        SecretKey::from_slice(&eph_bytes).map_err(|e| format!("ephemeral scalar failed: {e}"))?;
    let eph_pub_bytes = eph_sk.public_key().to_sec1_point(false);
    let as_pub = eph_pub_bytes.as_bytes();
    let shared = diffie_hellman(eph_sk.to_nonzero_scalar(), ua_public.as_affine());

    let mut salt = [0u8; 16];
    getrandom::fill(&mut salt).map_err(|e| format!("salt rng failed: {e}"))?;

    // RFC 8291 Section 3.3:
    // PRK_key = HKDF-Extract(salt=auth_secret, IKM=ecdh_secret)
    // key_info = "WebPush: info\0" || ua_public || as_public
    // IKM = HKDF-Expand(PRK_key, key_info, 32)
    let hk_auth = Hkdf::<Sha256>::new(Some(&auth_secret), shared.raw_secret_bytes().as_slice());
    let mut key_info = Vec::with_capacity(14 + ua_pub_bytes.len() + as_pub.len());
    key_info.extend_from_slice(b"WebPush: info\x00");
    key_info.extend_from_slice(&ua_pub_bytes);
    key_info.extend_from_slice(as_pub);
    let mut ikm = [0u8; 32];
    hk_auth
        .expand(&key_info, &mut ikm)
        .map_err(|e| format!("hkdf ikm: {e}"))?;

    // RFC 8188 Section 2.2:
    // PRK = HKDF-Extract(salt=salt, IKM=ikm)
    // CEK = HKDF-Expand(PRK, "Content-Encoding: aes128gcm\0", 16)
    // NONCE = HKDF-Expand(PRK, "Content-Encoding: nonce\0", 12)
    let hk_content = Hkdf::<Sha256>::new(Some(&salt), &ikm);
    let mut cek = [0u8; 16];
    hk_content
        .expand(b"Content-Encoding: aes128gcm\x00", &mut cek)
        .map_err(|e| format!("hkdf cek: {e}"))?;
    let mut nonce_bytes = [0u8; 12];
    hk_content
        .expand(b"Content-Encoding: nonce\x00", &mut nonce_bytes)
        .map_err(|e| format!("hkdf nonce: {e}"))?;

    let mut padded = Vec::with_capacity(plaintext.len() + 1);
    padded.extend_from_slice(plaintext);
    padded.push(0x02); // final record delimiter per RFC 8188

    let cipher = Aes128Gcm::new(&cek.into());
    let ciphertext = cipher
        .encrypt(&nonce_bytes.into(), padded.as_slice())
        .map_err(|e| format!("aes128gcm encrypt: {e}"))?;

    let rs: u32 = 4096;
    let mut out = Vec::with_capacity(16 + 4 + 1 + as_pub.len() + ciphertext.len());
    out.extend_from_slice(&salt);
    out.extend_from_slice(&rs.to_be_bytes());
    out.push(as_pub.len() as u8);
    out.extend_from_slice(as_pub);
    out.extend_from_slice(&ciphertext);
    Ok(out)
}

/// Prepared Web Push HTTP request delivered to a [`WebPushTransport`].
#[derive(Clone)]
pub struct PreparedWebPushRequest {
    pub endpoint: String,
    pub authorization_header: String,
    pub ttl_secs: u64,
    pub urgency: String,
    pub encrypted_body: Vec<u8>,
}

impl fmt::Debug for PreparedWebPushRequest {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PreparedWebPushRequest")
            .field("endpoint", &self.endpoint)
            .field("authorization_header", &"[REDACTED]")
            .field("ttl_secs", &self.ttl_secs)
            .field("urgency", &self.urgency)
            .field("encrypted_body_len", &self.encrypted_body.len())
            .finish()
    }
}

/// Transport abstraction for Web Push HTTP POST delivery (mocked in all tests).
#[async_trait]
pub trait WebPushTransport: Send + Sync {
    async fn send_push(&self, req: &PreparedWebPushRequest) -> DeliveryOutcome;
}

/// Production Web Push transport invoking `curl` with headers passed via stdin
/// (`-K -`) so VAPID JWTs never appear in process command lines, and validating
/// the push endpoint against SSRF rules (HTTPS only, public IPs only, no redirects).
#[derive(Clone)]
pub struct CurlWebPushTransport {
    curl_bin: String,
    resolver: Arc<dyn HostResolver>,
}

impl Default for CurlWebPushTransport {
    fn default() -> Self {
        Self::with_resolver("curl", Arc::new(SystemHostResolver))
    }
}

impl CurlWebPushTransport {
    pub fn with_resolver(curl_bin: impl Into<String>, resolver: Arc<dyn HostResolver>) -> Self {
        Self {
            curl_bin: curl_bin.into(),
            resolver,
        }
    }
}

#[async_trait]
impl WebPushTransport for CurlWebPushTransport {
    async fn send_push(&self, req: &PreparedWebPushRequest) -> DeliveryOutcome {
        use tokio::io::AsyncWriteExt;
        use tokio::process::Command;

        let validated = match validate_public_url(&req.endpoint, true, self.resolver.as_ref()).await
        {
            Ok(v) => v,
            Err(reason) => return DeliveryOutcome::Failed { reason },
        };

        let tmp_path = std::env::temp_dir().join(format!(
            "qm-webpush-{}-{}.bin",
            std::process::id(),
            hex::encode(req.encrypted_body.get(..8).unwrap_or(&[0u8; 8]))
        ));
        if let Err(e) = std::fs::write(&tmp_path, &req.encrypted_body) {
            return DeliveryOutcome::Failed {
                reason: format!("write temp push body: {e}"),
            };
        }

        let max_time = WEB_PUSH_TIMEOUT.as_secs().to_string();
        let data_arg = format!("@{}", tmp_path.display());
        let mut args = vec![
            "-sS".to_string(),
            "--proto".to_string(),
            "=https".to_string(),
            "--max-redirs".to_string(),
            "0".to_string(),
            "--max-time".to_string(),
            max_time,
        ];
        if let Some(resolve_arg) = validated.curl_resolve_arg() {
            args.push("--resolve".to_string());
            args.push(resolve_arg);
        }
        args.extend([
            "-K".to_string(),
            "-".to_string(),
            "-X".to_string(),
            "POST".to_string(),
            "--data-binary".to_string(),
            data_arg,
            "-w".to_string(),
            "\n%{http_code}".to_string(),
            "--".to_string(),
            validated.url.to_string(),
        ]);

        let mut child = match Command::new(&self.curl_bin)
            .args(&args)
            .stdin(std::process::Stdio::piped())
            .stdout(std::process::Stdio::piped())
            .stderr(std::process::Stdio::piped())
            .kill_on_drop(true)
            .spawn()
        {
            Ok(c) => c,
            Err(e) => {
                let _ = std::fs::remove_file(&tmp_path);
                return DeliveryOutcome::Failed {
                    reason: format!("spawn curl: {e}"),
                };
            }
        };

        if let Some(mut stdin) = child.stdin.take() {
            let cfg = format!(
                "header = \"Authorization: {}\"\n\
                 header = \"Content-Encoding: aes128gcm\"\n\
                 header = \"Content-Type: application/octet-stream\"\n\
                 header = \"TTL: {}\"\n\
                 header = \"Urgency: {}\"\n",
                req.authorization_header, req.ttl_secs, req.urgency
            );
            let _ = stdin.write_all(cfg.as_bytes()).await;
            let _ = stdin.shutdown().await;
        }

        let outcome = match tokio::time::timeout(WEB_PUSH_TIMEOUT, child.wait_with_output()).await {
            Ok(Ok(out)) => {
                let stdout = String::from_utf8_lossy(&out.stdout);
                let status_code = stdout
                    .lines()
                    .last()
                    .and_then(|l| l.trim().parse::<u16>().ok())
                    .unwrap_or(0);
                if out.status.success() && (200..300).contains(&status_code) {
                    DeliveryOutcome::Submitted
                } else if (400..500).contains(&status_code) {
                    DeliveryOutcome::Failed {
                        reason: format!("web push rejected with HTTP {status_code}"),
                    }
                } else {
                    DeliveryOutcome::Unknown {
                        reason: format!("web push ambiguous HTTP {status_code}"),
                    }
                }
            }
            Ok(Err(e)) => DeliveryOutcome::Unknown {
                reason: format!("wait curl: {e}"),
            },
            Err(_) => DeliveryOutcome::Unknown {
                reason: "web push timed out after send".into(),
            },
        };
        let _ = std::fs::remove_file(&tmp_path);
        outcome
    }
}

/// Web Push notifier signing VAPID JWTs and encrypting payloads per RFC 8291/8292.
#[derive(Clone)]
pub struct WebPushNotifier {
    vapid: Option<VapidKeyPair>,
    transport: Arc<dyn WebPushTransport>,
}

impl WebPushNotifier {
    pub fn new(vapid: Option<VapidKeyPair>, transport: Arc<dyn WebPushTransport>) -> Self {
        Self { vapid, transport }
    }

    pub fn vapid_public_key(&self) -> Option<&str> {
        self.vapid.as_ref().map(|v| v.public_key_b64url.as_str())
    }

    pub async fn send_batch_to_subscription(
        &self,
        sub: &PushSubscriptionRecord,
        batch: &CoalescedNotificationBatch,
        now: SystemTime,
    ) -> DeliveryOutcome {
        let Some(ref vapid) = self.vapid else {
            return DeliveryOutcome::Failed {
                reason: "VAPID keypair not configured".into(),
            };
        };
        let payload = json!({
            "title": redact_secrets(&batch.title),
            "body": redact_secrets(&batch.body),
            "click_path": batch.click_path,
            "urgency": batch.urgency.as_str(),
            "count": batch.item_count,
        });
        let plaintext = match serde_json::to_vec(&payload) {
            Ok(v) => v,
            Err(e) => {
                return DeliveryOutcome::Failed {
                    reason: format!("serialize push payload: {e}"),
                };
            }
        };
        let encrypted_body =
            match encrypt_web_push_aes128gcm(&plaintext, &sub.p256dh, &sub.auth_secret) {
                Ok(b) => b,
                Err(e) => {
                    return DeliveryOutcome::Failed {
                        reason: format!("encrypt web push: {e}"),
                    };
                }
            };
        let authorization_header = match vapid.build_vapid_authorization(&sub.endpoint, now, 3600) {
            Ok(h) => h,
            Err(e) => {
                return DeliveryOutcome::Failed {
                    reason: format!("sign VAPID JWT: {e}"),
                };
            }
        };
        let urgency = match batch.urgency {
            NotificationUrgency::Critical => "high",
            NotificationUrgency::Normal => "normal",
            NotificationUrgency::Low => "low",
        };
        let req = PreparedWebPushRequest {
            endpoint: sub.endpoint.clone(),
            authorization_header,
            ttl_secs: 3600,
            urgency: urgency.to_string(),
            encrypted_body,
        };
        self.transport.send_push(&req).await
    }
}

// ---------------------------------------------------------------------------
// Coalesced NotificationDispatcher (Loop 3)
// ---------------------------------------------------------------------------

/// Configuration for [`NotificationDispatcher`].
#[derive(Debug, Clone)]
pub struct NotificationDispatcherConfig {
    pub cooldown_secs: u64,
    pub quiet_hours: Option<QuietHoursConfig>,
    pub max_coalesced_items: usize,
}

impl Default for NotificationDispatcherConfig {
    fn default() -> Self {
        Self {
            cooldown_secs: DEFAULT_NOTIFY_COOLDOWN_SECS,
            quiet_hours: None,
            max_coalesced_items: MAX_COALESCED_NOTIFY_ITEMS,
        }
    }
}

/// Summary returned by [`NotificationDispatcher::flush_due`].
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct NotifyFlushReport {
    pub released_quiet: usize,
    pub batched_episodes: usize,
    pub submitted: usize,
    pub failed: usize,
    pub unknown: usize,
    pub held_cooldown: bool,
}

/// Coalesced notification dispatcher unifying desktop (`notify-send`) and Web Push
/// delivery with quiet hours, 60s cooldown batching, supersession, and safe retries.
pub struct NotificationDispatcher {
    store: WriteStore,
    desktop: DesktopNotifier,
    web_push: WebPushNotifier,
    config: NotificationDispatcherConfig,
    clock: Arc<dyn Clock>,
    last_dispatch_at: Mutex<Option<SystemTime>>,
}

impl NotificationDispatcher {
    pub fn new(
        store: WriteStore,
        desktop: DesktopNotifier,
        web_push: WebPushNotifier,
        config: NotificationDispatcherConfig,
    ) -> Self {
        Self::with_clock(store, desktop, web_push, config, Arc::new(SystemClock))
    }

    pub fn with_clock(
        store: WriteStore,
        desktop: DesktopNotifier,
        web_push: WebPushNotifier,
        config: NotificationDispatcherConfig,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            store,
            desktop,
            web_push,
            config,
            clock,
            last_dispatch_at: Mutex::new(None),
        }
    }

    pub fn vapid_public_key(&self) -> Option<&str> {
        self.web_push.vapid_public_key()
    }

    pub fn quiet_hours(&self) -> Option<&QuietHoursConfig> {
        self.config.quiet_hours.as_ref()
    }

    /// Crash-recovery hook on startup: transitions any orphaned `attempting`
    /// episodes to `unknown` so ambiguous prior deliveries are never blindly retried.
    pub async fn recover_on_startup(&self) -> Result<u64, StoreError> {
        self.store
            .recover_attempting_notifications(self.clock.now())
            .await
    }

    /// Detects and enqueues a new episode (superseding any prior active episode
    /// with the same `dedupe_key` and automatically holding if in quiet hours).
    #[allow(clippy::too_many_arguments)]
    pub async fn enqueue(
        &self,
        dedupe_key: impl Into<String>,
        category: NotificationCategory,
        urgency: NotificationUrgency,
        title: impl Into<String>,
        body: impl Into<String>,
        click_path: impl Into<String>,
        source_event_id: Option<String>,
    ) -> Result<NotificationEpisode, StoreError> {
        let res = self
            .store
            .enqueue_notification(&EnqueueNotificationInput {
                dedupe_key: dedupe_key.into(),
                category,
                urgency,
                title: redact_secrets(&title.into()),
                body: redact_secrets(&body.into()),
                click_path: click_path.into(),
                source_event_id,
                quiet_hours: self.config.quiet_hours.clone(),
                actor: "notifier".into(),
                now: Some(self.clock.now()),
            })
            .await?;
        Ok(res.episode)
    }

    /// Cancels an active or `held_quiet` episode when its underlying item resolves
    /// so resolved episodes never fire at quiet-hours end (Invariant I6).
    pub async fn cancel_resolved(
        &self,
        dedupe_key: &str,
    ) -> Result<Option<NotificationEpisode>, StoreError> {
        self.store
            .cancel_notification_by_dedupe_key(dedupe_key, "notifier", Some(self.clock.now()))
            .await
    }

    /// Enqueues and immediately dispatches a synthetic test notification
    /// (bypassing cooldown; still respecting configured transports/mocks).
    pub async fn dispatch_test(
        &self,
        title: &str,
        body: &str,
    ) -> Result<NotificationEpisode, StoreError> {
        let now = self.clock.now();
        let unique_key = format!(
            "test:{}",
            now.duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_micros()
        );
        let res = self
            .store
            .enqueue_notification(&EnqueueNotificationInput {
                dedupe_key: unique_key,
                category: NotificationCategory::Watch,
                urgency: NotificationUrgency::Normal,
                title: redact_secrets(title),
                body: redact_secrets(body),
                click_path: "/desk".into(),
                source_event_id: None,
                quiet_hours: None, // explicit operator test bypasses quiet hours
                actor: "operator_test".into(),
                now: Some(now),
            })
            .await?;

        let attempting = self
            .store
            .begin_notification_attempts(std::slice::from_ref(&res.episode.episode_id), None, now)
            .await?;
        if let Some(ep) = attempting.first() {
            if let Some(batch) = coalesce_notification_batch(
                std::slice::from_ref(ep),
                self.config.max_coalesced_items,
            ) {
                let outcome = self.deliver_batch(&batch, now).await;
                let cmd = outcome_to_command(&outcome, ep.attempts);
                return self
                    .store
                    .complete_notification_attempt(&ep.episode_id, cmd, "operator_test", Some(now))
                    .await;
            }
        }
        Ok(res.episode)
    }

    /// Releases any `held_quiet` episodes whose quiet hours ended, respects
    /// cooldown batching, and dispatches one coalesced batch across desktop + Web Push.
    pub async fn flush_due(&self, now: SystemTime) -> Result<NotifyFlushReport, StoreError> {
        let now = truncate_to_micros(now);
        let mut report = NotifyFlushReport::default();

        // 1. If currently in quiet hours, never fire anything (Invariant I6),
        //    and move any due episodes to `held_quiet` until quiet-hours end so
        //    no past deadline spins the scheduler loop.
        if let Some(ref qh) = self.config.quiet_hours {
            if qh.contains(now) {
                let end = truncate_to_micros(qh.next_window_end(now));
                let _ = self
                    .store
                    .hold_due_notifications_for_quiet_hours(end, now)
                    .await?;
                return Ok(report);
            }
        }

        // 2. Release episodes whose quiet-hours hold has elapsed.
        let released = self.store.release_due_quiet_notifications(now).await?;
        report.released_quiet = released.len();

        // 3. Collect all due episodes (`detected` or retryable `failed`).
        let due = self.store.list_due_notifications(now, 100).await?;
        if due.is_empty() {
            return Ok(report);
        }

        // 4. Enforce 60s coalescing cooldown unless a Critical episode is present.
        //    Defer held episodes' `next_retry_at` to `last_dispatch_at + cooldown`
        //    so `upcoming_reconcile_deadlines` sleeps until cooldown end instead of
        //    spinning at 50ms.
        let has_critical = due
            .iter()
            .any(|e| e.urgency == NotificationUrgency::Critical);
        if !has_critical && self.config.cooldown_secs > 0 {
            let last = *self.last_dispatch_at.lock().await;
            if let Some(prev) = last {
                let cooldown_end =
                    truncate_to_micros(prev) + Duration::from_secs(self.config.cooldown_secs);
                if now < cooldown_end {
                    let _ = self
                        .store
                        .defer_notifications_for_cooldown(cooldown_end, now)
                        .await?;
                    report.held_cooldown = true;
                    return Ok(report);
                }
            }
        }

        let ids: Vec<String> = due.iter().map(|e| e.episode_id.clone()).collect();
        let attempting = self
            .store
            .begin_notification_attempts(&ids, self.config.quiet_hours.as_ref(), now)
            .await?;
        if attempting.is_empty() {
            return Ok(report);
        }
        report.batched_episodes = attempting.len();

        let Some(batch) = coalesce_notification_batch(&attempting, self.config.max_coalesced_items)
        else {
            return Ok(report);
        };

        let outcome = self.deliver_batch(&batch, now).await;
        if matches!(outcome, DeliveryOutcome::Submitted) {
            *self.last_dispatch_at.lock().await = Some(now);
        }

        for ep in &attempting {
            let cmd = outcome_to_command(&outcome, ep.attempts);
            let completed = self
                .store
                .complete_notification_attempt(&ep.episode_id, cmd, "notifier", Some(now))
                .await?;
            match completed.state {
                NotificationState::Submitted => report.submitted += 1,
                NotificationState::Failed => report.failed += 1,
                NotificationState::Unknown => report.unknown += 1,
                _ => {}
            }
        }

        Ok(report)
    }

    async fn deliver_batch(
        &self,
        batch: &CoalescedNotificationBatch,
        now: SystemTime,
    ) -> DeliveryOutcome {
        let mut any_submitted = false;
        let mut any_unknown = false;
        let mut last_failure: Option<String> = None;

        // Desktop `notify-send` delivery.
        if self.desktop.is_enabled() {
            match self.desktop.send_batch(batch).await {
                DeliveryOutcome::Submitted => any_submitted = true,
                DeliveryOutcome::Unknown { reason } => {
                    any_unknown = true;
                    last_failure = Some(reason);
                }
                DeliveryOutcome::Failed { reason } => {
                    last_failure = Some(reason);
                }
            }
        }

        // Web Push fanout to all subscribed Tailnet PWA devices.
        let subs = self
            .store
            .list_push_subscriptions()
            .await
            .unwrap_or_default();
        if !subs.is_empty() && self.web_push.vapid_public_key().is_some() {
            for sub in &subs {
                match self
                    .web_push
                    .send_batch_to_subscription(sub, batch, now)
                    .await
                {
                    DeliveryOutcome::Submitted => {
                        any_submitted = true;
                        let _ = self
                            .store
                            .mark_push_subscription_success(&sub.sub_id, now)
                            .await;
                    }
                    DeliveryOutcome::Unknown { reason } => {
                        any_unknown = true;
                        last_failure = Some(reason);
                    }
                    DeliveryOutcome::Failed { reason } => {
                        last_failure = Some(reason);
                    }
                }
            }
        }

        if any_submitted {
            DeliveryOutcome::Submitted
        } else if any_unknown {
            DeliveryOutcome::Unknown {
                reason: last_failure.unwrap_or_else(|| "ambiguous notification delivery".into()),
            }
        } else if let Some(reason) = last_failure {
            DeliveryOutcome::Failed { reason }
        } else {
            // No active transport enabled (e.g. headless mode with zero subscriptions).
            DeliveryOutcome::Submitted
        }
    }
}

fn outcome_to_command(outcome: &DeliveryOutcome, attempts: i32) -> NotificationCommand {
    match outcome {
        DeliveryOutcome::Submitted => NotificationCommand::MarkSubmitted,
        DeliveryOutcome::Failed { .. } => {
            let backoff = 30u64.saturating_mul(1u64 << (attempts.clamp(1, 5) - 1));
            NotificationCommand::MarkFailed {
                retry_delay_secs: backoff,
            }
        }
        DeliveryOutcome::Unknown { .. } => NotificationCommand::MarkUnknown,
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Mutex as StdMutex;

    use p256::ecdsa::signature::Verifier;
    use p256::ecdsa::VerifyingKey;

    use super::*;
    use crate::connectors::CommandOutput;

    struct FakeNotifyRunner {
        calls: StdMutex<Vec<(String, Vec<String>)>>,
        exit_code: i32,
        timed_out: bool,
    }

    #[async_trait]
    impl CommandRunner for FakeNotifyRunner {
        async fn run(
            &self,
            program: &str,
            args: &[String],
            _timeout: Duration,
        ) -> Result<CommandOutput, String> {
            self.calls
                .lock()
                .unwrap()
                .push((program.to_string(), args.to_vec()));
            Ok(CommandOutput {
                status_code: self.exit_code,
                stdout: String::new(),
                stderr: if self.exit_code == 0 {
                    String::new()
                } else {
                    "dbus unavailable".into()
                },
                timed_out: self.timed_out,
            })
        }
    }

    struct FakeWebPushTransport {
        received: StdMutex<Vec<PreparedWebPushRequest>>,
        outcome: DeliveryOutcome,
    }

    #[async_trait]
    impl WebPushTransport for FakeWebPushTransport {
        async fn send_push(&self, req: &PreparedWebPushRequest) -> DeliveryOutcome {
            self.received.lock().unwrap().push(req.clone());
            self.outcome.clone()
        }
    }

    #[test]
    fn vapid_jwt_signature_and_aes128gcm_encryption_are_valid() {
        let vapid = VapidKeyPair::generate_ephemeral("mailto:desk@example.com").unwrap();
        let now = UNIX_EPOCH + Duration::from_secs(1_766_000_000);
        let auth = vapid
            .build_vapid_authorization("https://fcm.googleapis.com/fcm/send/abc", now, 3600)
            .unwrap();
        assert!(auth.starts_with("vapid t="));
        assert!(auth.contains(&format!(", k={}", vapid.public_key_b64url)));

        // Verify ES256 signature with the public key.
        let jwt = auth
            .strip_prefix("vapid t=")
            .unwrap()
            .split(',')
            .next()
            .unwrap();
        let parts: Vec<&str> = jwt.split('.').collect();
        assert_eq!(parts.len(), 3);
        let signing_input = format!("{}.{}", parts[0], parts[1]);
        let sig_bytes = B64URL.decode(parts[2]).unwrap();
        let sig = Signature::from_slice(&sig_bytes).unwrap();
        let pub_bytes = B64URL.decode(&vapid.public_key_b64url).unwrap();
        let vk = VerifyingKey::from_sec1_bytes(&pub_bytes).unwrap();
        vk.verify(signing_input.as_bytes(), &sig)
            .expect("VAPID ES256 JWT signature must verify");

        // Verify RFC 8291 aes128gcm header layout and encryption.
        let mut ua_raw = [0u8; 32];
        getrandom::fill(&mut ua_raw).unwrap();
        let ua_sk = SecretKey::from_slice(&ua_raw).unwrap();
        let ua_pub_b64 = B64URL.encode(ua_sk.public_key().to_sec1_point(false).as_bytes());
        let auth_b64 = B64URL.encode([7u8; 16]);
        let plaintext = br#"{"title":"Test","body":"Hello"}"#;
        let body = encrypt_web_push_aes128gcm(plaintext, &ua_pub_b64, &auth_b64).unwrap();
        // Header: 16 salt + 4 rs + 1 idlen (65) + 65 pubkey = 86 bytes, plus ciphertext (> plaintext + 16 tag).
        assert_eq!(body[20], 65);
        assert!(body.len() > 86 + plaintext.len() + 16);
        assert!(!format!("{vapid:?}").contains(vapid.private_key_bytes.expose()));
    }

    #[tokio::test]
    async fn desktop_and_web_push_notifiers_use_injected_fakes_and_redact_secrets() {
        let runner = Arc::new(FakeNotifyRunner {
            calls: StdMutex::new(Vec::new()),
            exit_code: 0,
            timed_out: false,
        });
        let desktop = DesktopNotifier::with_runner(
            "notify-send",
            "https://desktop.ts.net:8642",
            runner.clone(),
        );
        let batch = CoalescedNotificationBatch {
            episode_ids: vec!["ntf-0123456789ab".into()],
            urgency: NotificationUrgency::Critical,
            title: "Draft pending".into(),
            body: "Authorization: Bearer supersecret123456".into(),
            click_path: "/desk".into(),
            item_count: 1,
            overflow_count: 0,
        };
        assert_eq!(desktop.send_batch(&batch).await, DeliveryOutcome::Submitted);
        {
            let calls = runner.calls.lock().unwrap();
            assert_eq!(calls.len(), 1);
            assert_eq!(calls[0].0, "notify-send");
            assert!(!calls[0].1.join(" ").contains("supersecret123456"));
        }

        // WebPushNotifier encrypts and sends via fake transport.
        let vapid = VapidKeyPair::generate_ephemeral("mailto:test@example.com").unwrap();
        let transport = Arc::new(FakeWebPushTransport {
            received: StdMutex::new(Vec::new()),
            outcome: DeliveryOutcome::Submitted,
        });
        let wp = WebPushNotifier::new(Some(vapid), transport.clone());
        let mut ua_raw = [0u8; 32];
        getrandom::fill(&mut ua_raw).unwrap();
        let ua_sk = SecretKey::from_slice(&ua_raw).unwrap();
        let sub = PushSubscriptionRecord {
            sub_id: "psb-0123456789ab".into(),
            device_name: "iphone".into(),
            endpoint: "https://web.push.apple.com/sub1".into(),
            p256dh: B64URL.encode(ua_sk.public_key().to_sec1_point(false).as_bytes()),
            auth_secret: B64URL.encode([9u8; 16]),
            created_at: "2026-12-26T00:00:00Z".into(),
            last_success_at: None,
        };
        assert_eq!(
            wp.send_batch_to_subscription(&sub, &batch, SystemTime::now())
                .await,
            DeliveryOutcome::Submitted
        );
        assert_eq!(transport.received.lock().unwrap().len(), 1);
    }
}
