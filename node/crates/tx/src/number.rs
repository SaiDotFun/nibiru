//! `cosmossdk.io/math` integers and decimals as they arrive on the wire.

use ruint::Uint;

use crate::types::{Int, U256};

type Wide = Uint<384, 6>;

/// Go's `big.Int.UnmarshalText`: an optional sign, then digits with an
/// optional base prefix. A `_` may follow the prefix or any digit but the last.
fn parse(b: &[u8]) -> Option<(bool, Wide)> {
    let (negative, b) = match b.split_first()? {
        (b'-', rest) => (true, rest),
        (b'+', rest) => (false, rest),
        _ => (false, b),
    };
    let (base, digits, prefixed) = match b {
        [b'0', b'x' | b'X', rest @ ..] => (16, rest, true),
        [b'0', b'b' | b'B', rest @ ..] => (2, rest, true),
        [b'0', b'o' | b'O', rest @ ..] => (8, rest, true),
        [b'0', rest @ ..] if !rest.is_empty() => (8, rest, true),
        _ => (10, b, false),
    };
    let mut value = Wide::ZERO;
    let mut after_digit = prefixed;
    let mut any = false;
    for &c in digits {
        if c == b'_' {
            if !after_digit {
                return None;
            }
            after_digit = false;
            continue;
        }
        let d = (c as char).to_digit(16).filter(|d| *d < base)?;
        value = value
            .checked_mul(Wide::from(base))?
            .checked_add(Wide::from(d))?;
        after_digit = true;
        any = true;
    }
    (any && after_digit).then_some((negative && !value.is_zero(), value))
}

/// Parses a nonempty `math.Int`, at most 256 bits.
pub(crate) fn parse_int(b: &[u8]) -> Option<Int> {
    let (negative, v) = parse(b)?;
    (v.bit_len() <= 256).then(|| Int {
        negative,
        abs: U256::from(v),
    })
}

/// Parses a nonempty `math.LegacyDec` into the text Go's JSON uses, with 18
/// decimals.
pub(crate) fn parse_dec(b: &[u8]) -> Option<String> {
    let (negative, v) = parse(b)?;
    // Go allows any magnitude below 2^256.
    let one = Wide::from(10u64.pow(18));
    if (v / one).bit_len() > 256 {
        return None;
    }
    let digits = format!("{v:0>19}");
    let (whole, fraction) = digits.split_at(digits.len() - 18);
    Some(format!(
        "{}{whole}.{fraction}",
        if negative { "-" } else { "" }
    ))
}
