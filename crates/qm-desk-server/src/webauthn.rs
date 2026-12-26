//! W3C WebAuthn passkey enrollment, login sessions (`__Host-qm_desk_session`),
//! and single-use target-bound assertion challenges bound to
//! `(draft_id, revision, payload_sha256)`.
//!
//! Enforces configurable [`PasskeyPolicyConfig`] defaulting to `"high_risk"`
//! (passkey required for PR merge, email send, Slack public-channel post,
//! destructive class 8, and any external write at/above `high_risk_threshold`).
//! Fails closed whenever a passkey is required and none is enrolled rather than
//! silently downgrading.

use std::collections::HashMap;
use std::fmt;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use base64::Engine as _;
use qm_core::{DraftAction, PasskeyPolicyConfig};
use qm_store::{DeskAuthSessionRecord, StoreError, WebAuthnCredentialRecord, WriteStore};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use tokio::sync::Mutex;
use url::Url;
use uuid::Uuid;
use webauthn_rs::prelude::{
    CreationChallengeResponse, Passkey, PasskeyAuthentication, PasskeyRegistration,
    PublicKeyCredential, RegisterPublicKeyCredential, RequestChallengeResponse, Webauthn,
    WebauthnBuilder,
};

/// Cookie name for verified WebAuthn operator sessions (`HttpOnly; Secure; SameSite=Strict; Path=/`).
pub const DESK_SESSION_COOKIE: &str = "__Host-qm_desk_session";

/// Default challenge lifetime (5 minutes).
pub const DEFAULT_WEBAUTHN_CHALLENGE_TTL: Duration = Duration::from_secs(300);

/// Default operator WebAuthn session TTL (8 hours).
pub const DEFAULT_WEBAUTHN_SESSION_TTL_SECS: u64 = 8 * 3600;

/// Configuration for [`PasskeyManager`].
#[derive(Debug, Clone)]
pub struct WebAuthnConfig {
    pub rp_id: String,
    pub rp_origin: String,
    pub rp_name: String,
    pub passkey_policy: PasskeyPolicyConfig,
    pub challenge_ttl: Duration,
    pub session_ttl_secs: u64,
}

impl Default for WebAuthnConfig {
    fn default() -> Self {
        Self {
            rp_id: "localhost".to_string(),
            rp_origin: "https://localhost:8642".to_string(),
            rp_name: "Quartermaster Desk".to_string(),
            passkey_policy: PasskeyPolicyConfig::default(),
            challenge_ttl: DEFAULT_WEBAUTHN_CHALLENGE_TTL,
            session_ttl_secs: DEFAULT_WEBAUTHN_SESSION_TTL_SECS,
        }
    }
}

/// Errors returned by [`PasskeyManager`].
#[derive(Debug)]
pub enum PasskeyError {
    /// Policy requires a WebAuthn passkey, but zero passkeys are enrolled (fail closed).
    NoPasskeyEnrolled,
    /// Policy requires a verified passkey assertion for this draft, and none was provided.
    PasskeyRequired(String),
    /// Challenge ID is unknown, already consumed (single-use), or expired.
    InvalidChallenge(String),
    /// Challenge was minted for a different `(draft_id, revision, payload_sha256)`.
    TargetBindingMismatch(String),
    /// Cryptographic WebAuthn ceremony failed verification.
    VerificationFailed(String),
    /// Invalid configuration or input.
    InvalidInput(String),
    /// Persistence error.
    Store(StoreError),
}

impl fmt::Display for PasskeyError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NoPasskeyEnrolled => write!(
                f,
                "passkey_required_none_enrolled: policy requires a WebAuthn passkey, but no passkeys are enrolled; enroll one via POST /desk/auth/enroll/options first"
            ),
            Self::PasskeyRequired(msg) => write!(f, "passkey_required: {msg}"),
            Self::InvalidChallenge(msg) => write!(f, "invalid or expired challenge: {msg}"),
            Self::TargetBindingMismatch(msg) => {
                write!(f, "passkey challenge target mismatch: {msg}")
            }
            Self::VerificationFailed(msg) => write!(f, "webauthn verification failed: {msg}"),
            Self::InvalidInput(msg) => write!(f, "invalid input: {msg}"),
            Self::Store(e) => write!(f, "{e}"),
        }
    }
}

impl std::error::Error for PasskeyError {}

impl From<StoreError> for PasskeyError {
    fn from(e: StoreError) -> Self {
        Self::Store(e)
    }
}

/// Response returned by `POST /desk/auth/enroll/options`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EnrollOptionsResponse {
    pub challenge_id: String,
    pub label: String,
    pub public_key_options: Value,
}

/// Response returned by `POST /desk/auth/login/options`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LoginOptionsResponse {
    pub challenge_id: String,
    pub public_key_options: Value,
}

/// Response returned by `POST /v1/drafts/:id/assertion/options`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DraftAssertionOptionsResponse {
    pub challenge_id: String,
    pub draft_id: String,
    pub revision: i32,
    pub payload_sha256: String,
    pub public_key_options: Value,
}

/// Result of verifying a WebAuthn assertion (login or draft approval).
#[derive(Debug, Clone)]
pub struct VerifiedPasskeyAssertion {
    pub credential_id: String,
    pub updated_passkey_json: Option<Value>,
}

/// Pluggable backend for WebAuthn ceremony state & cryptographic verification.
/// Production uses [`WebauthnRsBackend`]; integration tests may inject a
/// deterministic software backend to exercise the full HTTP ceremony without
/// physical USB hardware.
pub trait PasskeyBackend: Send + Sync {
    fn start_registration(
        &self,
        user_id: Uuid,
        username: &str,
        display_name: &str,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendRegState), PasskeyError>;

    fn finish_registration(
        &self,
        credential_json: &Value,
        state: &BackendRegState,
    ) -> Result<(String, Value), PasskeyError>;

    fn start_authentication(
        &self,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendAuthState), PasskeyError>;

    fn finish_authentication(
        &self,
        credential_json: &Value,
        state: &BackendAuthState,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<VerifiedPasskeyAssertion, PasskeyError>;
}

/// Opaque server-side registration ceremony state.
pub enum BackendRegState {
    WebauthnRs(Box<PasskeyRegistration>),
    Custom(Value),
}

/// Opaque server-side authentication ceremony state.
pub enum BackendAuthState {
    WebauthnRs(Box<PasskeyAuthentication>),
    Custom(Value),
}

/// Production W3C WebAuthn backend powered by `webauthn-rs`.
pub struct WebauthnRsBackend {
    webauthn: Webauthn,
}

impl WebauthnRsBackend {
    pub fn new(rp_id: &str, rp_origin: &str, rp_name: &str) -> Result<Self, PasskeyError> {
        let origin = Url::parse(rp_origin).map_err(|e| {
            PasskeyError::InvalidInput(format!("invalid rp_origin {rp_origin:?}: {e}"))
        })?;
        let builder = WebauthnBuilder::new(rp_id, &origin)
            .map_err(|e| PasskeyError::InvalidInput(format!("webauthn builder error: {e}")))?
            .rp_name(rp_name);
        let webauthn = builder
            .build()
            .map_err(|e| PasskeyError::InvalidInput(format!("webauthn build error: {e}")))?;
        Ok(Self { webauthn })
    }

    fn decode_passkeys(records: &[WebAuthnCredentialRecord]) -> Result<Vec<Passkey>, PasskeyError> {
        let mut out = Vec::with_capacity(records.len());
        for rec in records {
            let pk: Passkey = serde_json::from_value(rec.passkey_json.clone()).map_err(|e| {
                PasskeyError::VerificationFailed(format!(
                    "corrupt passkey_json for credential {}: {e}",
                    rec.credential_id
                ))
            })?;
            out.push(pk);
        }
        Ok(out)
    }
}

impl PasskeyBackend for WebauthnRsBackend {
    fn start_registration(
        &self,
        user_id: Uuid,
        username: &str,
        display_name: &str,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendRegState), PasskeyError> {
        let existing = Self::decode_passkeys(existing_credentials)?;
        let exclude: Option<Vec<_>> = if existing.is_empty() {
            None
        } else {
            Some(existing.iter().map(|pk| pk.cred_id().clone()).collect())
        };
        let (ccr, reg_state): (CreationChallengeResponse, PasskeyRegistration) = self
            .webauthn
            .start_passkey_registration(user_id, username, display_name, exclude)
            .map_err(|e| PasskeyError::VerificationFailed(format!("start registration: {e}")))?;
        let opts = serde_json::to_value(&ccr)
            .map_err(|e| PasskeyError::VerificationFailed(format!("serialize ccr: {e}")))?;
        Ok((opts, BackendRegState::WebauthnRs(Box::new(reg_state))))
    }

    fn finish_registration(
        &self,
        credential_json: &Value,
        state: &BackendRegState,
    ) -> Result<(String, Value), PasskeyError> {
        let BackendRegState::WebauthnRs(reg_state) = state else {
            return Err(PasskeyError::InvalidChallenge(
                "mismatched registration state kind".into(),
            ));
        };
        let reg_cred: RegisterPublicKeyCredential = serde_json::from_value(credential_json.clone())
            .map_err(|e| {
                PasskeyError::InvalidInput(format!("invalid RegisterPublicKeyCredential: {e}"))
            })?;
        let passkey = self
            .webauthn
            .finish_passkey_registration(&reg_cred, reg_state)
            .map_err(|e| PasskeyError::VerificationFailed(format!("finish registration: {e}")))?;
        let cred_id = base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(passkey.cred_id());
        let passkey_json = serde_json::to_value(&passkey)
            .map_err(|e| PasskeyError::VerificationFailed(format!("serialize passkey: {e}")))?;
        Ok((cred_id, passkey_json))
    }

    fn start_authentication(
        &self,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<(Value, BackendAuthState), PasskeyError> {
        if existing_credentials.is_empty() {
            return Err(PasskeyError::NoPasskeyEnrolled);
        }
        let passkeys = Self::decode_passkeys(existing_credentials)?;
        let (rcr, auth_state): (RequestChallengeResponse, PasskeyAuthentication) = self
            .webauthn
            .start_passkey_authentication(&passkeys)
            .map_err(|e| PasskeyError::VerificationFailed(format!("start authentication: {e}")))?;
        let opts = serde_json::to_value(&rcr)
            .map_err(|e| PasskeyError::VerificationFailed(format!("serialize rcr: {e}")))?;
        Ok((opts, BackendAuthState::WebauthnRs(Box::new(auth_state))))
    }

    fn finish_authentication(
        &self,
        credential_json: &Value,
        state: &BackendAuthState,
        existing_credentials: &[WebAuthnCredentialRecord],
    ) -> Result<VerifiedPasskeyAssertion, PasskeyError> {
        let BackendAuthState::WebauthnRs(auth_state) = state else {
            return Err(PasskeyError::InvalidChallenge(
                "mismatched authentication state kind".into(),
            ));
        };
        let pk_cred: PublicKeyCredential = serde_json::from_value(credential_json.clone())
            .map_err(|e| PasskeyError::InvalidInput(format!("invalid PublicKeyCredential: {e}")))?;
        let auth_result = self
            .webauthn
            .finish_passkey_authentication(&pk_cred, auth_state)
            .map_err(|e| PasskeyError::VerificationFailed(format!("finish authentication: {e}")))?;

        let cred_id =
            base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(auth_result.cred_id());
        let mut updated_json = None;
        for rec in existing_credentials {
            if rec.credential_id == cred_id {
                if let Ok(mut pk) = serde_json::from_value::<Passkey>(rec.passkey_json.clone()) {
                    pk.update_credential(&auth_result);
                    updated_json = serde_json::to_value(&pk).ok();
                }
                break;
            }
        }
        Ok(VerifiedPasskeyAssertion {
            credential_id: cred_id,
            updated_passkey_json: updated_json,
        })
    }
}

struct PendingEnrollment {
    state: BackendRegState,
    label: String,
    expires_at: SystemTime,
}

struct PendingLogin {
    state: BackendAuthState,
    expires_at: SystemTime,
}

struct PendingDraftAssertion {
    state: BackendAuthState,
    draft_id: String,
    revision: i32,
    payload_sha256: String,
    expires_at: SystemTime,
}

#[derive(Default)]
struct ChallengeStore {
    enrollments: HashMap<String, PendingEnrollment>,
    logins: HashMap<String, PendingLogin>,
    draft_assertions: HashMap<String, PendingDraftAssertion>,
}

/// Manages WebAuthn enrollment, login sessions, single-use draft assertions,
/// and fail-closed passkey policy enforcement.
pub struct PasskeyManager {
    store: WriteStore,
    config: WebAuthnConfig,
    backend: Arc<dyn PasskeyBackend>,
    challenges: Mutex<ChallengeStore>,
}

impl PasskeyManager {
    pub fn new(store: WriteStore, config: WebAuthnConfig) -> Result<Arc<Self>, PasskeyError> {
        let backend = Arc::new(WebauthnRsBackend::new(
            &config.rp_id,
            &config.rp_origin,
            &config.rp_name,
        )?);
        Ok(Self::with_backend(store, config, backend))
    }

    pub fn with_backend(
        store: WriteStore,
        config: WebAuthnConfig,
        backend: Arc<dyn PasskeyBackend>,
    ) -> Arc<Self> {
        Arc::new(Self {
            store,
            config,
            backend,
            challenges: Mutex::new(ChallengeStore::default()),
        })
    }

    pub fn config(&self) -> &WebAuthnConfig {
        &self.config
    }

    pub fn passkey_policy(&self) -> PasskeyPolicyConfig {
        self.config.passkey_policy
    }

    pub fn requires_passkey_for_draft(&self, draft: &DraftAction) -> bool {
        self.config.passkey_policy.requires_passkey(
            draft.risk_class,
            draft.connector,
            &draft.action_kind,
        )
    }

    pub async fn enrolled_count(&self) -> Result<usize, PasskeyError> {
        Ok(self.store.list_webauthn_credentials().await?.len())
    }

    pub async fn start_enrollment(
        &self,
        label: &str,
        username: &str,
    ) -> Result<EnrollOptionsResponse, PasskeyError> {
        let label = label.trim();
        if label.is_empty() || label.len() > 256 {
            return Err(PasskeyError::InvalidInput(
                "passkey label must be 1..=256 bytes".into(),
            ));
        }
        let existing = self.store.list_webauthn_credentials().await?;
        let user_id = Uuid::new_v4();
        let display_name = if username.trim().is_empty() {
            "Quartermaster Operator"
        } else {
            username.trim()
        };
        let (opts, reg_state) =
            self.backend
                .start_registration(user_id, display_name, display_name, &existing)?;

        let challenge_id = mint_random_id("chl");
        let expires_at = SystemTime::now() + self.config.challenge_ttl;
        {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.enrollments.insert(
                challenge_id.clone(),
                PendingEnrollment {
                    state: reg_state,
                    label: label.to_string(),
                    expires_at,
                },
            );
        }

        Ok(EnrollOptionsResponse {
            challenge_id,
            label: label.to_string(),
            public_key_options: opts,
        })
    }

    pub async fn finish_enrollment(
        &self,
        challenge_id: &str,
        credential_json: &Value,
    ) -> Result<WebAuthnCredentialRecord, PasskeyError> {
        let pending = {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.enrollments.remove(challenge_id.trim())
        }
        .ok_or_else(|| {
            PasskeyError::InvalidChallenge("unknown or expired enrollment challenge".into())
        })?;

        if SystemTime::now() >= pending.expires_at {
            return Err(PasskeyError::InvalidChallenge(
                "enrollment challenge expired".into(),
            ));
        }

        let (cred_id, passkey_json) = self
            .backend
            .finish_registration(credential_json, &pending.state)?;
        let saved = self
            .store
            .save_webauthn_credential(&cred_id, &pending.label, &passkey_json)
            .await?;
        Ok(saved)
    }

    pub async fn start_login(&self) -> Result<LoginOptionsResponse, PasskeyError> {
        let existing = self.store.list_webauthn_credentials().await?;
        if existing.is_empty() {
            return Err(PasskeyError::NoPasskeyEnrolled);
        }
        let (opts, auth_state) = self.backend.start_authentication(&existing)?;
        let challenge_id = mint_random_id("chl");
        let expires_at = SystemTime::now() + self.config.challenge_ttl;
        {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.logins.insert(
                challenge_id.clone(),
                PendingLogin {
                    state: auth_state,
                    expires_at,
                },
            );
        }
        Ok(LoginOptionsResponse {
            challenge_id,
            public_key_options: opts,
        })
    }

    pub async fn finish_login(
        &self,
        challenge_id: &str,
        credential_json: &Value,
        device_name: &str,
        login_name: &str,
    ) -> Result<(String, DeskAuthSessionRecord), PasskeyError> {
        let pending = {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.logins.remove(challenge_id.trim())
        }
        .ok_or_else(|| {
            PasskeyError::InvalidChallenge("unknown or expired login challenge".into())
        })?;

        if SystemTime::now() >= pending.expires_at {
            return Err(PasskeyError::InvalidChallenge(
                "login challenge expired".into(),
            ));
        }

        let existing = self.store.list_webauthn_credentials().await?;
        let verified =
            self.backend
                .finish_authentication(credential_json, &pending.state, &existing)?;
        self.store
            .touch_webauthn_credential_used(
                &verified.credential_id,
                verified.updated_passkey_json.as_ref(),
            )
            .await?;

        let raw_token = mint_session_cookie_token();
        let sess = self
            .store
            .create_desk_auth_session(
                &raw_token,
                &verified.credential_id,
                device_name,
                login_name,
                self.config.session_ttl_secs,
            )
            .await?;
        Ok((raw_token, sess))
    }

    pub async fn logout(&self, raw_token: &str) -> Result<bool, PasskeyError> {
        Ok(self.store.revoke_desk_auth_session(raw_token).await?)
    }

    pub async fn lookup_session(
        &self,
        raw_token: &str,
    ) -> Result<Option<DeskAuthSessionRecord>, PasskeyError> {
        Ok(self.store.lookup_desk_auth_session(raw_token).await?)
    }

    /// Mints a single-use WebAuthn assertion challenge bound strictly to
    /// `(draft.draft_id, draft.revision, draft.payload_sha256)`.
    ///
    /// Fails closed with [`PasskeyError::NoPasskeyEnrolled`] if no passkey is enrolled.
    pub async fn start_draft_assertion(
        &self,
        draft: &DraftAction,
    ) -> Result<DraftAssertionOptionsResponse, PasskeyError> {
        let existing = self.store.list_webauthn_credentials().await?;
        if existing.is_empty() {
            return Err(PasskeyError::NoPasskeyEnrolled);
        }
        let (opts, auth_state) = self.backend.start_authentication(&existing)?;
        let challenge_id = mint_random_id("chl");
        let expires_at = SystemTime::now() + self.config.challenge_ttl;

        {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.draft_assertions.insert(
                challenge_id.clone(),
                PendingDraftAssertion {
                    state: auth_state,
                    draft_id: draft.draft_id.clone(),
                    revision: draft.revision,
                    payload_sha256: draft.payload_sha256.clone(),
                    expires_at,
                },
            );
        }

        Ok(DraftAssertionOptionsResponse {
            challenge_id,
            draft_id: draft.draft_id.clone(),
            revision: draft.revision,
            payload_sha256: draft.payload_sha256.clone(),
            public_key_options: opts,
        })
    }

    /// Consumes and verifies a single-use draft assertion challenge, checking
    /// exact binding to `(draft_id, revision, payload_sha256)`.
    pub async fn verify_draft_assertion(
        &self,
        challenge_id: &str,
        draft_id: &str,
        revision: i32,
        payload_sha256: &str,
        credential_json: &Value,
    ) -> Result<VerifiedPasskeyAssertion, PasskeyError> {
        // Consume immediately (single-use; prevents replay).
        let pending = {
            let mut guard = self.challenges.lock().await;
            prune_expired(&mut guard);
            guard.draft_assertions.remove(challenge_id.trim())
        }
        .ok_or_else(|| {
            PasskeyError::InvalidChallenge(
                "unknown, expired, or already-used draft assertion challenge".into(),
            )
        })?;

        if SystemTime::now() >= pending.expires_at {
            return Err(PasskeyError::InvalidChallenge(
                "draft assertion challenge expired".into(),
            ));
        }

        if pending.draft_id != draft_id
            || pending.revision != revision
            || pending.payload_sha256 != payload_sha256
        {
            return Err(PasskeyError::TargetBindingMismatch(format!(
                "challenge bound to ({}, r{}, {}) does not match ({}, r{}, {})",
                pending.draft_id,
                pending.revision,
                &pending.payload_sha256[..8.min(pending.payload_sha256.len())],
                draft_id,
                revision,
                &payload_sha256[..8.min(payload_sha256.len())]
            )));
        }

        let existing = self.store.list_webauthn_credentials().await?;
        if existing.is_empty() {
            return Err(PasskeyError::NoPasskeyEnrolled);
        }
        let verified =
            self.backend
                .finish_authentication(credential_json, &pending.state, &existing)?;
        self.store
            .touch_webauthn_credential_used(
                &verified.credential_id,
                verified.updated_passkey_json.as_ref(),
            )
            .await?;
        Ok(verified)
    }

    /// Invalidates all pending assertion challenges bound to `draft_id`
    /// (called on draft edit, approval, rejection, or cancellation).
    pub async fn invalidate_draft_challenges(&self, draft_id: &str) {
        let mut guard = self.challenges.lock().await;
        guard.draft_assertions.retain(|_, v| v.draft_id != draft_id);
    }

    /// Builds the `Set-Cookie` header value for a newly minted operator session.
    pub fn build_session_cookie_header(&self, raw_token: &str) -> String {
        format!(
            "{DESK_SESSION_COOKIE}={raw_token}; HttpOnly; Secure; SameSite=Strict; Path=/; Max-Age={}",
            self.config.session_ttl_secs
        )
    }

    /// Builds the `Set-Cookie` header value that clears the operator session cookie.
    pub fn build_clear_session_cookie_header(&self) -> String {
        format!("{DESK_SESSION_COOKIE}=; HttpOnly; Secure; SameSite=Strict; Path=/; Max-Age=0")
    }

    /// Extracts the raw session token from `Cookie` or `X-Desk-Session` headers.
    pub fn extract_session_token(headers: &axum::http::HeaderMap) -> Option<String> {
        if let Some(tok) = headers
            .get("x-desk-session")
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
            .filter(|s| !s.is_empty())
        {
            return Some(tok.to_string());
        }
        let cookie_hdr = headers
            .get(axum::http::header::COOKIE)
            .and_then(|v| v.to_str().ok())?;
        for part in cookie_hdr.split(';') {
            let trimmed = part.trim();
            if let Some(val) = trimmed.strip_prefix(&format!("{DESK_SESSION_COOKIE}=")) {
                let v = val.trim();
                if !v.is_empty() {
                    return Some(v.to_string());
                }
            }
        }
        None
    }

    /// Summarizes current auth & passkey policy status for `/desk/auth/status`.
    pub async fn status_json(
        &self,
        session: Option<&DeskAuthSessionRecord>,
    ) -> Result<Value, PasskeyError> {
        let creds = self.store.list_webauthn_credentials().await?;
        let cred_summaries: Vec<Value> = creds
            .iter()
            .map(|c| {
                json!({
                    "credential_id": c.credential_id,
                    "label": c.label,
                    "created_at": c.created_at,
                    "last_used_at": c.last_used_at,
                })
            })
            .collect();
        Ok(json!({
            "passkey_policy": self.config.passkey_policy.policy.as_str(),
            "high_risk_threshold": self.config.passkey_policy.high_risk_threshold,
            "rp_id": self.config.rp_id,
            "enrolled_count": creds.len(),
            "credentials": cred_summaries,
            "session_active": session.is_some(),
            "session": session,
        }))
    }
}

fn prune_expired(store: &mut ChallengeStore) {
    let now = SystemTime::now();
    store.enrollments.retain(|_, v| v.expires_at > now);
    store.logins.retain(|_, v| v.expires_at > now);
    store.draft_assertions.retain(|_, v| v.expires_at > now);
}

fn mint_random_id(prefix: &str) -> String {
    let mut buf = [0u8; 12];
    getrandom::fill(&mut buf).expect("OS randomness for challenge id");
    format!("{prefix}-{}", hex::encode(buf))
}

fn mint_session_cookie_token() -> String {
    let mut buf = [0u8; 32];
    getrandom::fill(&mut buf).expect("OS randomness for session token");
    format!("qms_{}", hex::encode(buf))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn webauthn_rs_backend_constructs_and_starts_registration_options() {
        let backend = WebauthnRsBackend::new(
            "desktop.shire-mizar.ts.net",
            "https://desktop.shire-mizar.ts.net:8642",
            "Quartermaster Desk",
        )
        .expect("valid RP id/origin");
        let (opts, _state) = backend
            .start_registration(Uuid::new_v4(), "travis", "Travis", &[])
            .expect("start_registration succeeds");
        assert!(opts.get("publicKey").is_some());
        assert_eq!(
            opts["publicKey"]["rp"]["id"],
            json!("desktop.shire-mizar.ts.net")
        );
    }

    #[test]
    fn webauthn_rs_backend_rejects_mismatched_rp_id_and_origin() {
        let err = WebauthnRsBackend::new(
            "other.example.com",
            "https://desktop.shire-mizar.ts.net:8642",
            "Quartermaster Desk",
        )
        .err()
        .expect("mismatched RP id must fail");
        assert!(matches!(err, PasskeyError::InvalidInput(_)));
    }

    #[test]
    fn extracts_session_cookie_from_cookie_header() {
        let mut h = axum::http::HeaderMap::new();
        h.insert(
            axum::http::header::COOKIE,
            "foo=bar; __Host-qm_desk_session=qms_abc123; baz=1"
                .parse()
                .unwrap(),
        );
        assert_eq!(
            PasskeyManager::extract_session_token(&h).as_deref(),
            Some("qms_abc123")
        );
    }
}
