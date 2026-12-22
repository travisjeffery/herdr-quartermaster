use sha2::{Digest, Sha256};

use crate::error::StoreError;

pub const FALLBACK_TASK_ID_PREFIX: &str = "t";
pub const MAX_TASK_ID_PREFIX_LEN: usize = 24;
pub const TASK_SHORT_ID_LEN: usize = 5;
pub const TASK_ID_ATTEMPTS: usize = 12;
pub const EXTERNAL_DEP_PREFIX: &str = "external:";
pub const REPO_LABEL_PREFIX: &str = "repo:";

const SHORT_ID_ALPHABET: &[u8] = b"0123456789abcdefghijklmnopqrstuvwxyz";

/// Reports whether `id` matches Go's `store.ValidTaskID`
/// (`^[A-Za-z0-9][A-Za-z0-9._-]*$`, 1..=128 bytes).
pub fn valid_task_id(id: &str) -> bool {
    if id.is_empty() || id.len() > 128 {
        return false;
    }
    let bytes = id.as_bytes();
    if !bytes[0].is_ascii_alphanumeric() {
        return false;
    }
    bytes[1..]
        .iter()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
}

/// Validates and trims a task identifier, returning `InvalidInput` if empty or malformed.
pub fn require_task_id(id: &str, what: &str) -> Result<String, StoreError> {
    let trimmed = id.trim();
    if trimmed.is_empty() {
        return Err(StoreError::InvalidInput(format!("{what} is required")));
    }
    if !valid_task_id(trimmed) {
        return Err(StoreError::InvalidInput(format!(
            "invalid {what} {trimmed:?}"
        )));
    }
    Ok(trimmed.to_string())
}

/// Reports whether `s` matches Go's `herdrNameRE` (`^[a-z][a-z0-9_-]*$`).
pub fn is_valid_herdr_name(s: &str) -> bool {
    let bytes = s.as_bytes();
    if bytes.is_empty() || !bytes[0].is_ascii_lowercase() {
        return false;
    }
    bytes[1..]
        .iter()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
}

/// Exact port of Go's `store.NormalizeTaskIDPrefix`: lowercases `raw` and maps
/// it onto `[a-z0-9-]`, dropping bytes before the first ASCII letter,
/// collapsing runs of `-`, truncating to 24 bytes, and trimming trailing `-`.
pub fn normalize_task_id_prefix(raw: &str) -> String {
    let mut out = String::new();
    let mut dash = false;
    for r in raw.to_lowercase().chars() {
        match r {
            'a'..='z' => {
                out.push(r);
                dash = false;
            }
            '0'..='9' => {
                if out.is_empty() {
                    continue;
                }
                out.push(r);
                dash = false;
            }
            _ => {
                if out.is_empty() || dash {
                    continue;
                }
                out.push('-');
                dash = true;
            }
        }
    }
    if out.len() > MAX_TASK_ID_PREFIX_LEN {
        out.truncate(MAX_TASK_ID_PREFIX_LEN);
    }
    while out.ends_with('-') {
        out.pop();
    }
    out
}

/// Picks the generated ID prefix: normalized `explicit`, else normalized
/// `repo_key`, else `"t"`.
pub fn id_prefix(explicit: Option<&str>, repo_key: Option<&str>) -> String {
    if let Some(exp) = explicit {
        let norm = normalize_task_id_prefix(exp);
        if !norm.is_empty() {
            return norm;
        }
    }
    if let Some(repo) = repo_key {
        let norm = normalize_task_id_prefix(repo);
        if !norm.is_empty() {
            return norm;
        }
    }
    FALLBACK_TASK_ID_PREFIX.to_string()
}

/// Returns the trimmed key of the first non-empty `repo:<key>` label.
pub fn repo_key_from_labels(labels: &[String]) -> Option<String> {
    for raw in labels {
        let trimmed = raw.trim();
        if let Some(rest) = trimmed.strip_prefix(REPO_LABEL_PREFIX) {
            let key = rest.trim();
            if !key.is_empty() {
                return Some(key.to_string());
            }
        }
    }
    None
}

/// Trims, validates, and deduplicates labels while preserving order.
pub fn clean_labels(labels: &[String]) -> Result<Vec<String>, StoreError> {
    let mut out = Vec::new();
    for raw in labels {
        let l = raw.trim();
        if l.is_empty() {
            continue;
        }
        if l.contains(['\n', '\r', '\0']) {
            return Err(StoreError::InvalidInput(format!("invalid label {l:?}")));
        }
        if !out.iter().any(|existing| existing == l) {
            out.push(l.to_string());
        }
    }
    Ok(out)
}

/// Generates a 5-character base36 short ID using rejection sampling identical to
/// Go's `TaskStore.shortID`.
pub fn generate_short_id() -> Result<String, StoreError> {
    short_id_with_rng(|buf| {
        getrandom::fill(buf)
            .map_err(|e| StoreError::InvalidInput(format!("randomness failed: {e}")))
    })
}

/// Generates a 5-character base36 short ID from a caller-provided random byte
/// source (exposed for deterministic collision-retry tests).
pub fn short_id_with_rng<F>(mut fill: F) -> Result<String, StoreError>
where
    F: FnMut(&mut [u8]) -> Result<(), StoreError>,
{
    let mut out = Vec::with_capacity(TASK_SHORT_ID_LEN);
    let mut buf = [0u8; 16];
    let limit = (256usize - (256 % SHORT_ID_ALPHABET.len())) as u8;
    while out.len() < TASK_SHORT_ID_LEN {
        fill(&mut buf)?;
        for &b in &buf {
            if b >= limit {
                continue;
            }
            out.push(SHORT_ID_ALPHABET[(b as usize) % SHORT_ID_ALPHABET.len()]);
            if out.len() == TASK_SHORT_ID_LEN {
                break;
            }
        }
    }
    Ok(String::from_utf8(out).expect("short ID alphabet is ASCII"))
}

/// Mints a protocol ID of the form `<kind>-<12 lowercase hex>` (e.g. `lse-…`, `evt-…`).
pub fn mint_protocol_id(kind: &str) -> Result<String, StoreError> {
    mint_tag(kind, 6)
}

/// Mints `<prefix>-<2*n_bytes lowercase hex>` from OS cryptographic randomness.
pub fn mint_tag(prefix: &str, n_bytes: usize) -> Result<String, StoreError> {
    let mut buf = vec![0u8; n_bytes];
    getrandom::fill(&mut buf)
        .map_err(|e| StoreError::InvalidInput(format!("randomness failed: {e}")))?;
    Ok(format!("{prefix}-{}", hex::encode(buf)))
}

/// Matches Go's `leaseResourceRE`: `^[a-z][a-z0-9_.:/-]{0,95}$`.
pub fn is_valid_lease_resource(resource: &str) -> bool {
    let bytes = resource.as_bytes();
    if bytes.is_empty() || bytes.len() > 96 {
        return false;
    }
    if !bytes[0].is_ascii_lowercase() {
        return false;
    }
    bytes[1..].iter().all(|b| {
        b.is_ascii_lowercase()
            || b.is_ascii_digit()
            || matches!(b, b'_' | b'.' | b':' | b'/' | b'-')
    })
}

/// Matches Go's `qmpValidID(qmpIDLease, id)`: `^lse-[0-9a-f]{12}$`.
pub fn is_valid_lease_id(id: &str) -> bool {
    let Some(hex_part) = id.strip_prefix("lse-") else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Matches Go's `qmpKeyRE`: `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`.
pub fn is_valid_idempotency_key(key: &str) -> bool {
    let bytes = key.as_bytes();
    if bytes.is_empty() || bytes.len() > 64 {
        return false;
    }
    if !bytes[0].is_ascii_alphanumeric() {
        return false;
    }
    bytes[1..]
        .iter()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
}

/// Escapes SQL `LIKE`/`ILIKE` metacharacters (`\`, `%`, `_`) using `\`.
pub fn escape_like(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '\\' | '%' | '_' => {
                out.push('\\');
                out.push(c);
            }
            _ => out.push(c),
        }
    }
    out
}

/// Deterministic 64-bit Postgres advisory lock key matching Go's `opxLockID`.
/// Sharing this exact hash lets Rust and Go writers serialize on the same
/// resource lock when both talk to the store during the strangler period.
pub fn opx_lock_id(key: &str) -> i64 {
    let mut hasher = Sha256::new();
    hasher.update(b"qm:opx:");
    hasher.update(key.as_bytes());
    let digest = hasher.finalize();
    let mut bytes = [0u8; 8];
    bytes.copy_from_slice(&digest[..8]);
    i64::from_be_bytes(bytes)
}

/// Lexical path cleaning matching Go's `filepath.Clean` for POSIX paths.
pub fn clean_posix_path(path: &str) -> String {
    if path.is_empty() {
        return ".".to_string();
    }
    let rooted = path.starts_with('/');
    let mut parts: Vec<&str> = Vec::new();
    for seg in path.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                if let Some(&last) = parts.last() {
                    if last != ".." {
                        parts.pop();
                    } else if !rooted {
                        parts.push("..");
                    }
                } else if !rooted {
                    parts.push("..");
                }
            }
            other => parts.push(other),
        }
    }
    if rooted {
        if parts.is_empty() {
            "/".to_string()
        } else {
            format!("/{}", parts.join("/"))
        }
    } else if parts.is_empty() {
        ".".to_string()
    } else {
        parts.join("/")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn valid_task_id_matches_go() {
        assert!(valid_task_id("t-abc12"));
        assert!(valid_task_id("backend-pplrz.50.1"));
        assert!(valid_task_id("A_0.b-c"));
        assert!(!valid_task_id(""));
        assert!(!valid_task_id("-abc"));
        assert!(!valid_task_id("../evil"));
        assert!(!valid_task_id("not an id"));
        assert!(!valid_task_id(&"a".repeat(129)));
        assert!(valid_task_id(&"a".repeat(128)));
    }

    #[test]
    fn normalize_and_id_prefix_match_go_tests() {
        // Mined from internal/store/postgres/tasks_test.go
        assert_eq!(normalize_task_id_prefix("  42 Main Space!! "), "main-space");
        assert_eq!(normalize_task_id_prefix("Org_A.Widgets"), "org-a-widgets");
        assert_eq!(normalize_task_id_prefix("123 ---"), "");
        assert_eq!(normalize_task_id_prefix("___"), "");
        assert_eq!(normalize_task_id_prefix("-x-"), "x");
        assert_eq!(
            normalize_task_id_prefix(&"abcdefghij".repeat(6)).len(),
            MAX_TASK_ID_PREFIX_LEN
        );

        assert_eq!(id_prefix(None, None), "t");
        assert_eq!(id_prefix(Some(""), Some("Org_A.Widgets")), "org-a-widgets");
        assert_eq!(id_prefix(Some("Work"), Some("repo")), "work");
        assert_eq!(id_prefix(Some("999"), Some("")), "t");
        assert_eq!(id_prefix(Some(""), Some("-x-")), "x");

        assert_eq!(
            repo_key_from_labels(&[
                "next".to_string(),
                "repo:".to_string(),
                "repo: main ".to_string(),
            ]),
            Some("main".to_string())
        );
    }

    #[test]
    fn lease_validators_match_go() {
        assert!(is_valid_lease_resource("iac:example-stack"));
        assert!(is_valid_lease_resource("deploy:svc_1/prod.v2"));
        assert!(!is_valid_lease_resource("IAC:Bad"));
        assert!(!is_valid_lease_resource(""));
        assert!(!is_valid_lease_resource("1abc"));
        assert!(!is_valid_lease_resource(&"a".repeat(97)));
        assert!(is_valid_lease_resource(&"a".repeat(96)));

        assert!(is_valid_lease_id("lse-0123456789ab"));
        assert!(!is_valid_lease_id("lse-0123456789AB"));
        assert!(!is_valid_lease_id("lse-01234"));
        assert!(!is_valid_lease_id("not-an-id"));

        assert!(is_valid_idempotency_key("release-ci-1"));
        assert!(!is_valid_idempotency_key(""));
        assert!(!is_valid_idempotency_key("-bad"));
        assert!(!is_valid_idempotency_key("bad space"));
        assert!(!is_valid_idempotency_key(&"k".repeat(65)));
    }

    #[test]
    fn short_id_rejection_sampling_matches_go() {
        let mut calls = 0usize;
        let fill_vals = [0u8, 1u8];
        let id = short_id_with_rng(|buf| {
            let v = fill_vals[calls.min(fill_vals.len() - 1)];
            calls += 1;
            buf.fill(v);
            Ok(())
        })
        .unwrap();
        assert_eq!(id, "00000");

        let generated = generate_short_id().unwrap();
        assert_eq!(generated.len(), TASK_SHORT_ID_LEN);
        assert!(generated
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit()));
    }

    #[test]
    fn clean_posix_path_matches_filepath_clean() {
        assert_eq!(clean_posix_path("/src/main/"), "/src/main");
        assert_eq!(clean_posix_path("/src//a/../main"), "/src/main");
        assert_eq!(clean_posix_path("/"), "/");
        assert_eq!(clean_posix_path("a/b/.."), "a");
        assert_eq!(clean_posix_path(""), ".");
    }
}
