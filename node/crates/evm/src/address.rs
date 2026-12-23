//! Addresses in text, and why Go refuses them. Callers see the reason as revert
//! data.

use crate::text;
use nibiru_node_fees::parse_bech32_address;
use revm::primitives::{hex, Address};

const CHARSET: &[u8] = b"qpzry9x8gf2tvdw0s3jn54khce6mua7l";

/// `common.IsHexAddress`: the prefix is optional, and any case is fine.
pub(crate) fn parse_hex(text: &str) -> Option<Address> {
    let digits = text
        .strip_prefix("0x")
        .or_else(|| text.strip_prefix("0X"))
        .unwrap_or(text);
    // Checked first, because the decoder skips another prefix.
    if digits.len() != 40 || !digits.bytes().all(|b| b.is_ascii_hexdigit()) {
        return None;
    }
    Some(Address::from_slice(&hex::decode(digits).ok()?))
}

/// `sdk.AccAddressFromBech32`, with its error text.
pub(crate) fn parse_bech32(text: &str) -> Result<Vec<u8>, String> {
    parse_bech32_address(text).map_err(|_| bech32_error(text))
}

/// The error of `sdk.AccAddressFromBech32` for text that does not parse.
fn bech32_error(text: &str) -> String {
    if text.trim().is_empty() {
        return "empty address string is not allowed".into();
    }
    match decode_error(text) {
        Err(e) => format!("decoding bech32 failed: {e}"),
        Ok((prefix, _)) if prefix != "nibi" => {
            format!("invalid Bech32 prefix; expected nibi, got {prefix}")
        }
        Ok((_, 0)) => "addresses cannot be empty: unknown address".into(),
        Ok((_, n)) => {
            format!("address max length is 255, got {n}: unknown address")
        }
    }
}

/// Follows `btcutil/bech32`. Returns the prefix and the payload's length
/// if the text itself is valid.
fn decode_error(text: &str) -> Result<(String, usize), String> {
    let raw = text::to_bytes(text);
    if !(8..=1023).contains(&raw.len()) {
        return Err(format!("invalid bech32 string length {}", raw.len()));
    }
    let (mut lower, mut upper) = (false, false);
    for b in raw {
        if !(33..=126).contains(&b) {
            return Err(format!(
                "invalid character in string: '{}'",
                char::from(b)
            ));
        }
        lower |= b.is_ascii_lowercase();
        upper |= b.is_ascii_uppercase();
        if lower && upper {
            return Err("string not all lowercase or all uppercase".into());
        }
    }
    let text = text.to_ascii_lowercase();
    let split = text.rfind('1');
    let Some(split) = split.filter(|&i| i >= 1 && i + 7 <= text.len()) else {
        let index = split.map_or(-1, |i| i as i64);
        return Err(format!("invalid separator index {index}"));
    };
    let (prefix, data) = (&text[..split], &text.as_bytes()[split + 1..]);
    let value = |b: &u8| {
        CHARSET
            .iter()
            .position(|c| c == b)
            .map(|i| i as u32)
            .ok_or_else(|| format!("invalid character not part of charset: {b}"))
    };
    let values = data.iter().map(value).collect::<Result<Vec<u32>, _>>()?;
    let (payload, _) = values.split_at(values.len() - 6);
    let expected = checksum(prefix, payload);
    let actual = &text[text.len() - 6..];
    if expected != actual {
        return Err(format!(
            "invalid checksum (expected {expected} got {actual})"
        ));
    }
    // Five-bit groups must fill bytes, with at most four zero bits left over.
    let spare = payload.len() * 5 % 8;
    let last = payload.last().copied().unwrap_or(0);
    if spare > 4 || last & ((1 << spare) - 1) != 0 {
        return Err("invalid incomplete group".into());
    }
    Ok((prefix.into(), payload.len() * 5 / 8))
}

fn checksum(prefix: &str, payload: &[u32]) -> String {
    let high = prefix.bytes().map(|b| u32::from(b >> 5));
    let low = prefix.bytes().map(|b| u32::from(b & 31));
    let all = high
        .chain([0])
        .chain(low)
        .chain(payload.iter().copied())
        .chain([0; 6]);
    let sum = all.fold(1u32, |sum, value| {
        let top = sum >> 25;
        let sum = (sum & 0x1ff_ffff) << 5 ^ value;
        [
            0x3b6a_57b2,
            0x2650_8e6d,
            0x1ea1_19fa,
            0x3d42_33dd,
            0x2a14_62b3,
        ]
        .iter()
        .enumerate()
        .filter(|(i, _)| top >> i & 1 == 1)
        .fold(sum, |sum, (_, g)| sum ^ g)
    }) ^ 1;
    (0..6)
        .map(|i| char::from(CHARSET[(sum >> (5 * (5 - i)) & 31) as usize]))
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn valid_text_passes_every_check() {
        let text = nibiru_node_fees::bech32_address(&[7; 20]);
        assert_eq!(decode_error(&text), Ok(("nibi".into(), 20)));
        assert_eq!(decode_error(&text.to_uppercase()), Ok(("nibi".into(), 20)));
    }

    #[test]
    fn hex_takes_one_prefix_and_forty_digits() {
        let digits = "ab".repeat(20);
        let address = Some(Address::repeat_byte(0xab));
        for good in
            [digits.clone(), format!("0x{digits}"), format!("0X{digits}")]
        {
            assert_eq!(parse_hex(&good), address);
        }
        let (short, odd) = (&digits[2..], &digits[1..]);
        for bad in [
            format!("0x0x{short}"),
            format!("0x{odd}"),
            format!("{odd}g"),
        ] {
            assert_eq!(parse_hex(&bad), None, "{bad}");
        }
    }
}
