//! Axum HTTP/SSE/PWA daemon library for Quartermaster Desk (`qm-desk`).

pub mod assets;
pub mod auth;
pub mod routes;

pub use auth::{
    AuthConfig, LocalUnixPeer, TailscalePeer, TailscaleWhoisVerifier, UnixTailscaleWhois,
};
pub use routes::{build_router, default_desk_socket_path, AppState};
