//! Key-renaming and schema-driven normalization primitives mirroring Go's
//! `internal/compatjson/compatjson.go`.

use std::borrow::Cow;
use std::collections::{HashMap, HashSet};

use serde_json::{Map, Value};

use crate::canonical::to_compact_json;
use crate::error::Error;

/// One JSON key under its pre-rename (`old`) and post-rename (`new`) names.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct Pair {
    pub old: Cow<'static, str>,
    pub new: Cow<'static, str>,
}

impl Pair {
    /// Creates a compile-time `(old, new)` pair from static string slices.
    pub const fn new(old: &'static str, new: &'static str) -> Self {
        Self {
            old: Cow::Borrowed(old),
            new: Cow::Borrowed(new),
        }
    }

    /// Creates a `(old, new)` pair from owned or borrowed strings.
    pub fn owned(old: impl Into<String>, new: impl Into<String>) -> Self {
        Self {
            old: Cow::Owned(old.into()),
            new: Cow::Owned(new.into()),
        }
    }

    /// Derives a pair from an old JSON key using [`new_key`], returning `None`
    /// when `old` does not contain a renamed token.
    pub fn from_old(old: &str) -> Option<Self> {
        new_key(old).map(|new| Self::owned(old, new))
    }

    pub fn old(&self) -> &str {
        &self.old
    }

    pub fn new_name(&self) -> &str {
        &self.new
    }
}

/// Nested field mapping inside a [`TypeSchema::Struct`], keyed by the field's
/// old JSON tag name (matching Go's `fieldTypes`).
#[derive(Debug, Clone, Copy)]
pub struct FieldSchema {
    pub name: &'static str,
    pub schema: &'static TypeSchema,
}

impl FieldSchema {
    pub const fn new(name: &'static str, schema: &'static TypeSchema) -> Self {
        Self { name, schema }
    }
}

/// Type-aware schema describing which keys belong to a Go-mirrored type and
/// how [`old_view_of`] recurses into nested values.
#[derive(Debug, Clone, Copy)]
pub enum TypeSchema {
    /// Primitive, string, number, bool, `json.RawMessage`, or `[]byte`.
    Opaque,
    /// JSON object mirroring a Go struct: top-level `pairs` (in Go field order)
    /// plus nested field schemas keyed by the field's old JSON name.
    Struct {
        pairs: &'static [Pair],
        fields: &'static [FieldSchema],
    },
    /// JSON array mirroring a Go slice or array (other than `[]byte`).
    Sequence(&'static TypeSchema),
    /// JSON object mirroring a Go map: keys are user data and never renamed;
    /// values are normalized recursively using the inner schema.
    Map(&'static TypeSchema),
}

// Longest-first order mirrors Go's `strings.NewReplacer("beads", "tasks",
// "Beads", "Tasks", "bead", "task", "Bead", "Task")`.
const KEY_REPLACEMENTS: [(&str, &str); 4] = [
    ("beads", "tasks"),
    ("Beads", "Tasks"),
    ("bead", "task"),
    ("Bead", "Task"),
];

/// Returns the post-rename JSON key for `old`, or `None` when unchanged.
///
/// Mirrors Go's `compatjson.NewKey`, which applies `strings.NewReplacer`
/// (`beads`→`tasks`, `Beads`→`Tasks`, `bead`→`task`, `Bead`→`Task`) in a
/// single left-to-right pass without rescanning replaced text and without
/// word-boundary restrictions.
pub fn new_key(old: &str) -> Option<String> {
    let bytes = old.as_bytes();
    let mut i = 0;
    let mut last = 0;
    let mut out: Option<String> = None;

    while i < bytes.len() {
        // All patterns start with ASCII 'b' or 'B', which never appear as
        // UTF-8 continuation bytes, so slicing at `i` is always on a char boundary.
        if bytes[i] == b'b' || bytes[i] == b'B' {
            let rest = &old[i..];
            let mut matched = None;
            for &(from, to) in &KEY_REPLACEMENTS {
                if rest.starts_with(from) {
                    matched = Some((from.len(), to));
                    break;
                }
            }
            if let Some((from_len, to)) = matched {
                let buf = out.get_or_insert_with(|| String::with_capacity(old.len()));
                buf.push_str(&old[last..i]);
                buf.push_str(to);
                i += from_len;
                last = i;
                continue;
            }
        }
        i += 1;
    }

    if let Some(mut buf) = out {
        buf.push_str(&old[last..]);
        if buf == old {
            None
        } else {
            Some(buf)
        }
    } else {
        None
    }
}

/// Computes the top-level `(old, new)` pairs for a struct's JSON keys in field
/// order, excluding any pair whose new name collides case-insensitively with
/// another key (matching Go's `compatjson.Pairs`).
pub fn pairs_for_keys(keys: &[&str]) -> Vec<Pair> {
    let have: HashSet<String> = keys.iter().map(|k| k.to_lowercase()).collect();
    let mut out = Vec::new();
    for &k in keys {
        if let Some(n) = new_key(k) {
            if !have.contains(&n.to_lowercase()) {
                out.push(Pair::owned(k, n));
            }
        }
    }
    out
}

/// Checks that no key's renamed form collides case-insensitively with another
/// key on the same struct (matching Go's `compatjson.Check`).
pub fn check_keys(keys: &[&str]) -> Result<(), String> {
    let have: HashSet<String> = keys.iter().map(|k| k.to_lowercase()).collect();
    for &k in keys {
        if let Some(n) = new_key(k) {
            if have.contains(&n.to_lowercase()) {
                return Err(format!("key {k:?}'s new name {n:?} is already a key"));
            }
        }
    }
    Ok(())
}

/// Rewrites top-level keys of a JSON object from each pair's old name to its
/// new name, mirroring Go's `compatjson.RenameNew`.
///
/// - If a pair's new key is already present, the new key wins (at its existing
///   position) and the old key is dropped.
/// - Otherwise, the old key is renamed in place to the new key.
/// - Non-objects and calls with empty `pairs` pass through unchanged.
pub fn rename_new(value: &Value, pairs: &[Pair]) -> Value {
    if pairs.is_empty() {
        return value.clone();
    }
    let Value::Object(map) = value else {
        return value.clone();
    };

    let mut present: HashSet<String> = map.keys().cloned().collect();
    let mut out = Map::with_capacity(map.len());
    let mut changed = false;

    for (k, v) in map {
        let mut key = k.clone();
        let mut drop = false;
        for p in pairs {
            if key == p.old() {
                if present.contains(p.new_name()) {
                    drop = true;
                } else {
                    key = p.new_name().to_string();
                    present.insert(key.clone());
                }
                changed = true;
            }
        }
        if !drop {
            out.insert(key, v.clone());
        }
    }

    if !changed {
        value.clone()
    } else {
        Value::Object(out)
    }
}

/// Moves each pair's new key (when present) onto its old key, replacing the
/// old key's value, mirroring Go's `compatjson.PreferNew`.
///
/// Member-order semantics match Go exactly:
/// - When both old and new keys are present, the new key is removed and the
///   old key stays at its original position with the new key's value.
/// - When only the new key is present, it is removed from its original position
///   and the old key is appended at the end of the object in `pairs` order.
/// - Non-objects and calls with empty `pairs` pass through unchanged.
pub fn prefer_new(value: &Value, pairs: &[Pair]) -> Value {
    if pairs.is_empty() {
        return value.clone();
    }
    let Value::Object(map) = value else {
        return value.clone();
    };

    let mut new_val: HashMap<&str, &Value> = HashMap::new();
    for (k, v) in map {
        for p in pairs {
            if k == p.new_name() {
                new_val.insert(p.old(), v);
            }
        }
    }
    if new_val.is_empty() {
        return value.clone();
    }

    let is_new: HashSet<&str> = pairs.iter().map(Pair::new_name).collect();
    let mut out = Map::with_capacity(map.len());

    for (k, v) in map {
        if is_new.contains(k.as_str()) {
            continue;
        }
        if let Some(replacement) = new_val.remove(k.as_str()) {
            out.insert(k.clone(), replacement.clone());
        } else {
            out.insert(k.clone(), v.clone());
        }
    }

    // New keys with no old key beside them are appended in `pairs` order.
    for p in pairs {
        if let Some(v) = new_val.remove(p.old()) {
            out.insert(p.old().to_string(), v.clone());
        }
    }

    Value::Object(out)
}

/// Untyped `stripNew` view matching Go's `compatjson.OldView`: at any depth,
/// every new key standing beside its old key with an equal post-strip value is
/// removed, preserving member order.
pub fn old_view(value: &Value) -> Value {
    match value {
        Value::Object(map) => {
            let stripped: Vec<(String, Value)> =
                map.iter().map(|(k, v)| (k.clone(), old_view(v))).collect();

            let mut out = Map::with_capacity(stripped.len());
            for (k, v) in &stripped {
                let is_dup = stripped.iter().any(|(old_k, old_v)| {
                    new_key(old_k).as_deref() == Some(k.as_str()) && values_equal_ordered(old_v, v)
                });
                if !is_dup {
                    out.insert(k.clone(), v.clone());
                }
            }
            Value::Object(out)
        }
        Value::Array(arr) => Value::Array(arr.iter().map(old_view).collect()),
        _ => value.clone(),
    }
}

/// Applies [`old_view`] (`stripNew`) and serializes the result as compact JSON
/// with Go string/number formatting and preserved member order.
pub fn old_view_compact(value: &Value) -> Result<String, Error> {
    to_compact_json(&old_view(value))
}

/// Type-aware normalization matching Go's `compatjson.OldViewOf` /
/// `compatjson.Normalize`: rewrites each renamed key defined by `schema` back
/// to its old name (new winning over old), recursing through nested structs,
/// slices/arrays, and map values while leaving map keys and unknown fields
/// untouched.
pub fn old_view_of(value: &Value, schema: &TypeSchema) -> Value {
    if value.is_null() {
        return Value::Null;
    }
    match schema {
        TypeSchema::Opaque => value.clone(),
        TypeSchema::Struct { pairs, fields } => {
            if !value.is_object() {
                return value.clone();
            }
            let mut normalized = prefer_new(value, pairs);
            if let Value::Object(ref mut map) = normalized {
                for (k, v) in map.iter_mut() {
                    if let Some(field) = fields.iter().find(|f| f.name == k.as_str()) {
                        *v = old_view_of(v, field.schema);
                    }
                }
            }
            normalized
        }
        TypeSchema::Sequence(elem_schema) => match value {
            Value::Array(elems) => {
                Value::Array(elems.iter().map(|e| old_view_of(e, elem_schema)).collect())
            }
            _ => value.clone(),
        },
        TypeSchema::Map(val_schema) => match value {
            Value::Object(map) => Value::Object(
                map.iter()
                    .map(|(k, v)| (k.clone(), old_view_of(v, val_schema)))
                    .collect(),
            ),
            _ => value.clone(),
        },
    }
}

/// Alias for [`old_view_of`], mirroring Go's `compatjson.Normalize`.
pub fn normalize(value: &Value, schema: &TypeSchema) -> Value {
    old_view_of(value, schema)
}

/// Applies [`old_view_of`] and serializes the result as compact JSON with Go
/// formatting and preserved member order.
pub fn old_view_of_compact(value: &Value, schema: &TypeSchema) -> Result<String, Error> {
    to_compact_json(&old_view_of(value, schema))
}

/// Order-sensitive JSON value equality matching Go's `bytes.Equal` on post-strip
/// compact JSON inside `stripNew`.
fn values_equal_ordered(a: &Value, b: &Value) -> bool {
    match (a, b) {
        (Value::Null, Value::Null) => true,
        (Value::Bool(x), Value::Bool(y)) => x == y,
        (Value::String(x), Value::String(y)) => x == y,
        (Value::Number(x), Value::Number(y)) => {
            if let (Some(xi), Some(yi)) = (x.as_i64(), y.as_i64()) {
                xi == yi
            } else if let (Some(xu), Some(yu)) = (x.as_u64(), y.as_u64()) {
                xu == yu
            } else if x.is_f64() && y.is_f64() {
                match (x.as_f64(), y.as_f64()) {
                    (Some(xf), Some(yf)) => xf.to_bits() == yf.to_bits(),
                    _ => false,
                }
            } else {
                false
            }
        }
        (Value::Array(xa), Value::Array(ya)) => {
            xa.len() == ya.len()
                && xa
                    .iter()
                    .zip(ya.iter())
                    .all(|(x, y)| values_equal_ordered(x, y))
        }
        (Value::Object(xo), Value::Object(yo)) => {
            xo.len() == yo.len()
                && xo
                    .iter()
                    .zip(yo.iter())
                    .all(|((kx, vx), (ky, vy))| kx == ky && values_equal_ordered(vx, vy))
        }
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use serde_json::{json, Value};

    use super::*;
    use crate::canonical::to_compact_json;

    #[test]
    fn new_key_go_replacer_semantics() {
        // Core singular/plural and case variants.
        assert_eq!(new_key("bead").as_deref(), Some("task"));
        assert_eq!(new_key("beads").as_deref(), Some("tasks"));
        assert_eq!(new_key("Bead").as_deref(), Some("Task"));
        assert_eq!(new_key("Beads").as_deref(), Some("Tasks"));

        // Compound keys used across QM structs.
        assert_eq!(new_key("bead_id").as_deref(), Some("task_id"));
        assert_eq!(new_key("last_bead_id").as_deref(), Some("last_task_id"));
        assert_eq!(
            new_key("bead_incarnation").as_deref(),
            Some("task_incarnation")
        );
        assert_eq!(
            new_key("pending_resolve_beads").as_deref(),
            Some("pending_resolve_tasks")
        );
        assert_eq!(new_key("beads_at").as_deref(), Some("tasks_at"));
        assert_eq!(new_key("reviewer_bead").as_deref(), Some("reviewer_task"));

        // Go's strings.NewReplacer replaces substrings mid-word (no word boundaries)
        // and replaces every occurrence in a single left-to-right pass.
        assert_eq!(new_key("subbead").as_deref(), Some("subtask"));
        assert_eq!(new_key("unbeaded").as_deref(), Some("untasked"));
        assert_eq!(new_key("myBeadsList").as_deref(), Some("myTasksList"));
        assert_eq!(new_key("beadS").as_deref(), Some("taskS"));
        assert_eq!(new_key("beadbead").as_deref(), Some("tasktask"));
        assert_eq!(
            new_key("beads_Beads_bead_Bead").as_deref(),
            Some("tasks_Tasks_task_Task")
        );
        assert_eq!(new_key("café_bead_🚀").as_deref(), Some("café_task_🚀"));

        // Unchanged keys return None (case-sensitive).
        assert_eq!(new_key("task"), None);
        assert_eq!(new_key("tasks"), None);
        assert_eq!(new_key("Task"), None);
        assert_eq!(new_key("Tasks"), None);
        assert_eq!(new_key("BEAD"), None);
        assert_eq!(new_key("BEADS"), None);
        assert_eq!(new_key("actor"), None);
        assert_eq!(new_key(""), None);
    }

    #[test]
    fn pairs_for_keys_and_collision_check() {
        let keys = ["bead", "actor", "beads", "target_id"];
        assert_eq!(
            pairs_for_keys(&keys),
            vec![Pair::new("bead", "task"), Pair::new("beads", "tasks")]
        );
        assert!(check_keys(&keys).is_ok());

        // Case-insensitive collision: "Task" already exists, so "bead" is excluded
        // from pairs_for_keys and flagged by check_keys.
        let colliding = ["bead", "Task", "beads"];
        assert_eq!(
            pairs_for_keys(&colliding),
            vec![Pair::new("beads", "tasks")]
        );
        assert!(check_keys(&colliding).is_err());
    }

    #[test]
    fn rename_new_member_order_and_winner_semantics() {
        let pairs = [Pair::new("bead", "task"), Pair::new("beads", "tasks")];

        // Old only: renamed in place.
        let v: Value =
            serde_json::from_str(r#"{"bead":"t-1","actor":"w","beads":["t-1"]}"#).unwrap();
        let got = to_compact_json(&rename_new(&v, &pairs)).unwrap();
        assert_eq!(got, r#"{"task":"t-1","actor":"w","tasks":["t-1"]}"#);

        // Both present (old before new): new wins at new's position, old dropped.
        let v: Value =
            serde_json::from_str(r#"{"bead":"t-old","actor":"w","task":"t-new"}"#).unwrap();
        let got = to_compact_json(&rename_new(&v, &pairs)).unwrap();
        assert_eq!(got, r#"{"actor":"w","task":"t-new"}"#);

        // Both present (new before old): new wins at new's position, old dropped.
        let v: Value =
            serde_json::from_str(r#"{"task":"t-new","actor":"w","bead":"t-old"}"#).unwrap();
        let got = to_compact_json(&rename_new(&v, &pairs)).unwrap();
        assert_eq!(got, r#"{"task":"t-new","actor":"w"}"#);

        // New only: unchanged.
        let v: Value = serde_json::from_str(r#"{"actor":"w","task":"t-1"}"#).unwrap();
        let got = to_compact_json(&rename_new(&v, &pairs)).unwrap();
        assert_eq!(got, r#"{"actor":"w","task":"t-1"}"#);

        // Non-objects pass through unchanged.
        for non_obj in [
            json!(null),
            json!(true),
            json!(42),
            json!("bead"),
            json!(["bead"]),
        ] {
            assert_eq!(rename_new(&non_obj, &pairs), non_obj);
        }

        // Empty pairs pass through unchanged.
        let v: Value = serde_json::from_str(r#"{"bead":"t-1"}"#).unwrap();
        assert_eq!(
            to_compact_json(&rename_new(&v, &[])).unwrap(),
            r#"{"bead":"t-1"}"#
        );
    }

    #[test]
    fn prefer_new_member_order_and_winner_semantics() {
        let pairs = [Pair::new("bead", "task"), Pair::new("beads", "tasks")];

        // Old only: unchanged.
        let v: Value = serde_json::from_str(r#"{"bead":"t-1","actor":"w"}"#).unwrap();
        assert_eq!(
            to_compact_json(&prefer_new(&v, &pairs)).unwrap(),
            r#"{"bead":"t-1","actor":"w"}"#
        );

        // Both present (old before new): new value replaces old in-place, new dropped.
        let v: Value =
            serde_json::from_str(r#"{"bead":"t-old","actor":"w","task":"t-new"}"#).unwrap();
        assert_eq!(
            to_compact_json(&prefer_new(&v, &pairs)).unwrap(),
            r#"{"bead":"t-new","actor":"w"}"#
        );

        // Both present (new before old): old keeps its original position with new's value.
        let v: Value =
            serde_json::from_str(r#"{"task":"t-new","actor":"w","bead":"t-old"}"#).unwrap();
        assert_eq!(
            to_compact_json(&prefer_new(&v, &pairs)).unwrap(),
            r#"{"actor":"w","bead":"t-new"}"#
        );

        // New only: removed from its original position and appended at end in `pairs` order.
        let v: Value = serde_json::from_str(r#"{"tasks":["a"],"actor":"w","task":"t-1"}"#).unwrap();
        assert_eq!(
            to_compact_json(&prefer_new(&v, &pairs)).unwrap(),
            r#"{"actor":"w","bead":"t-1","beads":["a"]}"#
        );

        // Non-objects pass through unchanged.
        for non_obj in [
            json!(null),
            json!(false),
            json!(7),
            json!("task"),
            json!(["task"]),
        ] {
            assert_eq!(prefer_new(&non_obj, &pairs), non_obj);
        }

        // Empty pairs pass through unchanged.
        let v: Value = serde_json::from_str(r#"{"task":"t-1"}"#).unwrap();
        assert_eq!(
            to_compact_json(&prefer_new(&v, &[])).unwrap(),
            r#"{"task":"t-1"}"#
        );
    }

    #[test]
    fn old_view_strip_new_semantics() {
        // Equal new key beside old key is removed (either order).
        let v: Value = serde_json::from_str(r#"{"bead":"t-1","task":"t-1","actor":"w"}"#).unwrap();
        assert_eq!(
            old_view_compact(&v).unwrap(),
            r#"{"bead":"t-1","actor":"w"}"#
        );

        let v: Value = serde_json::from_str(r#"{"task":"t-1","actor":"w","bead":"t-1"}"#).unwrap();
        assert_eq!(
            old_view_compact(&v).unwrap(),
            r#"{"actor":"w","bead":"t-1"}"#
        );

        // Unequal new key beside old key is kept.
        let v: Value = serde_json::from_str(r#"{"bead":"t-old","task":"t-new"}"#).unwrap();
        assert_eq!(
            old_view_compact(&v).unwrap(),
            r#"{"bead":"t-old","task":"t-new"}"#
        );

        // Standalone new key without old key is kept.
        let v: Value = serde_json::from_str(r#"{"task":"t-only"}"#).unwrap();
        assert_eq!(old_view_compact(&v).unwrap(), r#"{"task":"t-only"}"#);

        // Post-strip recursive equality inside nested objects and arrays.
        let v: Value = serde_json::from_str(
            r#"{"bead":{"bead":1,"task":1},"task":{"bead":1},"arr":[{"beads":[1],"tasks":[1]}]}"#,
        )
        .unwrap();
        assert_eq!(
            old_view_compact(&v).unwrap(),
            r#"{"bead":{"bead":1},"arr":[{"beads":[1]}]}"#
        );

        // Order-sensitive equality matches Go's bytes.Equal on encoded members.
        let v: Value =
            serde_json::from_str(r#"{"bead":{"a":1,"b":2},"task":{"b":2,"a":1}}"#).unwrap();
        assert_eq!(
            old_view_compact(&v).unwrap(),
            r#"{"bead":{"a":1,"b":2},"task":{"b":2,"a":1}}"#
        );

        // Int vs float distinction matches Go's bytes.Equal on compacted raw JSON.
        let v: Value = serde_json::from_str(r#"{"bead":1,"task":1.0}"#).unwrap();
        assert_eq!(old_view_compact(&v).unwrap(), r#"{"bead":1,"task":1}"#);
    }

    #[test]
    fn old_view_of_respects_native_task_keys_and_maps() {
        // Mirrors compat_b1_test.go: native task_id stays untouched while
        // renamed task maps back to bead.
        const NATIVE_PAIRS: &[Pair] = &[Pair::new("bead", "task")];
        const NATIVE_SCHEMA: TypeSchema = TypeSchema::Struct {
            pairs: NATIVE_PAIRS,
            fields: &[],
        };
        const MAP_OF_NATIVE: TypeSchema = TypeSchema::Map(&NATIVE_SCHEMA);

        let v: Value = serde_json::from_str(r#"{"task_id":"a","task":"b"}"#).unwrap();
        assert_eq!(
            old_view_of_compact(&v, &NATIVE_SCHEMA).unwrap(),
            r#"{"task_id":"a","bead":"b"}"#
        );

        // Map keys named "task" are NOT renamed, while map values ARE normalized.
        let v: Value = serde_json::from_str(r#"{"task":{"task_id":"a","task":"b"}}"#).unwrap();
        assert_eq!(
            old_view_of_compact(&v, &MAP_OF_NATIVE).unwrap(),
            r#"{"task":{"task_id":"a","bead":"b"}}"#
        );
    }
}
