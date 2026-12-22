//! Go-parity canonical and compact JSON serialization plus SHA-256 helpers.
//!
//! Matches Go's `encoding/json` (`Encoder` with `SetEscapeHTML(false)`) as used
//! by `Plan.canonical()` and `internal/store/canonical.go`.

use std::fmt::Write as _;

use serde_json::{Number, Value};
use sha2::{Digest, Sha256};

use crate::error::Error;

/// Serializes `value` as deterministic canonical JSON: object keys sorted by
/// UTF-8 byte order (`sort.Strings`), compact separators, HTML escaping
/// disabled, Go string escaping, and Go number formatting.
pub fn to_canonical_json(value: &Value) -> Result<String, Error> {
    let mut out = String::new();
    write_canonical_json(&mut out, value)?;
    Ok(out)
}

/// Appends canonical JSON for `value` to `out`.
pub fn write_canonical_json(out: &mut String, value: &Value) -> Result<(), Error> {
    write_json(out, value, true)
}

/// Serializes `value` as compact JSON preserving object member order, with
/// HTML escaping disabled, Go string escaping, and Go number formatting.
pub fn to_compact_json(value: &Value) -> Result<String, Error> {
    let mut out = String::new();
    write_compact_json(&mut out, value)?;
    Ok(out)
}

/// Appends compact JSON (preserving member order) for `value` to `out`.
pub fn write_compact_json(out: &mut String, value: &Value) -> Result<(), Error> {
    write_json(out, value, false)
}

/// Returns the lowercase hex SHA-256 digest of `bytes`.
pub fn sha256_hex(bytes: &[u8]) -> String {
    hex::encode(Sha256::digest(bytes))
}

/// Returns the lowercase hex SHA-256 digest of [`to_canonical_json`]`(value)`.
pub fn canonical_sha256(value: &Value) -> Result<String, Error> {
    let canonical = to_canonical_json(value)?;
    Ok(sha256_hex(canonical.as_bytes()))
}

fn write_json(out: &mut String, value: &Value, sort_keys: bool) -> Result<(), Error> {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(true) => out.push_str("true"),
        Value::Bool(false) => out.push_str("false"),
        Value::Number(n) => write_go_number(out, n)?,
        Value::String(s) => write_go_string(out, s),
        Value::Array(arr) => {
            out.push('[');
            for (i, elem) in arr.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_json(out, elem, sort_keys)?;
            }
            out.push(']');
        }
        Value::Object(map) => {
            out.push('{');
            if sort_keys {
                let mut entries: Vec<(&str, &Value)> =
                    map.iter().map(|(k, v)| (k.as_str(), v)).collect();
                entries.sort_unstable_by_key(|(k, _)| *k);
                for (i, (k, v)) in entries.into_iter().enumerate() {
                    if i > 0 {
                        out.push(',');
                    }
                    write_go_string(out, k);
                    out.push(':');
                    write_json(out, v, true)?;
                }
            } else {
                for (i, (k, v)) in map.iter().enumerate() {
                    if i > 0 {
                        out.push(',');
                    }
                    write_go_string(out, k);
                    out.push(':');
                    write_json(out, v, false)?;
                }
            }
            out.push('}');
        }
    }
    Ok(())
}

/// Formats a JSON string matching Go 1.26's `encoding/json` `appendString` with
/// `escapeHTML = false`:
/// - `"` and `\` are backslash-escaped
/// - `\b`, `\f`, `\n`, `\r`, `\t` use their short escapes
/// - other ASCII control bytes `< 0x20` use lowercase `\u00xx`
/// - `<`, `>`, `&` are left unescaped (`SetEscapeHTML(false)`)
/// - U+2028 and U+2029 are escaped unconditionally (Go's JSONP safety rule)
pub fn write_go_string(out: &mut String, s: &str) {
    const HEX: &[u8; 16] = b"0123456789abcdef";

    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{0008}' => out.push_str("\\b"),
            '\u{000C}' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                let b = c as u8;
                out.push_str("\\u00");
                out.push(HEX[(b >> 4) as usize] as char);
                out.push(HEX[(b & 0x0f) as usize] as char);
            }
            // Go escapes U+2028/U+2029 unconditionally even with SetEscapeHTML(false).
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            c => out.push(c),
        }
    }
    out.push('"');
}

/// Formats a `serde_json::Number` preserving exact integers (`i64`/`u64`) and
/// formatting floats via [`format_go_f64`], matching Go's `UseNumber` decode
/// path in `internal/store/canonical.go`.
pub fn write_go_number(out: &mut String, n: &Number) -> Result<(), Error> {
    if let Some(i) = n.as_i64() {
        let _ = write!(out, "{i}");
        Ok(())
    } else if let Some(u) = n.as_u64() {
        let _ = write!(out, "{u}");
        Ok(())
    } else if let Some(f) = n.as_f64() {
        format_go_f64(out, f)
    } else {
        out.push_str(&n.to_string());
        Ok(())
    }
}

/// Formats an `f64` identically to Go's `encoding/json` `float64Encoder`:
/// - Shortest round-trip decimal digits (matching `strconv.AppendFloat(..., -1, 64)`).
/// - Plain decimal inside `[1e-6, 1e21)` (and for `0.0` / `-0.0`); integers never
///   gain a trailing `.0`.
/// - Scientific notation outside `[1e-6, 1e21)` with explicit `+` or `-` on the
///   exponent and no leading zero padding on single-digit negative exponents
///   (Go's `encoding/json/encode.go` strips `e-07`..`e-09` down to `e-7`..`e-9`).
/// - `-0.0` formats as `"-0"` (matching Go's `strconv.AppendFloat`, unlike RFC 8785).
pub fn format_go_f64(out: &mut String, f: f64) -> Result<(), Error> {
    if !f.is_finite() {
        return Err(Error::NonFiniteFloat(f));
    }
    if f == 0.0 {
        if f.is_sign_negative() {
            out.push_str("-0");
        } else {
            out.push('0');
        }
        return Ok(());
    }

    if f.is_sign_negative() {
        out.push('-');
    }
    let abs = f.abs();

    // Obtain shortest round-trip IEEE-754 decimal digits with round-half-to-even
    // tie-breaking via serde_json::Number (backed by zmij/Schubfach), matching
    // Go's Ryu-based strconv.AppendFloat(..., -1, 64) and RFC 8785.
    // Note: Rust's std `{:e}` breaks exact decimal midpoint ties half-up
    // (e.g. 0x43143ff3c1cb0959 formats as ...6.3 instead of Go's ...6.2).
    let raw = Number::from_f64(abs)
        .expect("finite positive f64 is always representable as serde_json::Number")
        .to_string();
    let (digits, exp) = extract_digits_and_exp(&raw);

    if !(1e-6..1e21).contains(&abs) {
        out.push_str(&digits[..1]);
        if digits.len() > 1 {
            out.push('.');
            out.push_str(&digits[1..]);
        }
        out.push('e');
        if exp >= 0 {
            let _ = write!(out, "+{exp}");
        } else {
            // Go's encoding/json strips the leading zero from e-07..e-09
            // ("clean up e-09 to e-9").
            let _ = write!(out, "-{}", -exp);
        }
        return Ok(());
    }

    let num_digits = digits.len() as i32;
    let decimal_pos = exp + 1;

    if decimal_pos <= 0 {
        out.push_str("0.");
        for _ in 0..(-decimal_pos) {
            out.push('0');
        }
        out.push_str(&digits);
    } else if decimal_pos >= num_digits {
        out.push_str(&digits);
        for _ in 0..(decimal_pos - num_digits) {
            out.push('0');
        }
    } else {
        let split = decimal_pos as usize;
        out.push_str(&digits[..split]);
        out.push('.');
        out.push_str(&digits[split..]);
    }
    Ok(())
}

/// Extracts significant decimal digits (leading and trailing zeros stripped)
/// and base-10 exponent from a positive finite decimal/scientific string.
fn extract_digits_and_exp(s: &str) -> (String, i32) {
    let (mant, exp_base) = match s.find(['e', 'E']) {
        Some(idx) => {
            let e: i32 = s[idx + 1..]
                .parse()
                .expect("finite float exponent is a valid i32");
            (&s[..idx], e)
        }
        None => (s, 0),
    };

    let mut raw_digits = String::with_capacity(mant.len());
    let mut digits_before_dot: i32 = 0;
    let mut dot_seen = false;
    for b in mant.bytes() {
        if b == b'.' {
            dot_seen = true;
        } else {
            raw_digits.push(b as char);
            if !dot_seen {
                digits_before_dot += 1;
            }
        }
    }

    let lead_zeros = raw_digits
        .bytes()
        .position(|b| b != b'0')
        .expect("nonzero float always has a nonzero digit");
    let exp = digits_before_dot - 1 - (lead_zeros as i32) + exp_base;
    let digits = raw_digits[lead_zeros..].trim_end_matches('0').to_string();
    (digits, exp)
}

#[cfg(test)]
mod tests {
    use serde_json::{json, Value};

    use super::*;

    fn fmt_f64(f: f64) -> String {
        let mut s = String::new();
        format_go_f64(&mut s, f).unwrap();
        s
    }

    #[test]
    fn go_float64_rfc8785_and_boundary_vectors() {
        // Vectors directly from Go 1.26.7 encoding/json/internal/jsonwire/encode_test.go.
        let cases: &[(f64, &str)] = &[
            (std::f64::consts::E, "2.718281828459045"),
            (std::f64::consts::PI, "3.141592653589793"),
            (f64::from_bits(0x0000_0000_0000_0000), "0"),
            (f64::from_bits(0x8000_0000_0000_0000), "-0"),
            (f64::from_bits(0x0000_0000_0000_0001), "5e-324"),
            (f64::from_bits(0x8000_0000_0000_0001), "-5e-324"),
            (
                f64::from_bits(0x7fef_ffff_ffff_ffff),
                "1.7976931348623157e+308",
            ),
            (
                f64::from_bits(0xffef_ffff_ffff_ffff),
                "-1.7976931348623157e+308",
            ),
            (f64::from_bits(0x4340_0000_0000_0000), "9007199254740992"),
            (f64::from_bits(0xc340_0000_0000_0000), "-9007199254740992"),
            (
                f64::from_bits(0x4430_0000_0000_0000),
                "295147905179352830000",
            ),
            (
                f64::from_bits(0x44b5_2d02_c7e1_4af5),
                "9.999999999999997e+22",
            ),
            (f64::from_bits(0x44b5_2d02_c7e1_4af6), "1e+23"),
            (
                f64::from_bits(0x44b5_2d02_c7e1_4af7),
                "1.0000000000000001e+23",
            ),
            (
                f64::from_bits(0x444b_1ae4_d6e2_ef4e),
                "999999999999999700000",
            ),
            (
                f64::from_bits(0x444b_1ae4_d6e2_ef4f),
                "999999999999999900000",
            ),
            (f64::from_bits(0x444b_1ae4_d6e2_ef50), "1e+21"),
            (
                f64::from_bits(0x3eb0_c6f7_a0b5_ed8c),
                "9.999999999999997e-7",
            ),
            (f64::from_bits(0x3eb0_c6f7_a0b5_ed8d), "0.000001"),
            (f64::from_bits(0x41b3_de43_5555_5553), "333333333.3333332"),
            (f64::from_bits(0x41b3_de43_5555_5554), "333333333.33333325"),
            (f64::from_bits(0x41b3_de43_5555_5555), "333333333.3333333"),
            (f64::from_bits(0x41b3_de43_5555_5556), "333333333.3333334"),
            (f64::from_bits(0x41b3_de43_5555_5557), "333333333.33333343"),
            (
                f64::from_bits(0xbecb_f647_612f_3696),
                "-0.0000033333333333333333",
            ),
            (f64::from_bits(0x4314_3ff3_c1cb_0959), "1424953923781206.2"),
            // Additional boundary and exponent-cleanup cases:
            (1.0, "1"),
            (-1.0, "-1"),
            (100.0, "100"),
            (1.5, "1.5"),
            (-0.25, "-0.25"),
            (1.5e-7, "1.5e-7"),
            (-1.5e-7, "-1.5e-7"),
            (1e-9, "1e-9"),
            (1e-10, "1e-10"),
            (1e21, "1e+21"),
            (-1e21, "-1e+21"),
        ];

        for &(val, want) in cases {
            assert_eq!(fmt_f64(val), want, "format_go_f64({val:?})");
        }

        let mut buf = String::new();
        assert!(format_go_f64(&mut buf, f64::NAN).is_err());
        assert!(format_go_f64(&mut buf, f64::INFINITY).is_err());
        assert!(format_go_f64(&mut buf, f64::NEG_INFINITY).is_err());
    }

    #[test]
    fn go_string_escaping_matches_go_1_26() {
        let mut s = String::new();
        write_go_string(
            &mut s,
            "\x00\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x1f\"\\<>&\x7f\u{2028}\u{2029}café🚀",
        );
        assert_eq!(
            s,
            "\"\\u0000\\u0007\\b\\t\\n\\u000b\\f\\r\\u000e\\u001f\\\"\\\\<>&\x7f\\u2028\\u2029café🚀\""
        );
    }

    #[test]
    fn integers_preserve_precision_and_never_gain_trailing_dot_zero() {
        let v: Value = serde_json::from_str(
            r#"{"z":0,"neg":-42,"i64_max":9223372036854775807,"i64_min":-9223372036854775808,"u64_max":18446744073709551615,"precise":9007199254740993,"flt_int":1.0,"flt":1.5,"tiny":1.5e-7,"huge":1e21}"#,
        )
        .unwrap();
        let got = to_canonical_json(&v).unwrap();
        assert_eq!(
            got,
            r#"{"flt":1.5,"flt_int":1,"huge":1e+21,"i64_max":9223372036854775807,"i64_min":-9223372036854775808,"neg":-42,"precise":9007199254740993,"tiny":1.5e-7,"u64_max":18446744073709551615,"z":0}"#
        );
    }

    #[test]
    fn canonical_sorts_keys_while_compact_preserves_order() {
        let v: Value = serde_json::from_str(r#"{"z":1,"a":2,"B":3,"0":4}"#).unwrap();
        assert_eq!(to_compact_json(&v).unwrap(), r#"{"z":1,"a":2,"B":3,"0":4}"#);
        assert_eq!(
            to_canonical_json(&v).unwrap(),
            r#"{"0":4,"B":3,"a":2,"z":1}"#
        );
        assert_eq!(
            canonical_sha256(&v).unwrap(),
            sha256_hex(br#"{"0":4,"B":3,"a":2,"z":1}"#)
        );
        assert_eq!(
            to_canonical_json(&json!([null, true, false])).unwrap(),
            "[null,true,false]"
        );
    }
}
