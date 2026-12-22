//! Execution-plan data model, type-aware compat schema, and digest computation
//! mirroring Go's `plan.go` (`Plan`, `PlanAuthorityBinding`, `Step`,
//! `Plan.canonical()`, and `Plan.digest()`).

use std::collections::BTreeMap;
use std::fmt::{self, Write as _};

use serde::de::{self, Deserializer};
use serde::ser::Serializer;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::canonical::{sha256_hex, to_canonical_json};
use crate::compat::{old_view_of, FieldSchema, Pair, TypeSchema};
use crate::error::Error;
use crate::wire::old_wire_value;

/// Renamed key pairs on [`PlanAuthorityBinding`] in Go struct field order.
pub const PLAN_AUTHORITY_PAIRS: &[Pair] = &[Pair::new("bead_incarnation", "task_incarnation")];

/// Compat schema for [`PlanAuthorityBinding`].
pub const PLAN_AUTHORITY_SCHEMA: TypeSchema = TypeSchema::Struct {
    pairs: PLAN_AUTHORITY_PAIRS,
    fields: &[],
};

const STRING_MAP_SCHEMA: TypeSchema = TypeSchema::Map(&TypeSchema::Opaque);

/// Compat schema for [`Step`].
pub const STEP_SCHEMA: TypeSchema = TypeSchema::Struct {
    pairs: &[],
    fields: &[
        FieldSchema::new("args", &STRING_MAP_SCHEMA),
        FieldSchema::new("pre", &STRING_MAP_SCHEMA),
    ],
};

const STEPS_SCHEMA: TypeSchema = TypeSchema::Sequence(&STEP_SCHEMA);

/// Renamed key pairs on [`Plan`] in Go struct field order.
pub const PLAN_PAIRS: &[Pair] = &[Pair::new("bead", "task")];

/// Compat schema for [`Plan`], mirroring Go's `compatjson.OldViewOf(data, Plan{})`.
pub const PLAN_SCHEMA: TypeSchema = TypeSchema::Struct {
    pairs: PLAN_PAIRS,
    fields: &[
        FieldSchema::new("authority", &PLAN_AUTHORITY_SCHEMA),
        FieldSchema::new("steps", &STEPS_SCHEMA),
    ],
};

/// RFC 3339 timestamp matching Go's `time.Time` JSON marshaling, unmarshaling,
/// and `omitzero` (`IsZero()`) semantics.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct GoTime {
    year: i32,
    month: u8,
    day: u8,
    hour: u8,
    minute: u8,
    second: u8,
    nanos: u32,
    offset_minutes: i16,
}

impl GoTime {
    /// Go's zero `time.Time{}` (`0001-01-01T00:00:00Z`).
    pub const ZERO: Self = Self {
        year: 1,
        month: 1,
        day: 1,
        hour: 0,
        minute: 0,
        second: 0,
        nanos: 0,
        offset_minutes: 0,
    };

    /// Parses a strict RFC 3339 timestamp matching Go's `time.Time.UnmarshalJSON`.
    pub fn parse(s: &str) -> Result<Self, Error> {
        let b = s.as_bytes();
        if b.len() < 20 {
            return Err(Error::InvalidTimestamp(s.to_string()));
        }
        if b[4] != b'-' || b[7] != b'-' || b[10] != b'T' || b[13] != b':' || b[16] != b':' {
            return Err(Error::InvalidTimestamp(s.to_string()));
        }

        let year = parse_uint_range(&b[0..4], 0, 9999)
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as i32;
        let month = parse_uint_range(&b[5..7], 1, 12)
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as u8;
        let max_day = days_in_month(year, month);
        let day = parse_uint_range(&b[8..10], 1, u32::from(max_day))
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as u8;
        let hour = parse_uint_range(&b[11..13], 0, 23)
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as u8;
        let minute = parse_uint_range(&b[14..16], 0, 59)
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as u8;
        let second = parse_uint_range(&b[17..19], 0, 59)
            .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))? as u8;

        let mut rest = &b[19..];
        let mut nanos: u32 = 0;
        if rest.first() == Some(&b'.') {
            let mut end = 1;
            while end < rest.len() && rest[end].is_ascii_digit() {
                end += 1;
            }
            let frac_digits = end - 1;
            if frac_digits == 0 || frac_digits > 9 {
                return Err(Error::InvalidTimestamp(s.to_string()));
            }
            let mut scale: u32 = 100_000_000;
            for &d in &rest[1..end] {
                nanos += u32::from(d - b'0') * scale;
                scale /= 10;
            }
            rest = &rest[end..];
        }

        let offset_minutes: i16 = if rest == b"Z" {
            0
        } else if rest.len() == 6 && (rest[0] == b'+' || rest[0] == b'-') && rest[3] == b':' {
            let tz_hr = parse_uint_range(&rest[1..3], 0, 23)
                .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))?
                as i16;
            let tz_min = parse_uint_range(&rest[4..6], 0, 59)
                .ok_or_else(|| Error::InvalidTimestamp(s.to_string()))?
                as i16;
            let total = tz_hr * 60 + tz_min;
            if rest[0] == b'-' {
                -total
            } else {
                total
            }
        } else {
            return Err(Error::InvalidTimestamp(s.to_string()));
        };

        Ok(Self {
            year,
            month,
            day,
            hour,
            minute,
            second,
            nanos,
            offset_minutes,
        })
    }

    /// Reports whether this timestamp represents Go's zero instant
    /// (`0001-01-01T00:00:00Z`), used for `json:",omitzero"`.
    pub fn is_zero(&self) -> bool {
        self.nanos == 0 && self.utc_seconds_since_0001() == 0
    }

    /// Formats this timestamp as RFC 3339 Nano matching Go's `Time.MarshalJSON`:
    /// trailing fractional zeros are stripped (and `.` omitted when `nanos == 0`),
    /// and a zero UTC offset always formats as `Z`.
    pub fn to_rfc3339(&self) -> String {
        let mut out = String::with_capacity(35);
        let _ = write!(
            out,
            "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}",
            self.year, self.month, self.day, self.hour, self.minute, self.second
        );
        if self.nanos > 0 {
            let mut frac = format!("{:09}", self.nanos);
            while frac.ends_with('0') {
                frac.pop();
            }
            out.push('.');
            out.push_str(&frac);
        }
        if self.offset_minutes == 0 {
            out.push('Z');
        } else {
            let sign = if self.offset_minutes < 0 { '-' } else { '+' };
            let abs = self.offset_minutes.unsigned_abs();
            let _ = write!(out, "{sign}{:02}:{:02}", abs / 60, abs % 60);
        }
        out
    }

    fn utc_seconds_since_0001(&self) -> i64 {
        const EPOCH_0001_DAYS: i64 = -719_162; // days_from_civil(1, 1, 1)
        let days = days_from_civil(i64::from(self.year), self.month, self.day) - EPOCH_0001_DAYS;
        let clock =
            i64::from(self.hour) * 3600 + i64::from(self.minute) * 60 + i64::from(self.second);
        days * 86_400 + clock - i64::from(self.offset_minutes) * 60
    }
}

impl Default for GoTime {
    fn default() -> Self {
        Self::ZERO
    }
}

impl fmt::Display for GoTime {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.to_rfc3339())
    }
}

impl Serialize for GoTime {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.to_rfc3339())
    }
}

impl<'de> Deserialize<'de> for GoTime {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        GoTime::parse(&s).map_err(de::Error::custom)
    }
}

fn parse_uint_range(bytes: &[u8], min: u32, max: u32) -> Option<u32> {
    let mut val: u32 = 0;
    for &b in bytes {
        if !b.is_ascii_digit() {
            return None;
        }
        val = val * 10 + u32::from(b - b'0');
    }
    if (min..=max).contains(&val) {
        Some(val)
    } else {
        None
    }
}

fn days_in_month(year: i32, month: u8) -> u8 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if (year % 4 == 0 && year % 100 != 0) || year % 400 == 0 {
                29
            } else {
                28
            }
        }
        _ => 0,
    }
}

fn days_from_civil(year: i64, month: u8, day: u8) -> i64 {
    let y = year - i64::from(month <= 2);
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let m = i64::from(month);
    let d = i64::from(day);
    let doy = (153 * (m + if m > 2 { -3 } else { 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// Authority binding mirroring Go's `PlanAuthorityBinding` in `plan.go`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PlanAuthorityBinding {
    #[serde(
        rename = "bead_incarnation",
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "is_zero_i64"
    )]
    pub task_incarnation: i64,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub child_instance_id: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub child_instance_ids: Vec<String>,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub decision_id: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "is_zero_i64"
    )]
    pub decision_rev: i64,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub receipt_id: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub target_id: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "is_zero_i64"
    )]
    pub attempt: i64,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub slot_id: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub slot_ids: Vec<String>,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub intent_key: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub intent_keys: Vec<String>,
    #[serde(default, skip_serializing_if = "is_none_or_zero_time")]
    pub use_until: Option<GoTime>,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "is_false"
    )]
    pub standalone: bool,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub standalone_proof: String,
}

/// Execution plan mirroring Go's `Plan` in `plan.go`.
///
/// Struct tags keep the pre-rename Go names (`bead`, `bead_incarnation`) so
/// deserialization works directly on normalized (`old_view_of`) payloads and
/// serialization preserves Go field order and `omitempty`/`omitzero` semantics.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Plan {
    #[serde(
        rename = "bead",
        default,
        deserialize_with = "deserialize_null_default"
    )]
    pub task: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub actor: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub source: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub authority: Option<PlanAuthorityBinding>,
    /// Go's `[]Step` without `omitempty` distinguishes `nil` (`"steps":null`)
    /// from an empty slice (`"steps":[]`).
    #[serde(default)]
    pub steps: Option<Vec<Step>>,
}

impl Plan {
    /// Returns the steps slice, or an empty slice when `steps` is `None`.
    pub fn steps(&self) -> &[Step] {
        self.steps.as_deref().unwrap_or(&[])
    }

    /// Computes this plan's canonical JSON string matching Go's `Plan.canonical()`.
    pub fn canonical(&self) -> Result<String, Error> {
        plan_canonical(self)
    }

    /// Computes this plan's SHA-256 hex digest matching Go's `Plan.digest()`.
    pub fn digest(&self) -> Result<String, Error> {
        plan_digest(self)
    }
}

/// Single step in an execution [`Plan`], mirroring Go's `Step` in `plan.go`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Step {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub op: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub target: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "BTreeMap::is_empty"
    )]
    pub args: BTreeMap<String, String>,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "BTreeMap::is_empty"
    )]
    pub pre: BTreeMap<String, String>,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "String::is_empty"
    )]
    pub text: String,
    #[serde(
        default,
        deserialize_with = "deserialize_null_default",
        skip_serializing_if = "is_zero_i64"
    )]
    pub class: i64,
}

/// Parses a JSON string into a [`Plan`], normalizing new key spellings
/// (`task`→`bead`, `task_incarnation`→`bead_incarnation`) via [`PLAN_SCHEMA`]
/// and strictly rejecting unknown fields (matching Go's `compatjson.Normalize`
/// + `DisallowUnknownFields` decoder).
pub fn parse_plan(input: &str) -> Result<Plan, Error> {
    let val: Value = serde_json::from_str(input)?;
    parse_plan_value(&val)
}

/// Parses a [`serde_json::Value`] into a [`Plan`] with `compatjson.Normalize`
/// key normalization and strict unknown-field rejection.
pub fn parse_plan_value(value: &Value) -> Result<Plan, Error> {
    let normalized = old_view_of(value, &PLAN_SCHEMA);
    let plan: Plan = serde_json::from_value(normalized)?;
    Ok(plan)
}

/// Renders a [`Plan`] into its canonical JSON representation matching Go's
/// `Plan.canonical()`:
/// 1. Maps each step's `op` through [`old_wire_value`].
/// 2. Marshals in Go struct field order with Go `omitempty`/`omitzero` semantics.
/// 3. Applies [`old_view_of`] with [`PLAN_SCHEMA`].
/// 4. Serializes with [`to_canonical_json`] (sorted keys, compact separators,
///    no HTML escaping, Go string & number formatting).
pub fn plan_canonical(plan: &Plan) -> Result<String, Error> {
    let mut digest_plan = plan.clone();
    if let Some(steps) = &mut digest_plan.steps {
        for step in steps {
            let mapped = old_wire_value(&step.op);
            if mapped != step.op {
                step.op = mapped.to_string();
            }
        }
    }
    let marshaled = serde_json::to_value(&digest_plan)?;
    let old = old_view_of(&marshaled, &PLAN_SCHEMA);
    to_canonical_json(&old)
}

/// Computes the lowercase hex SHA-256 digest of a [`Plan`], matching Go's
/// `Plan.digest()`.
pub fn plan_digest(plan: &Plan) -> Result<String, Error> {
    let canonical = plan_canonical(plan)?;
    Ok(sha256_hex(canonical.as_bytes()))
}

// Go's encoding/json treats JSON `null` on any non-pointer field as a no-op
// leaving the field's zero value.
fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    D: Deserializer<'de>,
    T: Default + Deserialize<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}

fn is_false(v: &bool) -> bool {
    !*v
}

fn is_none_or_zero_time(v: &Option<GoTime>) -> bool {
    match v {
        None => true,
        Some(t) => t.is_zero(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pinned_plan_digest_matches_go_plan_test() {
        // Pinned vector from plan_test.go:TestPlanDigestStable.
        let sha = "0123456789abcdef0123456789abcdef01234567";
        let raw = format!(
            r#"{{"bead": "b-1", "steps": [{{"op": "github.pr.merge", "target": "github:acme/app#55", "pre": {{"head_sha": "{sha}"}}}}]}}"#
        );
        let plan = parse_plan(&raw).unwrap();
        assert_eq!(
            plan.canonical().unwrap(),
            format!(
                r#"{{"bead":"b-1","steps":[{{"op":"github.pr.merge","pre":{{"head_sha":"{sha}"}},"target":"github:acme/app#55"}}]}}"#
            )
        );
        assert_eq!(
            plan.digest().unwrap(),
            "17d872b25513168a56d45a35880fef76798d198210ad63725ba7564157342291"
        );
    }

    #[test]
    fn plan_digest_survives_op_and_key_renames() {
        // Mirrors compat_b1_test.go:TestB2PlanDigestSurvivesTheOpSwitch.
        let want_canon = r#"{"bead":"t-1","steps":[{"class":3,"op":"bead.hold","text":"x"}]}"#;
        let want_digest = sha256_hex(want_canon.as_bytes());
        for raw in [
            r#"{"bead":"t-1","steps":[{"op":"bead.hold","text":"x","class":3}]}"#,
            r#"{"task":"t-1","bead":"t-1","steps":[{"op":"bead.hold","text":"x","class":3}]}"#,
            r#"{"task":"t-1","steps":[{"op":"task.hold","text":"x","class":3}]}"#,
        ] {
            let p = parse_plan(raw).unwrap();
            assert_eq!(p.canonical().unwrap(), want_canon);
            assert_eq!(p.digest().unwrap(), want_digest);
        }
    }

    #[test]
    fn plan_steps_nil_vs_empty_and_authority_empty_object() {
        // Missing or null steps -> "steps":null; empty steps -> "steps":[]
        let p_nil = parse_plan(r#"{"task":"t-1"}"#).unwrap();
        assert_eq!(p_nil.canonical().unwrap(), r#"{"bead":"t-1","steps":null}"#);

        let p_null = parse_plan(r#"{"task":"t-1","steps":null}"#).unwrap();
        assert_eq!(
            p_null.canonical().unwrap(),
            r#"{"bead":"t-1","steps":null}"#
        );

        let p_empty = parse_plan(r#"{"task":"t-1","steps":[]}"#).unwrap();
        assert_eq!(p_empty.canonical().unwrap(), r#"{"bead":"t-1","steps":[]}"#);

        // Non-null empty authority object is kept ("authority":{}); null is omitted.
        let p_auth_empty = parse_plan(r#"{"task":"t-1","authority":{},"steps":[]}"#).unwrap();
        assert_eq!(
            p_auth_empty.canonical().unwrap(),
            r#"{"authority":{},"bead":"t-1","steps":[]}"#
        );

        let p_auth_null = parse_plan(r#"{"task":"t-1","authority":null,"steps":[]}"#).unwrap();
        assert_eq!(
            p_auth_null.canonical().unwrap(),
            r#"{"bead":"t-1","steps":[]}"#
        );
    }

    #[test]
    fn parse_plan_rejects_unknown_fields_and_trailing_data() {
        assert!(parse_plan(r#"{"task":"t-1","steps":[],"nope":1}"#).is_err());
        assert!(parse_plan(r#"{"task":"t-1","authority":{"nope":1},"steps":[]}"#).is_err());
        assert!(parse_plan(r#"{"task":"t-1","steps":[{"op":"opaque","nope":1}]}"#).is_err());
        assert!(parse_plan(r#"{"task":"t-1","steps":[]} {}"#).is_err());
    }

    #[test]
    fn go_time_parse_format_and_omitzero() {
        // Zero instant in UTC and equivalent non-UTC offsets are omitted by omitzero.
        for zero_ts in [
            "0001-01-01T00:00:00Z",
            "0001-01-01T00:00:00+00:00",
            "0001-01-01T01:00:00+01:00",
            "0000-12-31T23:00:00-01:00",
        ] {
            let t = GoTime::parse(zero_ts).unwrap();
            assert!(t.is_zero(), "{zero_ts} should be zero");
            let raw = format!(
                r#"{{"task":"t-1","authority":{{"task_incarnation":1,"use_until":"{zero_ts}"}},"steps":[]}}"#
            );
            let p = parse_plan(&raw).unwrap();
            assert_eq!(
                p.canonical().unwrap(),
                r#"{"authority":{"bead_incarnation":1},"bead":"t-1","steps":[]}"#
            );
        }

        // Non-zero timestamps normalize fractional trailing zeros and +00:00 -> Z,
        // while preserving non-zero timezone offsets.
        assert_eq!(
            GoTime::parse("2026-12-21T12:00:00.500000Z")
                .unwrap()
                .to_rfc3339(),
            "2026-12-21T12:00:00.5Z"
        );
        assert_eq!(
            GoTime::parse("2026-12-21T12:00:00.000+00:00")
                .unwrap()
                .to_rfc3339(),
            "2026-12-21T12:00:00Z"
        );
        assert_eq!(
            GoTime::parse("2026-12-21T12:00:00.000000005-05:00")
                .unwrap()
                .to_rfc3339(),
            "2026-12-21T12:00:00.000000005-05:00"
        );
        assert!(!GoTime::parse("0001-01-01T00:00:00.000000001Z")
            .unwrap()
            .is_zero());

        // Invalid timestamps fail.
        for bad in [
            "",
            "2026-02-29T00:00:00Z", // 2026 is not a leap year
            "2026-12-21t12:00:00Z",
            "2026-12-21T12:00:00z",
            "2026-12-21T12:00:00.1234567890Z", // >9 fractional digits
            "2026-12-21T12:00:00+24:00",
        ] {
            assert!(GoTime::parse(bad).is_err(), "{bad:?} should fail");
        }
        // Leap year 2024 Feb 29 succeeds.
        assert!(GoTime::parse("2024-02-29T23:59:59Z").is_ok());
    }
}
