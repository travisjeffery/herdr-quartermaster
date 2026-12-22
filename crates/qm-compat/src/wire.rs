//! Single-string wire value compatibility table from Go's `compat_names.go`
//! and `compat_task_names.go` (GitHub issue 434, step B2).

use crate::compat::Pair;

/// Every single-string wire value switched in step B2 (`old` spelling first,
/// `new` spelling second).
pub const WIRE_VALUE_PAIRS: &[Pair] = &[
    Pair::new("bead_closed", "task_closed"),
    Pair::new("bead-closed", "task-closed"),
    Pair::new("bead.close", "task.close"),
    Pair::new("bead.hold", "task.hold"),
    Pair::new("bead.resume", "task.resume"),
    Pair::new("bead_note", "task_note"),
    Pair::new("own_bead", "own_task"),
    Pair::new("bead_scope", "task_scope"),
    Pair::new("outside_bead_scope", "outside_task_scope"),
    Pair::new("invalid_worker_bead_env", "invalid_worker_task_env"),
    Pair::new("invalid_spec_bead", "invalid_spec_task"),
];

/// Maps a post-B2 wire value back to its pre-B2 spelling for digest
/// calculation, leaving all other strings unchanged (Go `oldWireValue`).
pub fn old_wire_value(v: &str) -> &str {
    for p in WIRE_VALUE_PAIRS {
        if v == p.new_name() {
            return p.old();
        }
    }
    v
}

/// Maps a pre-B2 wire value to its post-B2 spelling, leaving all other strings
/// unchanged (Go `newWireValue`).
pub fn new_wire_value(v: &str) -> &str {
    for p in WIRE_VALUE_PAIRS {
        if v == p.old() {
            return p.new_name();
        }
    }
    v
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn wire_value_pairs_round_trip_and_passthrough() {
        assert_eq!(WIRE_VALUE_PAIRS.len(), 11);
        for p in WIRE_VALUE_PAIRS {
            assert_eq!(old_wire_value(p.new_name()), p.old());
            assert_eq!(old_wire_value(p.old()), p.old());
            assert_eq!(new_wire_value(p.old()), p.new_name());
            assert_eq!(new_wire_value(p.new_name()), p.new_name());
        }
        assert_eq!(old_wire_value("github.pr.merge"), "github.pr.merge");
        assert_eq!(new_wire_value("opaque"), "opaque");
    }
}
