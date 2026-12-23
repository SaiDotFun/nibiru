//! Comparison of stored attribute values with query operands. Numbers compare
//! exactly at any size, without floating point.

use std::cmp::Ordering;

use crate::syntax::Op;

/// Seconds since the Unix epoch and nanoseconds within the second.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub struct Timestamp {
    seconds: i64,
    nanos: u32,
}

impl Timestamp {
    /// Parses `yyyy-mm-dd`.
    pub(crate) fn parse_date(s: &str) -> Option<Self> {
        let (seconds, rest) = date(s.as_bytes())?;
        rest.is_empty().then_some(Timestamp { seconds, nanos: 0 })
    }

    /// Parses RFC 3339 as Go's `time.Parse` does: the hour may have one digit,
    /// a comma may start the fraction, and digits past nanoseconds are cut.
    pub(crate) fn parse_time(s: &str) -> Option<Self> {
        let (day, rest) = date(s.as_bytes())?;
        let rest = rest.strip_prefix(b"T")?;
        let hour_digits = rest
            .iter()
            .take(2)
            .take_while(|b| b.is_ascii_digit())
            .count();
        let (hour, rest) = number(rest, hour_digits.max(1), 23)?;
        let (minute, rest) = number(rest.strip_prefix(b":")?, 2, 59)?;
        let (second, mut rest) = number(rest.strip_prefix(b":")?, 2, 59)?;

        let mut nanos = 0;
        if let [b'.' | b',', fraction @ ..] = rest {
            let digits =
                fraction.iter().take_while(|b| b.is_ascii_digit()).count();
            if digits == 0 {
                return None;
            }
            let digit_values = fraction[..digits].iter().map(|b| b - b'0');
            for digit in digit_values.chain(std::iter::repeat(0)).take(9) {
                nanos = nanos * 10 + u32::from(digit);
            }
            rest = &fraction[digits..];
        }

        let offset = match rest {
            b"Z" => 0,
            [sign @ (b'+' | b'-'), zone @ ..] => {
                let (hours, zone) = number(zone, 2, 24)?;
                let (minutes, zone) = number(zone.strip_prefix(b":")?, 2, 60)?;
                if !zone.is_empty() {
                    return None;
                }
                (hours * 3600 + minutes * 60)
                    * if *sign == b'-' { -1 } else { 1 }
            }
            _ => return None,
        };
        let seconds = day + hour * 3600 + minute * 60 + second - offset;
        Some(Timestamp { seconds, nanos })
    }
}

/// Reads exactly `digits` digits with a value of at most `max`.
fn number(s: &[u8], digits: usize, max: i64) -> Option<(i64, &[u8])> {
    let (head, rest) = s.split_at_checked(digits)?;
    let mut n = 0;
    for b in head {
        n = n * 10 + i64::from(char::from(*b).to_digit(10)?);
    }
    (n <= max).then_some((n, rest))
}

/// Reads `yyyy-mm-dd` and returns the seconds from the epoch to that day.
fn date(s: &[u8]) -> Option<(i64, &[u8])> {
    let (year, rest) = number(s, 4, 9999)?;
    let (month, rest) = number(rest.strip_prefix(b"-")?, 2, 12)?;
    let (day, rest) = number(rest.strip_prefix(b"-")?, 2, 31)?;
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let month_days = match month {
        2 if leap => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    };
    if month == 0 || day == 0 || day > month_days {
        return None;
    }
    // Count from March so that the leap day is the last day of a year.
    let (y, m) = if month > 2 {
        (year, month - 3)
    } else {
        (year - 1, month + 9)
    };
    let days = 365 * y + y.div_euclid(4) - y.div_euclid(100)
        + y.div_euclid(400)
        + (153 * m + 2) / 5
        + day
        - 1
        - 719_468;
    Some((days * 86_400, rest))
}

/// A plain decimal number, borrowed from its text without extra zeros.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct Decimal<'a> {
    negative: bool,
    whole: &'a str,
    fraction: &'a str,
}

impl<'a> Decimal<'a> {
    fn parse(s: &'a str, allow_fraction: bool) -> Option<Self> {
        let digits = s.strip_prefix(['+', '-']).unwrap_or(s);
        let (whole, fraction) = match digits.split_once('.') {
            Some(parts) if allow_fraction => parts,
            Some(_) => return None,
            None => (digits, ""),
        };
        let all_digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit());
        if whole.len() + fraction.len() == 0
            || !all_digits(whole)
            || !all_digits(fraction)
        {
            return None;
        }
        let whole = whole.trim_start_matches('0');
        let fraction = fraction.trim_end_matches('0');
        let zero = whole.is_empty() && fraction.is_empty();
        Some(Decimal {
            negative: s.starts_with('-') && !zero,
            whole,
            fraction,
        })
    }
}

impl Ord for Decimal<'_> {
    fn cmp(&self, other: &Self) -> Ordering {
        let size = |a: &Self, b: &Self| {
            let whole = a
                .whole
                .len()
                .cmp(&b.whole.len())
                .then_with(|| a.whole.cmp(b.whole));
            whole.then_with(|| a.fraction.cmp(b.fraction))
        };
        match (self.negative, other.negative) {
            (false, false) => size(self, other),
            (true, true) => size(other, self),
            (negative, _) => {
                if negative {
                    Ordering::Less
                } else {
                    Ordering::Greater
                }
            }
        }
    }
}

impl PartialOrd for Decimal<'_> {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Bounds {
    /// Only integers match, unless some operand has a decimal point.
    Number {
        fractions: bool,
        bounds: Vec<(Op, String)>,
    },
    Time(Vec<(Op, Timestamp)>),
}

/// A test on one stored value.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Test {
    Exists,
    Equals(String),
    Contains(String),
    /// The value is a JSON string with this content.
    JsonEquals(String),
    /// One value must satisfy every bound.
    Range(Bounds),
}

impl Test {
    /// `trim` ignores spaces around numbers, as transaction search does and
    /// block search does not.
    pub(crate) fn accepts(&self, value: &str, trim: bool) -> bool {
        match self {
            Test::Exists => true,
            Test::Equals(s) => value == s,
            Test::Contains(s) => value.contains(s.as_str()),
            Test::JsonEquals(s) => {
                value.trim_start().starts_with('"')
                    && unquote(value.trim_start()).is_some_and(|v| v == *s)
            }
            Test::Range(Bounds::Number { fractions, bounds }) => {
                let value = if trim { value.trim() } else { value };
                let unquoted;
                let value = match *fractions {
                    true => match unquote(value) {
                        Some(v) => {
                            unquoted = v;
                            unquoted.as_ref()
                        }
                        None => return false,
                    },
                    false => value,
                };
                let Some(value) = Decimal::parse(value, *fractions) else {
                    return false;
                };
                bounds.iter().all(|(op, operand)| {
                    let operand = Decimal::parse(operand, true);
                    operand
                        .is_some_and(|operand| compare(*op, value.cmp(&operand)))
                })
            }
            Test::Range(Bounds::Time(bounds)) => {
                let Some(value) = unquote(value) else {
                    return false;
                };
                let parsed = match value.contains('T') {
                    true => Timestamp::parse_time(&value),
                    false => Timestamp::parse_date(&value),
                };
                parsed.is_some_and(|v| {
                    bounds.iter().all(|(op, bound)| compare(*op, v.cmp(bound)))
                })
            }
        }
    }
}

/// Typed events store each attribute as JSON, so a value can be a JSON string.
fn unquote(value: &str) -> Option<std::borrow::Cow<'_, str>> {
    if value.starts_with('"') {
        return serde_json::from_str::<String>(value).ok().map(Into::into);
    }
    Some(value.into())
}

fn compare(op: Op, order: Ordering) -> bool {
    match op {
        Op::Eq => order.is_eq(),
        Op::Lt => order.is_lt(),
        Op::Le => order.is_le(),
        Op::Gt => order.is_gt(),
        Op::Ge => order.is_ge(),
        Op::Contains | Op::Exists => false,
    }
}

#[cfg(test)]
#[path = "value_test.rs"]
mod tests;
