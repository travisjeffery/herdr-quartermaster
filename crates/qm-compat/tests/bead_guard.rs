// The repository calls a task a task (GitHub issue 434). This guard is the
// Rust port of the Go `TestNoBeadOutsideCompatSurfaces`: it fails when the
// old word for a task appears anywhere outside the compatibility surfaces,
// so it does not creep back.
//
// The remainders are the ones the Go guard recorded, minus the surfaces
// that left with the Go code (the legacy migrations, the Go wire test, the
// persisted-state fixtures under testdata/): stored things keep their
// readers. The digest view is the sharp end of this: hashing normalizes
// back through the old tags, so a plan stored before the rename keeps its
// digest, and the importer still reads the old key in legacy holds. The
// historical design records under docs/design/ describe decisions as they
// were made, in the vocabulary of their era.

use std::path::PathBuf;
use std::process::Command;

use regex::Regex;

// Whole files and directories the guard skips.
const SKIP: &[&str] = &[
    "crates/qm-compat/tests/bead_guard.rs", // this guard
    "crates/qm-compat/", // the Rust compatibility surface: the bead-to-task key mapping is its data
    "docs/legacy-lessons-export.md", // verbatim export of the legacy lesson pool: a historical record, written in the vocabulary of its era
];

// Kept names, each an exact string or a narrow pattern; every match is
// removed from a line before the guard looks for the old word in what is
// left. Ported line for line from the Go guard's compatGuardAllowed.
fn allowed() -> Vec<Regex> {
    [
        r"\b(?:QUARTERMASTER_BEAD|BEADS_DIR|BEADS_ACTOR|BEADS_DB|BEADS_DOLT_SERVER_MODE|QM_BEAD)\b",
        r#"\bBEADS_(?:\*|\b|")"#,
        r"(?:^|[^\w-])--?beads?\b",
        r#"\b(?:json|toml):"[A-Za-z_]*(?:bead|Bead)[a-z_]*(?:,omitempty)?""#,
        r#"\\?[\"'`]beads?\\?[\"'`]"#,
        r"\bbeads?=",
        r"\b(?:bead_id|bead_status|bead_closed|bead_kind|bead_note|bead_scope|bead_title|bead_updated|bead_incarnation|bead_snapshot|beads_at|beads_more|beads_dir|allowed_beads|live_beads|last_bead_id|active_bead|own_bead|target_bead|spawned_bead|rpc_bead|rollout_bead|impl_bead|holder_bead|reviewer_bead|pending_resolve_beads|source_beads|outside_bead_scope|invalid_worker_bead_env|invalid_spec_bead|harness_bead|config_beads|mutable_bead_scope_rechecked_on_submit_and_cancel_replay|beads_authority\.go|beads_dolt\.go|beads_mysql\.go|beads_cache\.go|beads_dolt|beads_mysql|beads_file)\b",
        r"\\n(?:beads_dir|allowed_beads)\b",
        r"\bbead\.(?:close|hold|resume)\b|\bbead-closed\b",
        r"\bplan_step_op_bead_(?:close|hold|resume)\b",
        r"(?:^|[^\w)\]])\.beads\b|\bbeads-cache\b|\bbeads-key\b|\bqm-beads\b|\bbeads?\.(?:json|jsonl|db|role)\b",
        r#""Beads?""#,
        r"rename-bead-to-task\.py",
    ]
    .iter()
    .map(|p| Regex::new(p).unwrap())
    .collect()
}

// The JSON properties the web UI and the pi extensions read and write, and
// the CSS class, in their JavaScript, TypeScript and CSS. (No such files
// remain after the Go removal; kept so the port stays faithful.)
fn web_allowed() -> Regex {
    Regex::new(r"\.beads?\b|\bbeads?\??:").unwrap()
}

// Made-up ids and paths in tests' fixtures.
fn test_values() -> Regex {
    Regex::new(r#"/(?:custom|fixture|tmp|evil)/beads\b|"(?:coordinator-bead|other-bead|other-bead-shift-1|missing-bead|cross-bead|k-bad-bead|secret-bead-value|rep-blank-beads|rep-null-beads|rep-null-res-beads|sig-cnobead|lse-cnobead|/tmp/bead-status|bead-reopened|legacy-beads|fixture-beads|frozen-beads|configured-beads|must-not-use-beads|Bead)""#).unwrap()
}

fn skip(path: &str) -> bool {
    if path.rsplit('/').next() == Some("compat_names.go") {
        return true; // generated: the kept names themselves (gone with the Go code)
    }
    SKIP.iter()
        .any(|p| path == *p || (p.ends_with('/') && path.starts_with(p)))
}

#[test]
fn no_bead_outside_compat_surfaces() {
    let root = Command::new("git")
        .args(["rev-parse", "--show-toplevel"])
        .output()
        .expect("git rev-parse");
    if !root.status.success() {
        eprintln!("git rev-parse failed; skipping guard");
        return;
    }
    let root = PathBuf::from(String::from_utf8(root.stdout).unwrap().trim());
    let listed = Command::new("git")
        .args(["ls-files", "-z"])
        .current_dir(&root)
        .output()
        .expect("git ls-files");
    if !listed.status.success() {
        eprintln!("git ls-files failed; skipping guard");
        return;
    }
    let allowed = allowed();
    let web = web_allowed();
    let test_values = test_values();
    let word = Regex::new("(?i)bead").unwrap();
    let mut bad: Vec<String> = Vec::new();
    for name in String::from_utf8(listed.stdout).unwrap().split('\0') {
        if name.is_empty() || skip(name) {
            continue;
        }
        let Ok(text) = std::fs::read_to_string(root.join(name)) else {
            continue; // deleted in the work tree, or binary
        };
        for (i, raw) in text.lines().enumerate() {
            if !word.is_match(raw) {
                continue;
            }
            let mut line = raw.to_string();
            for re in &allowed {
                line = re.replace_all(&line, "").into_owned();
            }
            let ext = name.rsplit('.').next().unwrap_or("");
            if matches!(ext, "js" | "mjs" | "ts" | "css") {
                line = web.replace_all(&line, "").into_owned();
            }
            if name.ends_with("_test.go") || name.ends_with(".py") {
                line = test_values.replace_all(&line, "").into_owned();
            }
            line = line.replace("DescribeAddresses", ""); // "beAd", a different word
            if word.is_match(&line) {
                bad.push(format!("{name}:{}: {}", i + 1, raw.trim()));
            }
        }
    }
    if !bad.is_empty() {
        if bad.len() > 50 {
            bad.truncate(50);
            bad.push("…".into());
        }
        panic!(
            "the old word for a task outside the compatibility surfaces (add a kept wire name to the allowlist in crates/qm-compat/tests/bead_guard.rs):\n{}",
            bad.join("\n")
        );
    }
}
