//! Axum HTTP/SSE/PWA daemon library for Quartermaster Desk (`qm-desk`).

pub mod assets;
pub mod auth;
pub mod routes;
pub mod webauthn;

pub use auth::{
    AuthConfig, LocalUnixPeer, TailscalePeer, TailscaleWhoisVerifier, UnixTailscaleWhois,
};
pub use routes::{build_router, default_desk_socket_path, AppState};
pub use webauthn::{
    BackendAuthState, BackendRegState, DraftAssertionOptionsResponse, EnrollOptionsResponse,
    LoginOptionsResponse, PasskeyBackend, PasskeyError, PasskeyManager, VerifiedPasskeyAssertion,
    WebAuthnConfig, WebauthnRsBackend, DESK_SESSION_COOKIE,
};
