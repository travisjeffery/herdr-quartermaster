use std::fmt::Write as _;
use std::time::{SystemTime, UNIX_EPOCH};

/// Formats a [`SystemTime`] as an RFC 3339 UTC timestamp (`YYYY-MM-DDTHH:MM:SS[.ffffff]Z`),
/// trimming trailing fractional zeros so whole seconds omit the decimal point.
pub fn format_system_time_rfc3339(ts: SystemTime) -> String {
    let (secs, nanos) = match ts.duration_since(UNIX_EPOCH) {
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
    };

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

#[cfg(test)]
mod tests {
    use std::time::Duration;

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
}
