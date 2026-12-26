//! Strictly read-only HTTP GET/HEAD watch probe behind an injectable
//! [`HttpTransport`] trait and SSRF-safe URL/DNS validator ([`HostResolver`],
//! [`validate_public_url`]) so tests never make real network requests.

use std::net::{IpAddr, Ipv4Addr};
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use qm_core::{sha256_hex, ExternalIngressEnvelope, WatchProbeKind, WatchRecord};
use serde_json::{json, Value};
use url::{Host, Url};

use crate::connectors::{CommandRunner, TokioCommandRunner};
use crate::probes::{ProbeResult, WatchProbe};
use crate::runner::redact_secrets;

const DEFAULT_HTTP_PROBE_TIMEOUT: Duration = Duration::from_secs(15);

/// Injectable DNS host resolver used by [`validate_public_url`],
/// [`CommandHttpTransport`], [`crate::CurlWebPushTransport`], and
/// `POST /v1/push/subscribe` so unit/integration tests never require live DNS.
#[async_trait]
pub trait HostResolver: Send + Sync {
    async fn resolve(&self, host: &str, port: u16) -> Result<Vec<IpAddr>, String>;
}

/// Production [`HostResolver`] backed by `tokio::net::lookup_host`.
#[derive(Debug, Default, Clone, Copy)]
pub struct SystemHostResolver;

#[async_trait]
impl HostResolver for SystemHostResolver {
    async fn resolve(&self, host: &str, port: u16) -> Result<Vec<IpAddr>, String> {
        let addrs = tokio::net::lookup_host((host, port))
            .await
            .map_err(|e| format!("DNS resolution failed for {host:?}: {e}"))?;
        Ok(addrs.map(|sa| sa.ip()).collect())
    }
}

/// Validated, SSRF-checked public URL returned by [`validate_public_url`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ValidatedPublicUrl {
    pub url: Url,
    pub host: String,
    pub port: u16,
    pub resolved_ips: Vec<IpAddr>,
    pub is_ip_literal: bool,
}

impl ValidatedPublicUrl {
    /// Returns a `curl --resolve HOST:PORT:ADDR` argument pinning a validated
    /// domain name to its already-verified public IP (preventing DNS rebinding
    /// between validation and connection). Returns `None` for IP literals.
    pub fn curl_resolve_arg(&self) -> Option<String> {
        if self.is_ip_literal {
            return None;
        }
        let ip = self
            .resolved_ips
            .iter()
            .find(|ip| ip.is_ipv4())
            .copied()
            .or_else(|| self.resolved_ips.first().copied())?;
        let addr = match ip {
            IpAddr::V4(v4) => v4.to_string(),
            IpAddr::V6(v6) => format!("[{v6}]"),
        };
        Some(format!("{}:{}:{}", self.host, self.port, addr))
    }
}

/// Checks that `ip` is a globally routable public IP address, rejecting
/// loopback, RFC1918 private, link-local, unique-local, unspecified,
/// multicast, broadcast, CGNAT (`100.64.0.0/10`), and IPv4-mapped/NAT64
/// encodings of those ranges.
pub fn check_public_ip(ip: IpAddr) -> Result<(), &'static str> {
    match ip {
        IpAddr::V4(v4) => check_public_ipv4(v4),
        IpAddr::V6(v6) => {
            if let Some(mapped) = v6.to_ipv4_mapped() {
                return check_public_ipv4(mapped);
            }
            if v6.is_unspecified() {
                return Err("unspecified IPv6 address");
            }
            if v6.is_loopback() {
                return Err("loopback IPv6 address");
            }
            if let Some(compat) = v6.to_ipv4() {
                return check_public_ipv4(compat);
            }
            if v6.is_multicast() {
                return Err("multicast IPv6 address");
            }
            let segs = v6.segments();
            if (segs[0] & 0xfe00) == 0xfc00 {
                return Err("unique-local IPv6 address");
            }
            if (segs[0] & 0xffc0) == 0xfe80 {
                return Err("link-local IPv6 address");
            }
            if (segs[0] & 0xffc0) == 0xfec0 {
                return Err("site-local IPv6 address");
            }
            // NAT64 well-known prefix 64:ff9b::/96 embeds IPv4 in the final 32 bits.
            if segs[0] == 0x0064
                && segs[1] == 0xff9b
                && segs[2] == 0
                && segs[3] == 0
                && segs[4] == 0
                && segs[5] == 0
            {
                let embedded = Ipv4Addr::new(
                    (segs[6] >> 8) as u8,
                    segs[6] as u8,
                    (segs[7] >> 8) as u8,
                    segs[7] as u8,
                );
                return check_public_ipv4(embedded);
            }
            Ok(())
        }
    }
}

fn check_public_ipv4(v4: Ipv4Addr) -> Result<(), &'static str> {
    let octets = v4.octets();
    if v4.is_unspecified() || octets[0] == 0 {
        return Err("unspecified/this-network IPv4 address");
    }
    if v4.is_loopback() {
        return Err("loopback IPv4 address");
    }
    if v4.is_private() {
        return Err("private RFC1918 IPv4 address");
    }
    if v4.is_link_local() {
        return Err("link-local IPv4 address");
    }
    if octets[0] == 100 && (octets[1] & 0b1100_0000) == 64 {
        return Err("CGNAT/shared IPv4 address (100.64.0.0/10)");
    }
    if v4.is_multicast() {
        return Err("multicast IPv4 address");
    }
    if v4.is_broadcast() {
        return Err("broadcast IPv4 address");
    }
    if octets[0] >= 240 {
        return Err("reserved IPv4 address");
    }
    if octets[0] == 192 && octets[1] == 0 && octets[2] == 0 {
        return Err("IETF protocol assignment IPv4 address");
    }
    if octets[0] == 198 && (octets[1] == 18 || octets[1] == 19) {
        return Err("benchmarking IPv4 address");
    }
    Ok(())
}

fn raw_authority_contains_userinfo(raw: &str) -> bool {
    let Some((_, after_scheme)) = raw.split_once("://") else {
        return false;
    };
    let authority_end = after_scheme
        .find(['/', '?', '#'])
        .unwrap_or(after_scheme.len());
    after_scheme[..authority_end].contains('@')
}

/// Validates a URL against SSRF rules before any outbound request or subscription storage:
/// - Only `https` (when `https_only`) or `http`/`https` (otherwise)
/// - No control characters or embedded credentials (`user:pass@`, `user@`, `@`)
/// - Rejects `localhost` / `*.localhost`
/// - Rejects loopback, private RFC1918, link-local, unique-local, unspecified,
///   multicast, broadcast, and CGNAT IP literals and hostnames resolving to any of them.
pub async fn validate_public_url(
    raw: &str,
    https_only: bool,
    resolver: &dyn HostResolver,
) -> Result<ValidatedPublicUrl, String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("URL must not be empty".into());
    }
    if trimmed.chars().any(|c| c.is_control()) {
        return Err("URL must not contain control characters".into());
    }
    let parsed = Url::parse(trimmed).map_err(|e| format!("invalid URL: {e}"))?;
    let scheme = parsed.scheme();
    if https_only {
        if scheme != "https" {
            return Err(format!("URL must use https scheme, got {scheme:?}"));
        }
    } else if scheme != "http" && scheme != "https" {
        return Err(format!("URL must use http or https scheme, got {scheme:?}"));
    }

    if !parsed.username().is_empty()
        || parsed.password().is_some()
        || raw_authority_contains_userinfo(trimmed)
    {
        return Err("URL credentials/userinfo are forbidden".into());
    }

    let port = parsed
        .port_or_known_default()
        .ok_or_else(|| "URL missing port".to_string())?;
    let Some(host) = parsed.host() else {
        return Err("URL missing host".into());
    };

    match host {
        Host::Ipv4(v4) => {
            check_public_ip(IpAddr::V4(v4))
                .map_err(|reason| format!("refused SSRF target {v4}: {reason}"))?;
            Ok(ValidatedPublicUrl {
                host: v4.to_string(),
                port,
                resolved_ips: vec![IpAddr::V4(v4)],
                is_ip_literal: true,
                url: parsed,
            })
        }
        Host::Ipv6(v6) => {
            check_public_ip(IpAddr::V6(v6))
                .map_err(|reason| format!("refused SSRF target [{v6}]: {reason}"))?;
            Ok(ValidatedPublicUrl {
                host: format!("[{v6}]"),
                port,
                resolved_ips: vec![IpAddr::V6(v6)],
                is_ip_literal: true,
                url: parsed,
            })
        }
        Host::Domain(domain) => {
            let norm = domain.trim_end_matches('.').to_ascii_lowercase();
            if norm.is_empty() {
                return Err("URL host must not be empty".into());
            }
            if norm == "localhost"
                || norm.ends_with(".localhost")
                || norm == "localhost.localdomain"
            {
                return Err(format!(
                    "refused SSRF target {norm:?}: localhost is forbidden"
                ));
            }
            let ips = resolver.resolve(&norm, port).await?;
            if ips.is_empty() {
                return Err(format!("host {norm:?} resolved to no IP addresses"));
            }
            for &ip in &ips {
                check_public_ip(ip).map_err(|reason| {
                    format!("refused SSRF target {norm:?} (resolved to {ip}): {reason}")
                })?;
            }
            Ok(ValidatedPublicUrl {
                host: norm,
                port,
                resolved_ips: ips,
                is_ip_literal: false,
                url: parsed,
            })
        }
    }
}

/// Response returned by an [`HttpTransport`] read-only probe.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HttpResponse {
    pub status_code: u16,
    pub etag: Option<String>,
    pub body: String,
}

/// Strictly read-only HTTP transport (`GET` or `HEAD` only).
#[async_trait]
pub trait HttpTransport: Send + Sync {
    async fn fetch_readonly(
        &self,
        url: &str,
        method: &str,
        timeout: Duration,
    ) -> Result<HttpResponse, String>;
}

/// Production read-only HTTP transport backed by `curl` via [`CommandRunner`],
/// guarded by [`validate_public_url`] with redirects disabled (`--max-redirs 0`, no `-L`).
#[derive(Clone)]
pub struct CommandHttpTransport {
    curl_bin: String,
    runner: Arc<dyn CommandRunner>,
    resolver: Arc<dyn HostResolver>,
}

impl Default for CommandHttpTransport {
    fn default() -> Self {
        Self::new("curl")
    }
}

impl CommandHttpTransport {
    pub fn new(curl_bin: impl Into<String>) -> Self {
        Self::with_runner(curl_bin, Arc::new(TokioCommandRunner))
    }

    pub fn with_runner(curl_bin: impl Into<String>, runner: Arc<dyn CommandRunner>) -> Self {
        Self::with_runner_and_resolver(curl_bin, runner, Arc::new(SystemHostResolver))
    }

    pub fn with_runner_and_resolver(
        curl_bin: impl Into<String>,
        runner: Arc<dyn CommandRunner>,
        resolver: Arc<dyn HostResolver>,
    ) -> Self {
        Self {
            curl_bin: curl_bin.into(),
            runner,
            resolver,
        }
    }
}

#[async_trait]
impl HttpTransport for CommandHttpTransport {
    async fn fetch_readonly(
        &self,
        url: &str,
        method: &str,
        timeout: Duration,
    ) -> Result<HttpResponse, String> {
        let m = method.trim().to_ascii_uppercase();
        if m != "GET" && m != "HEAD" {
            return Err(format!(
                "http watch probe is strictly read-only (GET/HEAD); refused method {m:?}"
            ));
        }

        let validated = validate_public_url(url, false, self.resolver.as_ref()).await?;

        let max_secs = timeout.as_secs().max(1).to_string();
        let mut argv = vec![
            "-sS".into(),
            "--proto".into(),
            "=http,https".into(),
            "--max-redirs".into(),
            "0".into(),
            "--max-time".into(),
            max_secs,
        ];
        if let Some(resolve_arg) = validated.curl_resolve_arg() {
            argv.push("--resolve".into());
            argv.push(resolve_arg);
        }
        argv.push("-w".into());
        argv.push("\n__QM_HTTP_STATUS__:%{http_code}".into());
        if m == "HEAD" {
            argv.push("-I".into());
        } else {
            argv.push("-X".into());
            argv.push("GET".into());
        }
        argv.push("--".into());
        argv.push(validated.url.to_string());

        let out = self.runner.run(&self.curl_bin, &argv, timeout).await?;
        if out.timed_out {
            return Err(format!("http probe timed out: {}", out.stderr));
        }
        if out.status_code != 0 {
            return Err(format!(
                "curl exited {}: {}",
                out.status_code,
                redact_secrets(out.stderr.trim())
            ));
        }

        let (body, status_code) = match out.stdout.rsplit_once("\n__QM_HTTP_STATUS__:") {
            Some((b, code)) => (b.to_string(), code.trim().parse::<u16>().unwrap_or(0)),
            None => (out.stdout, 200),
        };

        Ok(HttpResponse {
            status_code,
            etag: None,
            body,
        })
    }
}

/// Read-only `http` probe supporting `expect_status`, `contains`, or body-hash change detection.
#[derive(Clone)]
pub struct HttpProbe {
    timeout: Duration,
    transport: Arc<dyn HttpTransport>,
}

impl HttpProbe {
    pub fn new(transport: Arc<dyn HttpTransport>) -> Self {
        Self {
            timeout: DEFAULT_HTTP_PROBE_TIMEOUT,
            transport,
        }
    }
}

#[async_trait]
impl WatchProbe for HttpProbe {
    fn probe_kind(&self) -> WatchProbeKind {
        WatchProbeKind::Http
    }

    async fn probe(&self, watch: &WatchRecord, _now: SystemTime) -> ProbeResult {
        let Some(url) = watch
            .probe_spec_json
            .get("url")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return ProbeResult::Error {
                message: "http spec missing `url`".into(),
            };
        };
        let method = watch
            .probe_spec_json
            .get("method")
            .and_then(Value::as_str)
            .unwrap_or("GET")
            .trim()
            .to_ascii_uppercase();
        if method != "GET" && method != "HEAD" {
            return ProbeResult::Error {
                message: format!("http watch probe refuses mutating method {method:?}"),
            };
        }

        let resp = match self
            .transport
            .fetch_readonly(url, &method, self.timeout)
            .await
        {
            Ok(r) => r,
            Err(e) => {
                return ProbeResult::Error {
                    message: redact_secrets(&e),
                };
            }
        };

        let body_sha256 = sha256_hex(resp.body.as_bytes());
        let next_cursor = json!({
            "status_code": resp.status_code,
            "etag": resp.etag,
            "body_sha256": body_sha256,
        });
        let evidence = json!({
            "url": url,
            "method": method,
            "status_code": resp.status_code,
            "etag": resp.etag,
            "body_sha256": body_sha256,
        });

        let expect_status = watch
            .probe_spec_json
            .get("expect_status")
            .and_then(Value::as_u64)
            .map(|n| n as u16);
        let contains = watch
            .probe_spec_json
            .get("contains")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty());

        let prev_hash = watch.cursor_json.get("body_sha256").and_then(Value::as_str);
        let prev_status = watch
            .cursor_json
            .get("status_code")
            .and_then(Value::as_u64)
            .map(|n| n as u16);

        let matched = if expect_status.is_some() || contains.is_some() {
            let status_ok = expect_status.is_none_or(|s| resp.status_code == s);
            let body_ok = contains.is_none_or(|needle| resp.body.contains(needle));
            status_ok && body_ok
        } else {
            prev_hash.is_some_and(|p| p != body_sha256)
                || prev_status.is_some_and(|p| p != resp.status_code)
        };

        if !matched {
            return ProbeResult::NotMet {
                next_cursor,
                summary: format!("HTTP {url} status={} unchanged", resp.status_code),
                evidence_json: evidence,
                next_check_override_secs: None,
            };
        }

        let snippet: String = redact_secrets(&resp.body).chars().take(500).collect();
        ProbeResult::Triggered {
            next_cursor,
            summary: format!("HTTP {url} matched (status={})", resp.status_code),
            evidence_json: evidence,
            ingress_envelopes: vec![ExternalIngressEnvelope {
                source: "http".into(),
                item_id: url.to_string(),
                author: String::new(),
                timestamp: String::new(),
                content: format!("HTTP {} from {url}\n{snippet}", resp.status_code),
            }],
            next_check_override_secs: None,
        }
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::sync::Mutex;

    use super::*;
    use crate::connectors::CommandOutput;

    struct FakeResolver {
        records: HashMap<String, Vec<IpAddr>>,
    }

    impl FakeResolver {
        fn new(entries: &[(&str, Vec<IpAddr>)]) -> Self {
            Self {
                records: entries
                    .iter()
                    .map(|(k, v)| ((*k).to_string(), v.clone()))
                    .collect(),
            }
        }
    }

    #[async_trait]
    impl HostResolver for FakeResolver {
        async fn resolve(&self, host: &str, _port: u16) -> Result<Vec<IpAddr>, String> {
            self.records
                .get(host)
                .cloned()
                .ok_or_else(|| format!("nxdomain: {host}"))
        }
    }

    struct RecordingRunner {
        calls: Mutex<Vec<(String, Vec<String>)>>,
    }

    impl RecordingRunner {
        fn new() -> Self {
            Self {
                calls: Mutex::new(Vec::new()),
            }
        }
    }

    #[async_trait]
    impl CommandRunner for RecordingRunner {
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
                status_code: 0,
                stdout: "ok\n__QM_HTTP_STATUS__:200".into(),
                stderr: String::new(),
                timed_out: false,
            })
        }
    }

    #[tokio::test]
    async fn command_http_transport_rejects_ssrf_targets_and_allows_public_literals() {
        let resolver = Arc::new(FakeResolver::new(&[
            ("internal.example", vec!["10.0.0.42".parse().unwrap()]),
            (
                "mixed.example",
                vec![
                    "93.184.216.34".parse().unwrap(),
                    "127.0.0.1".parse().unwrap(),
                ],
            ),
            ("public.example", vec!["93.184.216.34".parse().unwrap()]),
        ]));
        let runner = Arc::new(RecordingRunner::new());
        let transport = CommandHttpTransport::with_runner_and_resolver(
            "curl",
            runner.clone(),
            resolver.clone(),
        );

        let rejected_urls = [
            "http://127.0.0.1/admin",
            "http://localhost/admin",
            "http://sub.localhost/admin",
            "http://10.0.0.1/internal",
            "http://172.16.0.1/internal",
            "http://192.168.1.1/router",
            "http://169.254.169.254/latest/meta-data/",
            "http://100.64.0.1/tailnet",
            "http://0.0.0.0/",
            "http://224.0.0.1/",
            "http://[::1]/secret",
            "http://[fc00::1]/ula",
            "http://[fe80::1]/link-local",
            "http://[::]/unspec",
            "http://[ff02::1]/multicast",
            "http://[::ffff:127.0.0.1]/mapped",
            "https://user:pass@93.184.216.34/secret",
            "https://user@93.184.216.34/secret",
            "https://@93.184.216.34/secret",
            "file:///etc/passwd",
            "https://internal.example/data",
            "https://mixed.example/data",
        ];

        for bad in rejected_urls {
            let err = transport
                .fetch_readonly(bad, "GET", Duration::from_secs(5))
                .await
                .expect_err(&format!("expected SSRF rejection for {bad}"));
            assert!(
                !err.is_empty(),
                "expected non-empty rejection message for {bad}"
            );
        }
        assert!(
            runner.calls.lock().unwrap().is_empty(),
            "curl must never be invoked for rejected SSRF URLs"
        );

        // Mutating method still refused even on public URL.
        assert!(transport
            .fetch_readonly(
                "https://93.184.216.34/health",
                "POST",
                Duration::from_secs(5)
            )
            .await
            .is_err());

        // Allowed public IPv4 literal.
        let resp = transport
            .fetch_readonly(
                "https://93.184.216.34/health",
                "GET",
                Duration::from_secs(5),
            )
            .await
            .expect("public IPv4 literal should succeed");
        assert_eq!(resp.status_code, 200);
        assert_eq!(resp.body, "ok");

        // Allowed public IPv6 literal.
        let resp_v6 = transport
            .fetch_readonly(
                "https://[2606:4700:4700::1111]/health",
                "HEAD",
                Duration::from_secs(5),
            )
            .await
            .expect("public IPv6 literal should succeed");
        assert_eq!(resp_v6.status_code, 200);

        // Allowed public domain resolving to public IP gets pinned with `--resolve` and never uses `-L`.
        let resp_dom = transport
            .fetch_readonly(
                "https://public.example/status",
                "GET",
                Duration::from_secs(5),
            )
            .await
            .expect("public domain should succeed");
        assert_eq!(resp_dom.status_code, 200);

        let calls = runner.calls.lock().unwrap();
        assert_eq!(calls.len(), 3);
        for (_, argv) in calls.iter() {
            assert!(
                !argv.iter().any(|a| a == "-L" || a == "--location"),
                "curl must not follow redirects blindly: {argv:?}"
            );
            assert!(argv.windows(2).any(|w| w == ["--proto", "=http,https"]));
            assert!(argv.windows(2).any(|w| w == ["--max-redirs", "0"]));
            assert!(argv.iter().any(|a| a == "--"));
        }
        assert!(calls[2]
            .1
            .windows(2)
            .any(|w| w == ["--resolve", "public.example:443:93.184.216.34"]));
    }

    #[tokio::test]
    async fn validate_public_url_enforces_https_only_for_push_endpoints() {
        let resolver = FakeResolver::new(&[
            ("push.example", vec!["93.184.216.34".parse().unwrap()]),
            ("local.example", vec!["192.168.1.50".parse().unwrap()]),
        ]);

        assert!(
            validate_public_url("http://93.184.216.34/push", true, &resolver)
                .await
                .is_err()
        );
        assert!(
            validate_public_url("https://127.0.0.1/push", true, &resolver)
                .await
                .is_err()
        );
        assert!(
            validate_public_url("https://local.example/push", true, &resolver)
                .await
                .is_err()
        );
        assert!(
            validate_public_url("https://user:pass@93.184.216.34/push", true, &resolver)
                .await
                .is_err()
        );
        let ok = validate_public_url("https://push.example/sub/1", true, &resolver)
            .await
            .expect("https public endpoint should pass");
        assert_eq!(ok.host, "push.example");
    }
}
