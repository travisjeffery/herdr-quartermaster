//! Embedded zero-CDN PWA assets for Quartermaster Desk.

pub const INDEX_HTML_TEMPLATE: &str = include_str!("../web/index.html");
pub const APP_CSS: &str = include_str!("../web/app.css");
pub const MODEL_JS: &str = include_str!("../web/model.js");
pub const APP_JS: &str = include_str!("../web/app.js");
pub const SW_JS: &str = include_str!("../web/sw.js");
pub const MANIFEST_JSON: &str = include_str!("../web/manifest.webmanifest");
pub const ICON_SVG: &str = include_str!("../web/icon.svg");

/// Generates a 128-bit random lowercase hex CSP nonce per request.
pub fn generate_csp_nonce() -> String {
    let mut buf = [0u8; 16];
    getrandom::fill(&mut buf).expect("OS randomness for CSP nonce");
    hex::encode(buf)
}

/// Renders `index.html` with the per-request CSP nonce substituted.
pub fn render_index_html(nonce: &str) -> String {
    INDEX_HTML_TEMPLATE.replace("{{NONCE}}", nonce)
}

/// Builds a strict zero-CDN Content-Security-Policy header bound to `nonce`.
pub fn build_csp_header(nonce: &str) -> String {
    format!(
        "default-src 'none'; \
         script-src 'nonce-{nonce}'; \
         worker-src 'self'; \
         style-src 'nonce-{nonce}'; \
         img-src 'self' data:; \
         connect-src 'self'; \
         manifest-src 'self'; \
         base-uri 'none'; \
         form-action 'self'; \
         frame-ancestors 'none'"
    )
}
