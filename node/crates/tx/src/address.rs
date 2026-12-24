//! Bech32 account addresses and Go's lenient hex parsing for EVM addresses.

use crate::error::{internal, Result};
use crate::types::EthAddress;

pub(crate) const ACCOUNT: &str = "nibi";
pub(crate) const VALIDATOR: &str = "nibivaloper";

const CHARSET: &[u8; 32] = b"qpzry9x8gf2tvdw0s3jn54khce6mua7l";

fn polymod(values: impl Iterator<Item = u8>) -> u32 {
    const GENERATOR: [u32; 5] =
        [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3];
    values.fold(1, |chk, v| {
        let top = chk >> 25;
        let chk = (chk & 0x1ffffff) << 5 ^ u32::from(v);
        (0..5)
            .filter(|i| top >> i & 1 == 1)
            .fold(chk, |c, i| c ^ GENERATOR[i])
    })
}

fn expand(prefix: &str) -> impl Iterator<Item = u8> + '_ {
    prefix
        .bytes()
        .map(|c| c >> 5)
        .chain([0])
        .chain(prefix.bytes().map(|c| c & 31))
}

fn regroup(data: &[u8], from: u32, to: u32, pad: bool) -> Option<Vec<u8>> {
    let (mut acc, mut bits, mut out) = (0u32, 0, vec![]);
    for v in data {
        acc = (acc << from | u32::from(*v)) & 0xfff;
        bits += from;
        while bits >= to {
            bits -= to;
            out.push((acc >> bits & ((1 << to) - 1)) as u8);
        }
    }
    let left = acc << (to - bits) & ((1 << to) - 1);
    if pad {
        if bits > 0 {
            out.push(left as u8);
        }
    } else if bits >= from || left != 0 {
        return None;
    }
    Some(out)
}

/// Encodes as Go's `AccAddress.String`, where an empty address is "".
pub fn to_bech32(address: &[u8]) -> String {
    if address.is_empty() {
        return String::new();
    }
    let data = regroup(address, 8, 5, true).expect("padded");
    let check =
        polymod(expand(ACCOUNT).chain(data.iter().copied()).chain([0; 6])) ^ 1;
    let sum = (0..6).map(|i| (check >> (5 * (5 - i)) & 31) as u8);
    let text = data
        .iter()
        .copied()
        .chain(sum)
        .map(|v| CHARSET[v as usize] as char);
    format!("{ACCOUNT}1") + &text.collect::<String>()
}

/// Reads an account address by the rules of Go's `AccAddressFromBech32`: the
/// account prefix, a valid checksum, 1 to 255 bytes, and no leftover bits other
/// than at most four zeros.
pub fn from_bech32(text: &str) -> Result<Vec<u8>> {
    parse_bech32(text, ACCOUNT)
}

/// [`from_bech32`] for another prefix, such as `nibivaloper`.
pub fn parse_bech32(text: &str, prefix: &str) -> Result<Vec<u8>> {
    decode(text, prefix)
        .ok_or_else(|| internal(format!("invalid {prefix} address {text:?}")))
}

fn decode(text: &str, prefix: &str) -> Option<Vec<u8>> {
    let mixed = text.bytes().any(|c| c.is_ascii_lowercase())
        && text.bytes().any(|c| c.is_ascii_uppercase());
    if text.len() > 1023 || mixed {
        return None;
    }
    let text = text.to_ascii_lowercase();
    let (found, data) = text.rsplit_once('1')?;
    if found != prefix || data.len() < 6 {
        return None;
    }
    let values: Option<Vec<u8>> = data
        .bytes()
        .map(|c| CHARSET.iter().position(|x| *x == c).map(|i| i as u8))
        .collect();
    let values = values?;
    if polymod(expand(prefix).chain(values.iter().copied())) != 1 {
        return None;
    }
    let address = regroup(&values[..values.len() - 6], 5, 8, false)?;
    (1..=255).contains(&address.len()).then_some(address)
}

/// go-ethereum's `common.FromHex`: drops one `0x`, pads an odd length, and
/// stops at the first invalid pair.
pub(crate) fn from_hex(s: &[u8]) -> Vec<u8> {
    let s = strip_0x(s);
    let mut digits =
        s.iter().map(|c| (*c as char).to_digit(16).map(|d| d as u8));
    let mut out = vec![];
    if s.len() % 2 == 1 {
        match digits.next().flatten() {
            Some(d) => out.push(d),
            None => return out,
        }
    }
    while let (Some(Some(high)), Some(Some(low))) =
        (digits.next(), digits.next())
    {
        out.push(high << 4 | low);
    }
    out
}

fn strip_0x(s: &[u8]) -> &[u8] {
    match s {
        [b'0', b'x' | b'X', rest @ ..] => rest,
        _ => s,
    }
}

/// Keeps the last N bytes, or pads on the left.
pub(crate) fn fit<const N: usize>(b: &[u8]) -> [u8; N] {
    let b = &b[b.len().saturating_sub(N)..];
    let mut out = [0; N];
    out[N - b.len()..].copy_from_slice(b);
    out
}

/// go-ethereum's `common.IsHexAddress`.
pub(crate) fn is_hex_address(s: &[u8]) -> bool {
    let s = strip_0x(s);
    s.len() == 40 && s.iter().all(u8::is_ascii_hexdigit)
}

/// Go's `EIP55Addr.Unmarshal`: 20 raw bytes, or hex text.
pub(crate) fn eip55_bytes(b: &[u8]) -> Option<EthAddress> {
    if let Ok(raw) = b.try_into() {
        return Some(raw);
    }
    let text = std::str::from_utf8(b).map_or(b, |s| s.trim().as_bytes());
    let bare = text.strip_prefix(b"0x").unwrap_or(text);
    let bare = bare.strip_prefix(b"0X").unwrap_or(bare);
    let hex = bare.len() == 40 && bare.iter().all(u8::is_ascii_hexdigit);
    hex.then(|| fit(&from_hex(text)))
}

/// Mixed-case hex with the EIP-55 checksum.
pub(crate) fn checksummed(address: &EthAddress) -> String {
    let lower: String = address.iter().map(|b| format!("{b:02x}")).collect();
    let hash = crate::eth::keccak(lower.as_bytes());
    let cased = lower.chars().enumerate().map(|(i, c)| {
        let nibble = hash[i / 2] >> (4 * (1 - i % 2)) & 15;
        if nibble >= 8 {
            c.to_ascii_uppercase()
        } else {
            c
        }
    });
    format!("0x{}", cased.collect::<String>())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bech32_round_trips_and_rejects_changes() {
        for len in [1, 20, 32, 255] {
            let address: Vec<u8> = (0..len).map(|i| i as u8).collect();
            let text = to_bech32(&address);
            assert_eq!(parse_bech32(&text, ACCOUNT).unwrap(), address);
            assert_eq!(
                parse_bech32(&text.to_uppercase(), ACCOUNT).unwrap(),
                address
            );
            assert!(parse_bech32(&text, VALIDATOR).is_err());
            assert!(
                parse_bech32(&text.replace("nibi1", "nibi1q"), ACCOUNT).is_err()
            );
            assert!(
                parse_bech32(&text.replace("nibi", "Nibi"), ACCOUNT).is_err()
            );
        }
        assert_eq!(to_bech32(&[]), "");
    }

    #[test]
    fn bech32_rejects_leftover_bits() {
        // Valid checksums over one spare symbol, and over nonzero padding.
        let spare = "nibi1ppppppppppppppppppppppppppppppppqf0g35l";
        let nonzero =
            "nibi1ppppppppppppppppppppppppppppppppppppppppppppppppppp3q4n70s";
        let good = "nibi1ppppppppppppppppppppppppppppppppj0tp2n";
        assert_eq!(from_bech32(good).unwrap().len(), 20);
        assert!(from_bech32(spare).is_err());
        assert!(from_bech32(nonzero).is_err());
        // An empty address has a valid checksum, too.
        assert!(from_bech32("nibi1").is_err());
        assert!(from_bech32(&to_bech32(&[1; 256])).is_err());
    }

    #[test]
    fn eip55_checksum() {
        let text = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed";
        let address = eip55_bytes(text.as_bytes()).unwrap();
        assert_eq!(checksummed(&address), text);
    }
}
