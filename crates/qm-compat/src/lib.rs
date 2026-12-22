//! Byte-compatible port of the Go `internal/compatjson` digest view.
//!
//! Content digests bound to live execution plans and approvals were
//! computed over the pre-rename ("bead"-era) JSON shape. This crate
//! reproduces that mapping exactly: the old-key view of a value
//! (type-aware, driven by explicit per-type schemas), the canonical
//! JSON writer the store digests hash (sorted keys, no HTML escaping,
//! Go number formatting), and the SHA-256 helpers. Differential tests
//! against fixtures generated from the live store gate every later
//! phase: a single digest mismatch blocks writes.

pub mod canonical;
pub mod compat;
pub mod error;
pub mod plan;
pub mod wire;

pub use canonical::{
    canonical_sha256, format_go_f64, sha256_hex, to_canonical_json, to_compact_json,
    write_canonical_json, write_compact_json, write_go_number, write_go_string,
};
pub use compat::{
    check_keys, new_key, normalize, old_view, old_view_compact, old_view_of, old_view_of_compact,
    pairs_for_keys, prefer_new, rename_new, FieldSchema, Pair, TypeSchema,
};
pub use error::Error;
pub use plan::{
    parse_plan, parse_plan_value, plan_canonical, plan_digest, GoTime, Plan, PlanAuthorityBinding,
    Step, PLAN_AUTHORITY_PAIRS, PLAN_AUTHORITY_SCHEMA, PLAN_PAIRS, PLAN_SCHEMA, STEP_SCHEMA,
};
pub use wire::{new_wire_value, old_wire_value, WIRE_VALUE_PAIRS};
