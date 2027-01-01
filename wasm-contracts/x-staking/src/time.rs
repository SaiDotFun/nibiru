//! UTC text in the two formats the Go module uses.
use nibiru_std::cw::Timestamp;

/// Go's zero `time.Time`, returned when a redelegation completes at once.
const GO_ZERO: &str = "0001-01-01T00:00:00Z";

fn seconds_text(time: Timestamp) -> String {
    let seconds = time.seconds();
    let (days, rest) = ((seconds / 86_400) as i64, seconds % 86_400);
    // Days since 0000-03-01, split into 400-year eras.
    let shifted = days + 719_468;
    let (era, day_of_era) = (shifted / 146_097, shifted % 146_097);
    let year_of_era = (day_of_era - day_of_era / 1_460 + day_of_era / 36_524
        - day_of_era / 146_096)
        / 365;
    let day_of_year =
        day_of_era - (365 * year_of_era + year_of_era / 4 - year_of_era / 100);
    let shifted_month = (5 * day_of_year + 2) / 153;
    let day = day_of_year - (153 * shifted_month + 2) / 5 + 1;
    let month = if shifted_month < 10 {
        shifted_month + 3
    } else {
        shifted_month - 9
    };
    let year = year_of_era + era * 400 + i64::from(month <= 2);
    format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}",
        rest / 3_600,
        rest / 60 % 60,
        rest % 60
    )
}

/// `sdk.FormatTimeBytes`: fixed width, so text order is time order.
pub fn sortable(time: Timestamp) -> String {
    format!("{}.{:09}", seconds_text(time), time.subsec_nanos())
}

/// `time.RFC3339`, used in events.
pub fn rfc3339(time: Option<Timestamp>) -> String {
    time.map_or_else(|| GO_ZERO.to_string(), |t| seconds_text(t) + "Z")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_go_formats() {
        for (nanos, text) in [
            (0, "1970-01-01T00:00:00.000000000"),
            (951_782_400_000_000_001, "2000-02-29T00:00:00.000000001"),
            (1_798_761_599_999_999_999, "2026-12-31T23:59:59.999999999"),
            (4_107_542_400_000_000_000, "2100-03-01T00:00:00.000000000"),
        ] {
            assert_eq!(sortable(Timestamp::from_nanos(nanos)), text);
        }
        assert_eq!(
            rfc3339(Some(Timestamp::from_seconds(951_782_400))),
            "2000-02-29T00:00:00Z"
        );
        assert_eq!(rfc3339(None), GO_ZERO);
    }
}
