//! Pure secret redaction helpers shared across traces, store loaders, and
//! assistant runtime surfaces.

use std::collections::BTreeMap;

use serde_json::{Map, Value};

const TOKEN_PREFIXES: &[(&str, usize)] = &[
    ("github_pat_", 12),
    ("ghp_", 12),
    ("gho_", 12),
    ("ghu_", 12),
    ("ghs_", 12),
    ("ghr_", 12),
    ("xoxb-", 12),
    ("xoxp-", 12),
    ("xoxa-", 12),
    ("xoxs-", 12),
    ("xoxr-", 12),
    ("lin_api_", 12),
    ("ntn_", 12),
    ("sk-", 16),
];

fn is_token_delimiter(b: u8) -> bool {
    b.is_ascii_whitespace()
        || matches!(
            b,
            b'"' | b'\'' | b',' | b'}' | b')' | b']' | b';' | b'>' | b'<'
        )
}

fn is_boundary_before(bytes: &[u8], idx: usize) -> bool {
    if idx == 0 {
        return true;
    }
    let prev = bytes[idx - 1];
    !(prev.is_ascii_alphanumeric() || prev == b'_')
}

/// Redacts sensitive token shapes (`qm_sess_<hex>`, `Bearer <token>`, and
/// common provider API token prefixes) before text is persisted or returned
/// via APIs/traces.
pub fn redact_secrets(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if input[i..].starts_with("qm_sess_") {
            let start = i + "qm_sess_".len();
            let mut end = start;
            while end < bytes.len() && bytes[end].is_ascii_hexdigit() {
                end += 1;
            }
            if end - start >= 16 {
                out.push_str("[REDACTED_QM_SESSION_TOKEN]");
                i = end;
                continue;
            }
        }
        if bytes.len() - i >= 7 && bytes[i..i + 7].eq_ignore_ascii_case(b"bearer ") {
            let start = i + 7;
            let mut end = start;
            while end < bytes.len() && !is_token_delimiter(bytes[end]) {
                end += 1;
            }
            if end - start >= 12 {
                out.push_str("Bearer [REDACTED]");
                i = end;
                continue;
            }
        }
        if is_boundary_before(bytes, i) {
            let mut matched = false;
            for &(prefix, min_rest) in TOKEN_PREFIXES {
                if input[i..].starts_with(prefix) {
                    let start = i + prefix.len();
                    let mut end = start;
                    while end < bytes.len() && !is_token_delimiter(bytes[end]) {
                        end += 1;
                    }
                    if end - start >= min_rest {
                        out.push_str("[REDACTED_TOKEN]");
                        i = end;
                        matched = true;
                        break;
                    }
                }
            }
            if matched {
                continue;
            }
        }
        let ch = input[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

/// Reports whether a JSON object key name is likely to hold a secret value,
/// excluding numeric LLM token-usage counters (`input_tokens`, `output_tokens`, etc.).
pub fn is_sensitive_json_key(key: &str, value: &Value) -> bool {
    let lower = key.to_ascii_lowercase();
    if value.is_number()
        && (lower == "input_tokens"
            || lower == "output_tokens"
            || lower == "total_tokens"
            || lower == "session_tokens"
            || lower.ends_with("_tokens")
            || lower.ends_with("_token_count"))
    {
        return false;
    }
    lower.contains("token")
        || lower.contains("secret")
        || lower.contains("password")
        || lower.contains("authorization")
        || lower.contains("api_key")
        || lower.contains("apikey")
        || lower.contains("private_key")
}

/// Recursively redacts secret/token patterns and sensitive keys from any JSON value.
pub fn redact_json_secrets(val: &Value) -> Value {
    match val {
        Value::String(s) => Value::String(redact_secrets(s)),
        Value::Array(items) => Value::Array(items.iter().map(redact_json_secrets).collect()),
        Value::Object(map) => {
            let mut out = Map::with_capacity(map.len());
            for (k, v) in map {
                if is_sensitive_json_key(k, v) {
                    out.insert(k.clone(), Value::String("[REDACTED]".to_string()));
                } else {
                    out.insert(k.clone(), redact_json_secrets(v));
                }
            }
            Value::Object(out)
        }
        other => other.clone(),
    }
}

/// Redacts all trace span attributes in place (preserving numeric LLM token counts).
pub fn redact_trace_attributes(attrs: &mut BTreeMap<String, Value>) {
    for (k, v) in attrs.iter_mut() {
        if is_sensitive_json_key(k, v) {
            *v = Value::String("[REDACTED]".to_string());
        } else {
            *v = redact_json_secrets(v);
        }
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn redact_secrets_strips_session_bearer_and_provider_tokens() {
        let sess = format!("qm_sess_{}", "ab".repeat(32));
        let text = format!(
            "sess={sess} auth=\"Bearer super_secret_token_123456\" gh=ghp_abcdef1234567890 slack=xoxb-123456789012-abcdef"
        );
        let clean = redact_secrets(&text);
        assert!(!clean.contains(&sess));
        assert!(!clean.contains("super_secret_token_123456"));
        assert!(!clean.contains("ghp_abcdef1234567890"));
        assert!(!clean.contains("xoxb-123456789012-abcdef"));
        assert!(clean.contains("[REDACTED_QM_SESSION_TOKEN]"));
        assert!(clean.contains("Bearer [REDACTED]"));
        assert!(clean.contains("[REDACTED_TOKEN]"));
    }

    #[test]
    fn redact_json_secrets_preserves_numeric_token_counts_and_redacts_secrets() {
        let sess = format!("qm_sess_{}", "cd".repeat(32));
        let raw = json!({
            "input_tokens": 450,
            "output_tokens": 120,
            "api_key": "sk-123456",
            "session_token": sess,
            "nested": {
                "note": format!("Authorization: Bearer my_secret_bearer_98765 and {sess}"),
                "items": [format!("prefix {sess} suffix")]
            }
        });
        let clean = redact_json_secrets(&raw);
        assert_eq!(clean["input_tokens"], json!(450));
        assert_eq!(clean["output_tokens"], json!(120));
        assert_eq!(clean["api_key"], json!("[REDACTED]"));
        assert_eq!(clean["session_token"], json!("[REDACTED]"));
        let note = clean["nested"]["note"].as_str().unwrap();
        assert!(!note.contains("my_secret_bearer_98765"));
        assert!(!note.contains(&sess));
        let item = clean["nested"]["items"][0].as_str().unwrap();
        assert!(!item.contains(&sess));
    }
}
