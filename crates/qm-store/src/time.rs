use std::fmt::Write as _;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// Formats a [`SystemTime`] as an RFC 3339 UTC timestamp (`YYYY-MM-DDTHH:MM:SS[.ffffff]Z`),
/// trimming trailing fractional zeros so whole seconds omit the decimal point.
pub fn format_system_time_rfc3339(ts: SystemTime) -> String {
    let (secs, nanos) = system_time_to_unix(ts);

    let days = secs.div_euclid(86_400);
    let secs_of_day = secs.rem_euclid(86_400);
    let (year, month, day) = civil_from_days(days);
    let hour = secs_of_day / 3600;
    let minute = (secs_of_day % 3600) / 60;
    let second = secs_of_day % 60;

    let mut out = String::with_capacity(30);
    let _ = write!(
        out,
        "{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}"
    );
    if nanos > 0 {
        let mut frac = format!("{nanos:09}");
        while frac.ends_with('0') {
            frac.pop();
        }
        out.push('.');
        out.push_str(&frac);
    }
    out.push('Z');
    out
}

/// Truncates `ts` to PostgreSQL's microsecond `timestamptz` precision so a
/// value returned from a write matches a subsequent read.
pub fn truncate_to_micros(ts: SystemTime) -> SystemTime {
    let (secs, nanos) = system_time_to_unix(ts);
    let truncated_nanos = (nanos / 1_000) * 1_000;
    unix_to_system_time(secs, truncated_nanos)
}

/// Parses an RFC 3339 timestamp (with `Z` or `±HH:MM` offset and optional
/// fractional seconds) into a UTC [`SystemTime`].
pub fn parse_rfc3339_utc(raw: &str) -> Result<SystemTime, String> {
    let s = raw.trim();
    let bytes = s.as_bytes();
    if bytes.len() < 20 || bytes[4] != b'-' || bytes[7] != b'-' {
        return Err(format!("invalid RFC 3339 timestamp {raw:?}"));
    }
    if bytes[10] != b'T' && bytes[10] != b't' && bytes[10] != b' ' {
        return Err(format!("invalid RFC 3339 timestamp {raw:?}"));
    }
    if bytes[13] != b':' || bytes[16] != b':' {
        return Err(format!("invalid RFC 3339 timestamp {raw:?}"));
    }

    let year: i64 = parse_digits(&s[0..4], raw)?;
    let month: u32 = parse_digits(&s[5..7], raw)?;
    let day: u32 = parse_digits(&s[8..10], raw)?;
    let hour: i64 = parse_digits(&s[11..13], raw)?;
    let minute: i64 = parse_digits(&s[14..16], raw)?;
    let second: i64 = parse_digits(&s[17..19], raw)?;

    validate_date_time(year, month, day, hour, minute, second, raw)?;

    let mut idx = 19usize;
    let mut nanos: u32 = 0;
    if idx < bytes.len() && bytes[idx] == b'.' {
        idx += 1;
        let frac_start = idx;
        while idx < bytes.len() && bytes[idx].is_ascii_digit() {
            idx += 1;
        }
        let frac = &s[frac_start..idx];
        if frac.is_empty() {
            return Err(format!("invalid fractional seconds in {raw:?}"));
        }
        let mut scale = 100_000_000u32;
        for b in frac.bytes().take(9) {
            nanos += u32::from(b - b'0') * scale;
            scale /= 10;
        }
    }

    let offset_secs: i64 = if idx == bytes.len() - 1 && matches!(bytes[idx], b'Z' | b'z') {
        0
    } else if idx + 6 == bytes.len() && matches!(bytes[idx], b'+' | b'-') && bytes[idx + 3] == b':'
    {
        let sign = if bytes[idx] == b'+' { 1i64 } else { -1i64 };
        let off_h: i64 = parse_digits(&s[idx + 1..idx + 3], raw)?;
        let off_m: i64 = parse_digits(&s[idx + 4..idx + 6], raw)?;
        if off_h > 23 || off_m > 59 {
            return Err(format!("invalid timezone offset in {raw:?}"));
        }
        sign * (off_h * 3600 + off_m * 60)
    } else {
        return Err(format!("missing or invalid timezone offset in {raw:?}"));
    };

    let days = days_from_civil(year, month, day);
    let secs = days * 86_400 + hour * 3600 + minute * 60 + second - offset_secs;
    Ok(unix_to_system_time(secs, nanos))
}

/// Parses a duration string in Go style (e.g. `30m`, `1h`, `1h30m`, `90s`, `1d`)
/// into whole seconds, matching Go's `parseWatchDuration`.
pub fn parse_duration_seconds(raw: &str) -> Result<i64, String> {
    let s = raw.trim();
    if s.is_empty() {
        return Err("duration is empty".to_string());
    }
    let bytes = s.as_bytes();
    let mut i = 0usize;
    let mut total_secs: i64 = 0;
    let mut saw_any = false;
    while i < bytes.len() {
        let num_start = i;
        while i < bytes.len() && bytes[i].is_ascii_digit() {
            i += 1;
        }
        if i == num_start {
            return Err(format!("invalid duration {raw:?}"));
        }
        let val: i64 = s[num_start..i]
            .parse()
            .map_err(|_| format!("invalid duration {raw:?}"))?;
        let unit_start = i;
        while i < bytes.len() && !bytes[i].is_ascii_digit() {
            i += 1;
        }
        let unit = &s[unit_start..i];
        let mult: i64 = match unit {
            "s" => 1,
            "m" => 60,
            "h" => 3600,
            "d" => 86_400,
            _ => return Err(format!("unsupported duration unit {unit:?} in {raw:?}")),
        };
        let add = val
            .checked_mul(mult)
            .ok_or_else(|| format!("duration overflow in {raw:?}"))?;
        total_secs = total_secs
            .checked_add(add)
            .ok_or_else(|| format!("duration overflow in {raw:?}"))?;
        saw_any = true;
    }
    if !saw_any {
        return Err(format!("invalid duration {raw:?}"));
    }
    Ok(total_secs)
}

fn system_time_to_unix(ts: SystemTime) -> (i64, u32) {
    match ts.duration_since(UNIX_EPOCH) {
        Ok(d) => (d.as_secs() as i64, d.subsec_nanos()),
        Err(err) => {
            let d = err.duration();
            let s = d.as_secs() as i64;
            let n = d.subsec_nanos();
            if n == 0 {
                (-s, 0)
            } else {
                (-s - 1, 1_000_000_000 - n)
            }
        }
    }
}

fn unix_to_system_time(secs: i64, nanos: u32) -> SystemTime {
    if secs >= 0 {
        UNIX_EPOCH + Duration::new(secs as u64, nanos)
    } else if nanos == 0 {
        UNIX_EPOCH - Duration::new((-secs) as u64, 0)
    } else {
        UNIX_EPOCH - Duration::new((-secs - 1) as u64, 1_000_000_000 - nanos)
    }
}

fn parse_digits<T: std::str::FromStr>(slice: &str, full: &str) -> Result<T, String> {
    if !slice.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!("invalid RFC 3339 timestamp {full:?}"));
    }
    slice
        .parse::<T>()
        .map_err(|_| format!("invalid RFC 3339 timestamp {full:?}"))
}

fn validate_date_time(
    year: i64,
    month: u32,
    day: u32,
    hour: i64,
    minute: i64,
    second: i64,
    raw: &str,
) -> Result<(), String> {
    if !(1..=12).contains(&month) {
        return Err(format!("invalid month in {raw:?}"));
    }
    let max_day = days_in_month(year, month);
    if day < 1 || day > max_day {
        return Err(format!("invalid day in {raw:?}"));
    }
    if !(0..=23).contains(&hour) || !(0..=59).contains(&minute) || !(0..=59).contains(&second) {
        return Err(format!("invalid time in {raw:?}"));
    }
    Ok(())
}

fn is_leap_year(year: i64) -> bool {
    (year % 4 == 0 && year % 100 != 0) || (year % 400 == 0)
}

fn days_in_month(year: i64, month: u32) -> u32 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if is_leap_year(year) {
                29
            } else {
                28
            }
        }
        _ => 0,
    }
}

/// Converts days since 1970-01-01 to proleptic Gregorian `(year, month, day)`.
fn civil_from_days(days_since_epoch: i64) -> (i64, u8, u8) {
    let z = days_since_epoch + 719_468;
    let era = z.div_euclid(146_097);
    let doe = (z - era * 146_097) as u64;
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let y = yoe as i64 + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = y + i64::from(m <= 2);
    (year, m as u8, d as u8)
}

/// Converts proleptic Gregorian `(year, month, day)` to days since 1970-01-01.
fn days_from_civil(year: i64, month: u32, day: u32) -> i64 {
    let y = year - i64::from(month <= 2);
    let era = y.div_euclid(400);
    let yoe = (y - era * 400) as u64;
    let m = month as u64;
    let d = day as u64;
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe as i64 - 719_468
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn formats_epoch_and_microseconds() {
        assert_eq!(
            format_system_time_rfc3339(UNIX_EPOCH),
            "1970-01-01T00:00:00Z"
        );

        let ts = UNIX_EPOCH + Duration::new(1_797_897_600, 500_000_000);
        assert_eq!(format_system_time_rfc3339(ts), "2026-12-22T00:00:00.5Z");

        let ts_us = UNIX_EPOCH + Duration::new(1_709_251_199, 123_456_000);
        assert_eq!(
            format_system_time_rfc3339(ts_us),
            "2024-02-29T23:59:59.123456Z"
        );
    }

    #[test]
    fn formats_pre_epoch_timestamps() {
        let before = UNIX_EPOCH - Duration::new(1, 0);
        assert_eq!(format_system_time_rfc3339(before), "1969-12-31T23:59:59Z");

        let before_frac = UNIX_EPOCH - Duration::new(0, 250_000_000);
        assert_eq!(
            format_system_time_rfc3339(before_frac),
            "1969-12-31T23:59:59.75Z"
        );
    }

    #[test]
    fn parses_rfc3339_round_trip_and_offsets() {
        for raw in [
            "1970-01-01T00:00:00Z",
            "2026-12-05T09:29:27.697928Z",
            "2024-02-29T23:59:59.123456Z",
            "1969-12-31T23:59:59.75Z",
        ] {
            let parsed = parse_rfc3339_utc(raw).unwrap();
            assert_eq!(format_system_time_rfc3339(parsed), raw);
        }

        let offset = parse_rfc3339_utc("2026-12-05T04:29:27.5-05:00").unwrap();
        assert_eq!(format_system_time_rfc3339(offset), "2026-12-05T09:29:27.5Z");

        assert!(parse_rfc3339_utc("2025-02-29T00:00:00Z").is_err());
        assert!(parse_rfc3339_utc("not-a-timestamp").is_err());
    }

    #[test]
    fn parses_durations_matching_go() {
        assert_eq!(parse_duration_seconds("30m").unwrap(), 1800);
        assert_eq!(parse_duration_seconds("1h").unwrap(), 3600);
        assert_eq!(parse_duration_seconds("1h30m").unwrap(), 5400);
        assert_eq!(parse_duration_seconds("1d").unwrap(), 86_400);
        assert_eq!(parse_duration_seconds("45m0s").unwrap(), 2700);
        assert_eq!(parse_duration_seconds("90s").unwrap(), 90);
        assert!(parse_duration_seconds("").is_err());
        assert!(parse_duration_seconds("10w").is_err());
        assert!(parse_duration_seconds("abc").is_err());
    }
}
