use serde::Serialize;
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};

use crate::error::DomainError;

pub const ENVELOPE_VERSION: i32 = 1;

/// Versioned immutable envelope hashed verbatim over sorted canonical JSON.
/// Future schema changes bump `v` instead of rewriting field names.
#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct VersionedEnvelope<T: Serialize> {
    pub v: i32,
    pub payload: T,
}

impl<T: Serialize> VersionedEnvelope<T> {
    pub fn v1(payload: T) -> Self {
        Self {
            v: ENVELOPE_VERSION,
            payload,
        }
    }

    pub fn canonical_sha256(&self) -> Result<String, DomainError> {
        let value = serde_json::to_value(self)
            .map_err(|e| DomainError::InvalidInput(format!("serialize envelope: {e}")))?;
        canonical_sha256(&value)
    }
}

/// Recursively sorts every JSON object's keys lexicographically and encodes
/// compact JSON, then returns the lowercase hex SHA-256 digest.
pub fn canonical_sha256(value: &Value) -> Result<String, DomainError> {
    let normalized = sort_json_keys(value);
    let encoded = serde_json::to_vec(&normalized)
        .map_err(|e| DomainError::InvalidInput(format!("encode canonical json: {e}")))?;
    Ok(sha256_hex(&encoded))
}

pub fn sha256_hex(bytes: &[u8]) -> String {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    hex::encode(hasher.finalize())
}

fn sort_json_keys(value: &Value) -> Value {
    match value {
        Value::Object(map) => {
            let mut entries: Vec<(&String, &Value)> = map.iter().collect();
            entries.sort_by_key(|(a, _)| *a);
            let mut out = Map::with_capacity(entries.len());
            for (k, v) in entries {
                out.insert(k.clone(), sort_json_keys(v));
            }
            Value::Object(out)
        }
        Value::Array(items) => Value::Array(items.iter().map(sort_json_keys).collect()),
        other => other.clone(),
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn canonical_sha256_is_key_order_independent_and_version_bound() {
        let a = json!({"z": 1, "a": {"d": true, "b": "x"}});
        let b = json!({"a": {"b": "x", "d": true}, "z": 1});
        assert_eq!(canonical_sha256(&a).unwrap(), canonical_sha256(&b).unwrap());

        let env1 = VersionedEnvelope::v1(json!({"resource": "iac:x", "task": "t-1"}));
        let env2 = VersionedEnvelope {
            v: 2,
            payload: json!({"resource": "iac:x", "task": "t-1"}),
        };
        assert_ne!(
            env1.canonical_sha256().unwrap(),
            env2.canonical_sha256().unwrap()
        );
    }
}
