//! Fail-closed Tailscale `whois` + device allowlist + same-origin CSRF
//! authentication middleware for `qm-desk`.
//!
//! Any localhost dev-test bypass is strictly gated behind `#[cfg(test)]`.

use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;

use async_trait::async_trait;
use axum::extract::{ConnectInfo, Request, State};
use axum::http::{header, Method, StatusCode};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::UnixStream;

/// Verified Tailscale peer identity returned by `whois`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct TailscalePeer {
    pub device_name: String,
    pub dns_name: String,
    pub login_name: String,
    pub tailscale_ip: String,
}

/// Marker extension inserted by the local Unix control-socket listener (mode 0600,
/// same-UID OS peer) so local `quartermaster-rs desk` CLI commands bypass TCP `whois`.
#[derive(Debug, Clone, Copy)]
pub struct LocalUnixPeer;

/// Async verifier resolving a remote IP against Tailscale `whois`.
#[async_trait]
pub trait TailscaleWhoisVerifier: Send + Sync {
    async fn whois(&self, ip: IpAddr) -> Result<TailscalePeer, String>;
}

/// Production verifier querying `/localapi/v0/whois` over `/run/tailscale/tailscaled.sock`.
#[derive(Debug, Clone)]
pub struct UnixTailscaleWhois {
    pub socket_path: String,
}

impl UnixTailscaleWhois {
    pub fn new(socket_path: impl Into<String>) -> Self {
        Self {
            socket_path: socket_path.into(),
        }
    }
}

#[async_trait]
impl TailscaleWhoisVerifier for UnixTailscaleWhois {
    async fn whois(&self, ip: IpAddr) -> Result<TailscalePeer, String> {
        let mut stream = UnixStream::connect(&self.socket_path)
            .await
            .map_err(|e| format!("connect tailscaled socket {}: {e}", self.socket_path))?;

        let addr_param = match ip {
            IpAddr::V4(v4) => format!("{v4}:0"),
            IpAddr::V6(v6) => format!("[{v6}]:0"),
        };
        let req = format!(
            "GET /localapi/v0/whois?addr={addr_param} HTTP/1.1\r\n\
             Host: local-tailscaled.sock\r\n\
             Connection: close\r\n\r\n"
        );
        stream
            .write_all(req.as_bytes())
            .await
            .map_err(|e| format!("write whois request: {e}"))?;

        let mut raw = Vec::new();
        stream
            .read_to_end(&mut raw)
            .await
            .map_err(|e| format!("read whois response: {e}"))?;
        let text = String::from_utf8_lossy(&raw);
        let Some((headers, body)) = text.split_once("\r\n\r\n") else {
            return Err("malformed HTTP response from tailscaled".to_string());
        };
        let status_line = headers.lines().next().unwrap_or("");
        if !status_line.contains(" 200 ") {
            return Err(format!("tailscaled whois rejected peer: {status_line}"));
        }
        parse_whois_json(body, ip)
    }
}

/// Parses Tailscale `localapi/v0/whois` JSON into a [`TailscalePeer`].
pub fn parse_whois_json(body: &str, ip: IpAddr) -> Result<TailscalePeer, String> {
    let val: Value =
        serde_json::from_str(body.trim()).map_err(|e| format!("parse whois json: {e}"))?;
    let node = val
        .get("Node")
        .ok_or_else(|| "whois response missing Node".to_string())?;
    let dns_name = node
        .get("Name")
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim_end_matches('.')
        .to_string();
    let computed_name = node
        .get("ComputedName")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let device_name = if !computed_name.is_empty() {
        computed_name
    } else {
        dns_name.split('.').next().unwrap_or("").to_string()
    };
    let login_name = val
        .get("UserProfile")
        .and_then(|u| u.get("LoginName"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();

    if device_name.is_empty() && dns_name.is_empty() {
        return Err("whois response had empty device identity".to_string());
    }

    Ok(TailscalePeer {
        device_name,
        dns_name,
        login_name,
        tailscale_ip: ip.to_string(),
    })
}

/// Auth configuration shared by the middleware.
#[derive(Clone)]
pub struct AuthConfig {
    pub verifier: Arc<dyn TailscaleWhoisVerifier>,
    pub allowed_devices: Vec<String>,
    /// When `true`, loopback peers (e.g. `tailscale serve` proxying to
    /// `127.0.0.1`) must supply a valid `X-Forwarded-For` header whose IP is
    /// still authenticated via Tailscale `whois` (and optional
    /// `Tailscale-User-Login` must match the `whois` `login_name`).
    /// Defaults to `false` (fail-closed against loopback header spoofing).
    pub trust_loopback_proxy_headers: bool,
    #[cfg(test)]
    pub test_bypass_localhost: bool,
}

impl AuthConfig {
    pub fn tailscale(
        verifier: Arc<dyn TailscaleWhoisVerifier>,
        allowed_devices: Vec<String>,
    ) -> Self {
        Self {
            verifier,
            allowed_devices,
            trust_loopback_proxy_headers: false,
            #[cfg(test)]
            test_bypass_localhost: false,
        }
    }

    pub fn with_trust_loopback_proxy_headers(mut self, trust: bool) -> Self {
        self.trust_loopback_proxy_headers = trust;
        self
    }

    #[cfg(test)]
    pub fn test_localhost_bypass() -> Self {
        Self {
            verifier: Arc::new(UnixTailscaleWhois::new("/nonexistent")),
            allowed_devices: Vec::new(),
            trust_loopback_proxy_headers: false,
            test_bypass_localhost: true,
        }
    }

    fn is_device_allowed(&self, peer: &TailscalePeer) -> bool {
        if self.allowed_devices.is_empty() {
            return true;
        }
        let dev = peer.device_name.to_ascii_lowercase();
        let dns = peer.dns_name.to_ascii_lowercase();
        self.allowed_devices.iter().any(|allowed| {
            let norm = allowed.trim().trim_end_matches('.').to_ascii_lowercase();
            !norm.is_empty() && (norm == dev || norm == dns)
        })
    }
}

fn is_mutating_method(method: &Method) -> bool {
    matches!(
        *method,
        Method::POST | Method::PUT | Method::PATCH | Method::DELETE
    )
}

/// Checks same-origin CSRF invariants on mutating requests.
pub fn check_same_origin_csrf(headers: &axum::http::HeaderMap) -> Result<(), &'static str> {
    if let Some(sfs) = headers.get("sec-fetch-site").and_then(|v| v.to_str().ok()) {
        if !matches!(sfs, "same-origin" | "none") {
            return Err("cross-site Sec-Fetch-Site rejected");
        }
    }

    let host = headers
        .get(header::HOST)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .unwrap_or("");

    if let Some(origin) = headers.get(header::ORIGIN).and_then(|v| v.to_str().ok()) {
        let origin_host = origin
            .strip_prefix("https://")
            .or_else(|| origin.strip_prefix("http://"))
            .unwrap_or("")
            .split('/')
            .next()
            .unwrap_or("");
        if host.is_empty() || !origin_host.eq_ignore_ascii_case(host) {
            return Err("cross-origin Origin header rejected");
        }
        return Ok(());
    }

    // No Origin header (e.g. non-browser API/CLI client): require explicit custom header
    // or non-browser Fetch metadata to prevent form-based CSRF.
    if headers.contains_key("x-desk-csrf") {
        return Ok(());
    }
    if let Some(ct) = headers
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
    {
        if ct.to_ascii_lowercase().starts_with("application/json") {
            return Ok(());
        }
    }
    Err("missing Origin or X-Desk-CSRF header on mutating request")
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct ResolvedClientIp {
    ip: IpAddr,
    via_loopback_proxy: bool,
}

fn extract_forwarded_ip(headers: &axum::http::HeaderMap) -> Result<IpAddr, &'static str> {
    let mut last_value: Option<&str> = None;
    for val in headers.get_all("x-forwarded-for") {
        let s = val
            .to_str()
            .map_err(|_| "invalid non-UTF-8 X-Forwarded-For header")?;
        last_value = Some(s);
    }
    let raw = last_value.ok_or("missing X-Forwarded-For header on loopback proxy request")?;
    // Use the rightmost entry appended by the trusted local reverse proxy
    // (`tailscale serve`) so a remote client cannot prepend a spoofed IP.
    let candidate = raw
        .rsplit(',')
        .next()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or("invalid empty X-Forwarded-For header on loopback proxy request")?;
    candidate
        .parse::<IpAddr>()
        .map_err(|_| "invalid IP in X-Forwarded-For header on loopback proxy request")
}

fn extract_client_ip(req: &Request, auth: &AuthConfig) -> Result<ResolvedClientIp, &'static str> {
    let peer_ip = req
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()
        .map(|ci| ci.0.ip())
        .ok_or("missing peer IP for Tailscale whois")?;

    // Only honor X-Forwarded-For when the actual socket peer is loopback AND
    // loopback reverse-proxy headers are explicitly trusted via config.
    if peer_ip.is_loopback() && auth.trust_loopback_proxy_headers {
        let ip = extract_forwarded_ip(req.headers())?;
        return Ok(ResolvedClientIp {
            ip,
            via_loopback_proxy: true,
        });
    }

    Ok(ResolvedClientIp {
        ip: peer_ip,
        via_loopback_proxy: false,
    })
}

fn verify_proxy_user_login(
    headers: &axum::http::HeaderMap,
    peer: &TailscalePeer,
) -> Result<(), &'static str> {
    for val in headers.get_all("tailscale-user-login") {
        let header_login = val
            .to_str()
            .map_err(|_| "invalid non-UTF-8 Tailscale-User-Login header")?
            .trim();
        let peer_login = peer.login_name.trim();
        if header_login.is_empty()
            || peer_login.is_empty()
            || !header_login.eq_ignore_ascii_case(peer_login)
        {
            return Err("Tailscale-User-Login header does not match whois identity");
        }
    }
    Ok(())
}

/// Axum middleware enforcing Tailscale `whois`, device allowlist, and same-origin CSRF.
pub async fn tailscale_auth_middleware(
    State(auth): State<Arc<AuthConfig>>,
    mut req: Request,
    next: Next,
) -> Response {
    // 1. Local mode-0600 Unix control socket peer (CLI) is OS-authenticated.
    if req.extensions().get::<LocalUnixPeer>().is_some() {
        return next.run(req).await;
    }

    // 2. Enforce same-origin CSRF guard on all mutating HTTP verbs.
    if is_mutating_method(req.method()) {
        if let Err(reason) = check_same_origin_csrf(req.headers()) {
            return (
                StatusCode::FORBIDDEN,
                axum::Json(serde_json::json!({ "error": reason })),
            )
                .into_response();
        }
    }

    // 3. Test-only localhost bypass (strictly `#[cfg(test)]`).
    #[cfg(test)]
    if auth.test_bypass_localhost {
        req.extensions_mut().insert(TailscalePeer {
            device_name: "test-localhost".to_string(),
            dns_name: "test-localhost.ts.net".to_string(),
            login_name: "test@local".to_string(),
            tailscale_ip: "127.0.0.1".to_string(),
        });
        return next.run(req).await;
    }

    // 4. Fail-closed Tailscale `whois` + device allowlist verification.
    let resolved = match extract_client_ip(&req, &auth) {
        Ok(r) => r,
        Err(reason) => {
            return (
                StatusCode::FORBIDDEN,
                axum::Json(serde_json::json!({ "error": reason })),
            )
                .into_response();
        }
    };

    let peer = match auth.verifier.whois(resolved.ip).await {
        Ok(p) => p,
        Err(reason) => {
            return (
                StatusCode::FORBIDDEN,
                axum::Json(serde_json::json!({
                    "error": "tailscale_whois_denied",
                    "detail": reason,
                })),
            )
                .into_response();
        }
    };

    if resolved.via_loopback_proxy {
        if let Err(reason) = verify_proxy_user_login(req.headers(), &peer) {
            return (
                StatusCode::FORBIDDEN,
                axum::Json(serde_json::json!({
                    "error": "tailscale_user_login_mismatch",
                    "detail": reason,
                })),
            )
                .into_response();
        }
    }

    if !auth.is_device_allowed(&peer) {
        return (
            StatusCode::FORBIDDEN,
            axum::Json(serde_json::json!({
                "error": "device_not_allowed",
                "device": peer.device_name,
            })),
        )
            .into_response();
    }

    req.extensions_mut().insert(peer);
    next.run(req).await
}

#[cfg(test)]
mod tests {
    use std::net::{Ipv4Addr, Ipv6Addr};

    use axum::body::Body;
    use axum::middleware;
    use axum::routing::get;
    use axum::Router;
    use tower::ServiceExt;

    use super::*;

    struct MockWhois {
        allowed_ip: IpAddr,
        device_name: String,
        login_name: String,
    }

    #[async_trait]
    impl TailscaleWhoisVerifier for MockWhois {
        async fn whois(&self, ip: IpAddr) -> Result<TailscalePeer, String> {
            if ip == self.allowed_ip {
                Ok(TailscalePeer {
                    device_name: self.device_name.clone(),
                    dns_name: format!("{}.shire-mizar.ts.net", self.device_name),
                    login_name: self.login_name.clone(),
                    tailscale_ip: ip.to_string(),
                })
            } else {
                Err(format!("unknown tailnet peer {ip}"))
            }
        }
    }

    fn test_router(auth: AuthConfig) -> Router {
        Router::new()
            .route("/ping", get(|| async { StatusCode::OK }))
            .layer(middleware::from_fn_with_state(
                Arc::new(auth),
                tailscale_auth_middleware,
            ))
    }

    fn with_peer(mut req: axum::http::Request<Body>, ip: IpAddr) -> axum::http::Request<Body> {
        req.extensions_mut()
            .insert(ConnectInfo(SocketAddr::new(ip, 50000)));
        req
    }

    #[test]
    fn parses_tailscale_whois_payload() {
        let raw = r#"{
            "Node": {
                "Name": "desktop.shire-mizar.ts.net.",
                "ComputedName": "desktop"
            },
            "UserProfile": {
                "LoginName": "travis@example.com"
            }
        }"#;
        let peer = parse_whois_json(raw, IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17))).unwrap();
        assert_eq!(peer.device_name, "desktop");
        assert_eq!(peer.dns_name, "desktop.shire-mizar.ts.net");
        assert_eq!(peer.login_name, "travis@example.com");
    }

    #[test]
    fn csrf_guard_blocks_cross_origin_and_allows_same_origin() {
        let mut h = axum::http::HeaderMap::new();
        h.insert(
            header::HOST,
            "desktop.shire-mizar.ts.net:8642".parse().unwrap(),
        );
        h.insert(header::ORIGIN, "https://evil.example.com".parse().unwrap());
        assert!(check_same_origin_csrf(&h).is_err());

        h.insert(
            header::ORIGIN,
            "https://desktop.shire-mizar.ts.net:8642".parse().unwrap(),
        );
        assert!(check_same_origin_csrf(&h).is_ok());

        h.insert("sec-fetch-site", "cross-site".parse().unwrap());
        assert!(check_same_origin_csrf(&h).is_err());
    }

    #[tokio::test]
    async fn missing_peer_address_fails_closed_even_with_xff() {
        let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
        let verifier = Arc::new(MockWhois {
            allowed_ip,
            device_name: "desktop".to_string(),
            login_name: "travis@example.com".to_string(),
        });

        for trust_proxy in [false, true] {
            let app = test_router(
                AuthConfig::tailscale(verifier.clone(), vec!["desktop".to_string()])
                    .with_trust_loopback_proxy_headers(trust_proxy),
            );
            let req = axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17")
                .header("tailscale-user-login", "travis@example.com")
                .body(Body::empty())
                .unwrap();
            let res = app.oneshot(req).await.unwrap();
            assert_eq!(
                res.status(),
                StatusCode::FORBIDDEN,
                "missing ConnectInfo must fail closed (trust_proxy={trust_proxy})"
            );
        }
    }

    #[tokio::test]
    async fn spoofed_xff_from_loopback_rejected_when_proxy_trust_is_off() {
        let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
        let auth = AuthConfig::tailscale(
            Arc::new(MockWhois {
                allowed_ip,
                device_name: "desktop".to_string(),
                login_name: "travis@example.com".to_string(),
            }),
            vec!["desktop".to_string()],
        );
        assert!(!auth.trust_loopback_proxy_headers);
        let app = test_router(auth);

        for loopback in [
            IpAddr::V4(Ipv4Addr::LOCALHOST),
            IpAddr::V6(Ipv6Addr::LOCALHOST),
        ] {
            let req = with_peer(
                axum::http::Request::builder()
                    .uri("/ping")
                    .header("x-forwarded-for", "100.78.70.17")
                    .header("tailscale-user-login", "travis@example.com")
                    .body(Body::empty())
                    .unwrap(),
                loopback,
            );
            let res = app.clone().oneshot(req).await.unwrap();
            assert_eq!(
                res.status(),
                StatusCode::FORBIDDEN,
                "loopback XFF must be ignored when trust_loopback_proxy_headers is false ({loopback})"
            );
        }
    }

    #[tokio::test]
    async fn trusted_loopback_proxy_requires_valid_xff_whois_and_matching_login() {
        let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
        let auth = AuthConfig::tailscale(
            Arc::new(MockWhois {
                allowed_ip,
                device_name: "desktop".to_string(),
                login_name: "travis@example.com".to_string(),
            }),
            vec!["desktop".to_string()],
        )
        .with_trust_loopback_proxy_headers(true);
        let app = test_router(auth);
        let loopback = IpAddr::V4(Ipv4Addr::LOCALHOST);

        // 1. Valid XFF without Tailscale-User-Login -> allowed after whois succeeds.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::OK
        );

        // 2. Valid XFF + case-insensitive matching Tailscale-User-Login -> allowed.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17")
                .header("tailscale-user-login", "TRAVIS@Example.COM")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::OK
        );

        // 3. Valid XFF + mismatched Tailscale-User-Login -> rejected.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17")
                .header("tailscale-user-login", "intruder@example.com")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::FORBIDDEN
        );

        // 4. Loopback proxy request missing XFF -> rejected.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::FORBIDDEN
        );

        // 5. Loopback proxy request with invalid XFF -> rejected.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "not-an-ip")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::FORBIDDEN
        );

        // 6. Multi-hop XFF where remote client prepended allowed IP before real peer -> rejected.
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17, 100.78.70.99")
                .body(Body::empty())
                .unwrap(),
            loopback,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::FORBIDDEN
        );

        // 7. Non-loopback peer spoofing XFF even with proxy trust enabled -> rejected.
        let untrusted_peer = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 99));
        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .header("x-forwarded-for", "100.78.70.17")
                .body(Body::empty())
                .unwrap(),
            untrusted_peer,
        );
        assert_eq!(
            app.clone().oneshot(req).await.unwrap().status(),
            StatusCode::FORBIDDEN
        );
    }

    #[tokio::test]
    async fn direct_valid_tailscale_peer_allowed() {
        let allowed_ip = IpAddr::V4(Ipv4Addr::new(100, 78, 70, 17));
        let auth = AuthConfig::tailscale(
            Arc::new(MockWhois {
                allowed_ip,
                device_name: "desktop".to_string(),
                login_name: "travis@example.com".to_string(),
            }),
            vec!["desktop".to_string()],
        );
        let app = test_router(auth);

        let req = with_peer(
            axum::http::Request::builder()
                .uri("/ping")
                .body(Body::empty())
                .unwrap(),
            allowed_ip,
        );
        assert_eq!(app.oneshot(req).await.unwrap().status(), StatusCode::OK);
    }
}
