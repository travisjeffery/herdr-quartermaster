use sha2::{Digest, Sha256};

use crate::error::DomainError;

pub const TASK_ID_PREFIX: &str = "t";
pub const TASK_SHORT_ID_LEN: usize = 6;
pub const TASK_ID_ATTEMPTS: usize = 12;
pub const EXTERNAL_DEP_PREFIX: &str = "external:";

const SHORT_ID_ALPHABET: &[u8] = b"0123456789abcdefghijklmnopqrstuvwxyz";

/// Reports whether `id` is a valid task identifier (`^[A-Za-z0-9][A-Za-z0-9._-]*$`,
/// 1..=128 bytes). Accepts both newly generated flat `t-<6>` IDs and imported
/// historical IDs verbatim.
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

/// Validates and trims a task identifier.
pub fn require_task_id(id: &str, what: &str) -> Result<String, DomainError> {
    let trimmed = id.trim();
    if trimmed.is_empty() {
        return Err(DomainError::InvalidInput(format!("{what} is required")));
    }
    if !valid_task_id(trimmed) {
        return Err(DomainError::InvalidInput(format!(
            "invalid {what} {trimmed:?}"
        )));
    }
    Ok(trimmed.to_string())
}

/// Trims, validates, and deduplicates labels while preserving order.
pub fn clean_labels(labels: &[String]) -> Result<Vec<String>, DomainError> {
    let mut out = Vec::new();
    for raw in labels {
        let l = raw.trim();
        if l.is_empty() {
            continue;
        }
        if l.contains(['\n', '\r', '\0']) {
            return Err(DomainError::InvalidInput(format!("invalid label {l:?}")));
        }
        if !out.iter().any(|existing| existing == l) {
            out.push(l.to_string());
        }
    }
    Ok(out)
}

/// Generates a flat opaque task ID of the form `t-<6 base36>`.
pub fn generate_task_id() -> Result<String, DomainError> {
    let short = short_id_with_rng(|buf| {
        getrandom::fill(buf)
            .map_err(|e| DomainError::InvalidInput(format!("randomness failed: {e}")))
    })?;
    Ok(format!("{TASK_ID_PREFIX}-{short}"))
}

/// Generates a 6-character base36 short ID using unbiased rejection sampling.
pub fn short_id_with_rng<F>(mut fill: F) -> Result<String, DomainError>
where
    F: FnMut(&mut [u8]) -> Result<(), DomainError>,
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

/// Mints a protocol ID of the form `<kind>-<12 lowercase hex>` (`lse-…`, `evt-…`, `vrd-…`, `dec-…`).
pub fn mint_protocol_id(kind: &str) -> Result<String, DomainError> {
    let mut buf = [0u8; 6];
    getrandom::fill(&mut buf)
        .map_err(|e| DomainError::InvalidInput(format!("randomness failed: {e}")))?;
    Ok(format!("{kind}-{}", hex::encode(buf)))
}

/// Validates a lease resource name (`^[a-z][a-z0-9_.:/-]{0,95}$`).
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

/// Validates a lease identifier (`^lse-[0-9a-f]{12}$`).
pub fn is_valid_lease_id(id: &str) -> bool {
    is_prefixed_hex12(id, "lse-")
}

/// Validates a close verdict identifier (`^vrd-[0-9a-f]{12}$`).
pub fn is_valid_verdict_id(id: &str) -> bool {
    is_prefixed_hex12(id, "vrd-")
}

/// Validates a sibling message identifier (`^msg-[0-9a-f]{12}$`).
pub fn is_valid_message_id(id: &str) -> bool {
    is_prefixed_hex12(id, "msg-")
}

/// Validates an operator decision identifier (`^dec-[0-9a-f]{12}$`).
pub fn is_valid_decision_id(id: &str) -> bool {
    is_prefixed_hex12(id, "dec-")
}

/// Validates a 40-character lowercase hexadecimal Git commit / context SHA.
pub fn is_valid_head_sha(sha: &str) -> bool {
    sha.len() == 40
        && sha
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates a schedule name (`^[a-z0-9][a-z0-9_-]*$`, 1..=64 bytes).
pub fn is_valid_schedule_name(name: &str) -> bool {
    let bytes = name.as_bytes();
    if bytes.is_empty() || bytes.len() > 64 {
        return false;
    }
    if !(bytes[0].is_ascii_lowercase() || bytes[0].is_ascii_digit()) {
        return false;
    }
    bytes[1..]
        .iter()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
}

/// Maps a normalized file claim path onto a valid `qm.leases.resource` name
/// (`file:<16-char lowercase sha256 prefix>`).
pub fn file_claim_resource(clean_path: &str) -> String {
    let mut hasher = Sha256::new();
    hasher.update(b"qm:file_claim:v1:");
    hasher.update(clean_path.as_bytes());
    let digest = hex::encode(hasher.finalize());
    format!("file:{}", &digest[..16])
}

fn is_prefixed_hex12(id: &str, prefix: &str) -> bool {
    let Some(hex_part) = id.strip_prefix(prefix) else {
        return false;
    };
    hex_part.len() == 12
        && hex_part
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

/// Validates a client idempotency key (`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`).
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

/// Deterministic 64-bit advisory lock key for Postgres `pg_advisory_xact_lock`.
pub fn advisory_lock_id(namespace: &str, key: &str) -> i64 {
    let mut hasher = Sha256::new();
    hasher.update(b"qm:v1:");
    hasher.update(namespace.as_bytes());
    hasher.update(b":");
    hasher.update(key.as_bytes());
    let digest = hasher.finalize();
    let mut bytes = [0u8; 8];
    bytes.copy_from_slice(&digest[..8]);
    i64::from_be_bytes(bytes)
}

/// Lexical path cleaning for POSIX paths (collapses `//`, resolves `.` and `..`).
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
    fn generates_flat_opaque_task_ids() {
        let id = generate_task_id().unwrap();
        assert!(id.starts_with("t-"));
        assert_eq!(id.len(), 2 + TASK_SHORT_ID_LEN);
        assert!(valid_task_id(&id));
    }

    #[test]
    fn valid_task_id_accepts_flat_and_imported_legacy_ids() {
        assert!(valid_task_id("t-a7k92m"));
        assert!(valid_task_id("backend-pplrz.50.1"));
        assert!(valid_task_id("herdr-quartermaster-1sxoa"));
        assert!(!valid_task_id(""));
        assert!(!valid_task_id("../evil"));
        assert!(!valid_task_id("bad space"));
        assert!(!valid_task_id(&"a".repeat(129)));
    }

    #[test]
    fn lease_and_key_validators() {
        assert!(is_valid_lease_resource("iac:example-stack"));
        assert!(is_valid_lease_resource("deploy:svc_1/prod.v2"));
        assert!(!is_valid_lease_resource("IAC:Bad"));
        assert!(!is_valid_lease_resource(""));

        assert!(is_valid_lease_id("lse-0123456789ab"));
        assert!(!is_valid_lease_id("lse-0123456789AB"));
        assert!(!is_valid_lease_id("not-an-id"));

        assert!(is_valid_verdict_id("vrd-0123456789ab"));
        assert!(!is_valid_verdict_id("lse-0123456789ab"));

        assert!(is_valid_idempotency_key("release-ci-1"));
        assert!(!is_valid_idempotency_key("-bad"));
    }

    #[test]
    fn short_id_rejection_sampling_deterministic() {
        let id = short_id_with_rng(|buf| {
            buf.fill(0);
            Ok(())
        })
        .unwrap();
        assert_eq!(id, "000000");
    }
}
