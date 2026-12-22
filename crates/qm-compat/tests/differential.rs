//! Differential tests gating Phase 1a against the Go-generated Phase 0
//! fixture corpus (`plans.json` and `compat_cases.json`).

use std::fs;
use std::path::Path;

use qm_compat::{
    old_view_of_compact, parse_plan, parse_plan_value, plan_canonical, plan_digest, sha256_hex,
    to_compact_json, PLAN_SCHEMA,
};
use serde::Deserialize;
use serde_json::Value;

#[derive(Deserialize)]
struct PlanFixture {
    task_id: String,
    digest: String,
    plan: Value,
}

#[derive(Deserialize)]
struct CompatCaseFixture {
    name: String,
    input: Value,
    old_view: String,
    canonical: Option<String>,
    sha256: String,
}

#[test]
fn differential_live_execution_plan_digests() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/plans.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    let fixtures: Vec<PlanFixture> = serde_json::from_str(&raw)
        .unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()));

    assert_eq!(
        fixtures.len(),
        32,
        "expected all 32 live execution plans in plans.json"
    );

    let mut matched = 0usize;
    let mut mismatches = Vec::new();

    for (idx, fixture) in fixtures.iter().enumerate() {
        let plan = match parse_plan_value(&fixture.plan) {
            Ok(p) => p,
            Err(err) => {
                mismatches.push(format!(
                    "[{idx}] task_id={:?} stored={}: parse_plan_value failed: {err}",
                    fixture.task_id, fixture.digest
                ));
                continue;
            }
        };

        // Also verify parsing from a JSON string produces the identical Plan.
        let serialized = to_compact_json(&fixture.plan)
            .unwrap_or_else(|e| panic!("[{idx}] compact serialize failed: {e}"));
        let parsed_from_str = parse_plan(&serialized)
            .unwrap_or_else(|e| panic!("[{idx}] parse_plan(str) failed: {e}"));
        assert_eq!(
            plan, parsed_from_str,
            "[{idx}] task_id={:?}: parse_plan_value and parse_plan disagreed",
            fixture.task_id
        );

        let computed = match plan_digest(&plan) {
            Ok(d) => d,
            Err(err) => {
                mismatches.push(format!(
                    "[{idx}] task_id={:?} stored={}: plan_digest failed: {err}",
                    fixture.task_id, fixture.digest
                ));
                continue;
            }
        };

        if computed != fixture.digest {
            let canon = plan_canonical(&plan).unwrap_or_else(|e| format!("<error: {e}>"));
            mismatches.push(format!(
                "[{idx}] task_id={:?}: digest mismatch:\n  stored:    {}\n  computed:  {}\n  canonical: {}",
                fixture.task_id, fixture.digest, computed, canon
            ));
            continue;
        }

        matched += 1;
    }

    eprintln!(
        "differential_live_execution_plan_digests: {matched}/{} matched",
        fixtures.len()
    );
    assert!(
        mismatches.is_empty(),
        "plan digest mismatches ({}/{} matched):\n{}",
        matched,
        fixtures.len(),
        mismatches.join("\n")
    );
    assert_eq!(matched, 32);
}

#[test]
fn differential_compat_cases_byte_for_byte() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/compat_cases.json");
    let raw = fs::read_to_string(&path)
        .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
    let cases: Vec<CompatCaseFixture> = serde_json::from_str(&raw)
        .unwrap_or_else(|e| panic!("failed to parse {}: {e}", path.display()));

    assert_eq!(
        cases.len(),
        16,
        "expected all 16 Go-generated cases in compat_cases.json"
    );

    let mut matched = 0usize;
    let mut plan_cases = 0usize;
    let mut non_plan_cases = 0usize;

    for case in &cases {
        let got_old_view = old_view_of_compact(&case.input, &PLAN_SCHEMA)
            .unwrap_or_else(|e| panic!("case {:?}: old_view_of_compact failed: {e}", case.name));
        assert_eq!(
            got_old_view, case.old_view,
            "case {:?}: old_view mismatch\n  got:  {got_old_view}\n  want: {}",
            case.name, case.old_view
        );

        match &case.canonical {
            Some(want_canonical) => {
                plan_cases += 1;
                let plan = parse_plan_value(&case.input).unwrap_or_else(|e| {
                    panic!("case {:?}: parse_plan_value failed: {e}", case.name)
                });
                let got_canonical = plan_canonical(&plan)
                    .unwrap_or_else(|e| panic!("case {:?}: plan_canonical failed: {e}", case.name));
                assert_eq!(
                    got_canonical, *want_canonical,
                    "case {:?}: canonical mismatch\n  got:  {got_canonical}\n  want: {want_canonical}",
                    case.name
                );

                let got_digest = plan_digest(&plan)
                    .unwrap_or_else(|e| panic!("case {:?}: plan_digest failed: {e}", case.name));
                assert_eq!(
                    got_digest, case.sha256,
                    "case {:?}: sha256 mismatch (got {got_digest}, want {})",
                    case.name, case.sha256
                );
            }
            None => {
                non_plan_cases += 1;
                assert!(
                    parse_plan_value(&case.input).is_err(),
                    "case {:?}: non-plan case unexpectedly decoded as Plan",
                    case.name
                );
                let got_sha = sha256_hex(got_old_view.as_bytes());
                assert_eq!(
                    got_sha, case.sha256,
                    "case {:?}: non-plan sha256 mismatch (got {got_sha}, want {})",
                    case.name, case.sha256
                );
            }
        }

        matched += 1;
    }

    eprintln!(
        "differential_compat_cases_byte_for_byte: {matched}/{} matched ({plan_cases} plan, {non_plan_cases} non-plan)",
        cases.len()
    );
    assert_eq!(matched, 16);
}
