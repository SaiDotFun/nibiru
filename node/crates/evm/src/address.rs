//! Why Go refuses a bech32 address. Callers see this text as revert data.

const CHARSET: &[u8] = b"qpzry9x8gf2tvdw0s3jn54khce6mua7l";

/// The error of `sdk.AccAddressFromBech32` for text that does not parse.
pub(crate) fn bech32_error(text: &str) -> String {
    if text.trim().is_empty() {
        return "empty address string is not allowed".into();
    }
    match decode_error(text) {
        Err(e) => format!("decoding bech32 failed: {e}"),
        Ok(prefix) => {
            format!("invalid Bech32 prefix; expected nibi, got {prefix}")
        }
    }
}

/// Follows `btcutil/bech32`. Returns the prefix if the text itself is valid.
fn decode_error(text: &str) -> Result<String, String> {
    if !(8..=1023).contains(&text.len()) {
        return Err(format!("invalid bech32 string length {}", text.len()));
    }
    let (mut lower, mut upper) = (false, false);
    for b in text.bytes() {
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
    Ok(prefix.into())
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
        assert_eq!(decode_error(&text), Ok("nibi".into()));
        assert_eq!(decode_error(&text.to_uppercase()), Ok("nibi".into()));
    }
}
