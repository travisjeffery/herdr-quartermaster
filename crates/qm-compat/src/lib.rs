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
