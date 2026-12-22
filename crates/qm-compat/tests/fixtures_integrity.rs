use std::collections::HashSet;
use std::fs;
use std::path::Path;

use serde_json::Value;
use sha2::{Digest, Sha256};

fn is_lower_hex_sha256(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

#[test]
fn plans_fixture_is_well_formed_and_sorted() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/plans.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    let entries: Vec<Value> = serde_json::from_str(&raw)
        .unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()));

    assert_eq!(
        entries.len(),
        32,
        "expected all 32 live plans in plans.json"
    );

    let mut prev_task_id = "";
    for (idx, entry) in entries.iter().enumerate() {
        let obj = entry
            .as_object()
            .unwrap_or_else(|| panic!("plans.json[{idx}] must be an object"));
        let task_id = obj
            .get("task_id")
            .and_then(Value::as_str)
            .unwrap_or_else(|| panic!("plans.json[{idx}].task_id must be a string"));
        assert!(!task_id.is_empty(), "plans.json[{idx}].task_id is empty");
        assert!(
            prev_task_id <= task_id,
            "plans.json must be sorted by task_id: {prev_task_id:?} > {task_id:?}"
        );
        prev_task_id = task_id;

        let digest = obj
            .get("digest")
            .and_then(Value::as_str)
            .unwrap_or_else(|| panic!("plans.json[{idx}].digest must be a string"));
        assert!(
            is_lower_hex_sha256(digest),
            "plans.json[{idx}].digest is not lowercase hex sha256: {digest:?}"
        );

        let plan = obj
            .get("plan")
            .unwrap_or_else(|| panic!("plans.json[{idx}].plan missing"));
        assert!(
            plan.is_object(),
            "plans.json[{idx}].plan must be a JSON object"
        );
    }
}

#[test]
fn compat_cases_fixture_hashes_match_payloads() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/compat_cases.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    let entries: Vec<Value> = serde_json::from_str(&raw)
        .unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()));

    assert!(
        entries.len() >= 12,
        "expected at least 12 compat cases, got {}",
        entries.len()
    );

    let mut seen_names = HashSet::new();
    for (idx, entry) in entries.iter().enumerate() {
        let obj = entry
            .as_object()
            .unwrap_or_else(|| panic!("compat_cases.json[{idx}] must be an object"));
        let name = obj
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or_else(|| panic!("compat_cases.json[{idx}].name must be a string"));
        assert!(
            seen_names.insert(name.to_string()),
            "duplicate compat case name: {name}"
        );
        assert!(
            obj.contains_key("input"),
            "compat_cases.json[{idx}] ({name}) missing input"
        );
        let old_view = obj
            .get("old_view")
            .and_then(Value::as_str)
            .unwrap_or_else(|| {
                panic!("compat_cases.json[{idx}] ({name}).old_view must be a string")
            });
        let canonical = obj.get("canonical").and_then(Value::as_str);
        let sha256 = obj
            .get("sha256")
            .and_then(Value::as_str)
            .unwrap_or_else(|| panic!("compat_cases.json[{idx}] ({name}).sha256 must be a string"));
        assert!(is_lower_hex_sha256(sha256));

        let hashed_source = canonical.unwrap_or(old_view);
        let computed = hex::encode(Sha256::digest(hashed_source.as_bytes()));
        assert_eq!(
            computed, sha256,
            "compat_cases.json[{idx}] ({name}) sha256 mismatch"
        );
    }
}
