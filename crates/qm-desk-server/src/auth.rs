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
            #[cfg(test)]
            test_bypass_localhost: false,
        }
    }

    #[cfg(test)]
    pub fn test_localhost_bypass() -> Self {
        Self {
            verifier: Arc::new(UnixTailscaleWhois::new("/nonexistent")),
            allowed_devices: Vec::new(),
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

fn extract_client_ip(req: &Request) -> Option<IpAddr> {
    let peer_ip = req
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()
        .map(|ci| ci.0.ip());

    // When proxied by `tailscale serve` over loopback, trust the first X-Forwarded-For IP.
    if peer_ip.map(|ip| ip.is_loopback()).unwrap_or(true) {
        if let Some(xff) = req
            .headers()
            .get("x-forwarded-for")
            .and_then(|v| v.to_str().ok())
        {
            if let Some(first) = xff.split(',').next().map(str::trim) {
                if let Ok(ip) = first.parse::<IpAddr>() {
                    return Some(ip);
                }
            }
        }
    }
    peer_ip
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
    let Some(client_ip) = extract_client_ip(&req) else {
        return (
            StatusCode::FORBIDDEN,
            axum::Json(serde_json::json!({ "error": "missing peer IP for Tailscale whois" })),
        )
            .into_response();
    };

    let peer = match auth.verifier.whois(client_ip).await {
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
    use std::net::Ipv4Addr;

    use super::*;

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
}
