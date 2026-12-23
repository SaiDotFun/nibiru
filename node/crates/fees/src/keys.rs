use bech32::{Bech32, Hrp};
use nibiru_node_types::{KvRead, Result as KvResult};

use crate::{sdk, Error, Result};

/// `escaped(store) | key`: `flat.LiveKey` without its namespace byte.
pub fn store_key(store: &str, key: &[&[u8]]) -> Vec<u8> {
    let mut out = Vec::with_capacity(store.len() + 2 + key.iter().map(|k| k.len()).sum::<usize>());
    for &b in store.as_bytes() {
        out.push(b);
        if b == 0 {
            out.push(0xFF);
        }
    }
    out.extend([0x00, 0x01]);
    key.iter().for_each(|part| out.extend_from_slice(part));
    out
}

pub(crate) fn has(store: &dyn KvRead, key: &[u8]) -> KvResult<bool> {
    Ok(store.get(key)?.is_some())
}

const HRP: &str = "nibi";

/// The account address text. An empty address is the empty string, as in Go.
pub fn bech32_address(addr: &[u8]) -> String {
    if addr.is_empty() {
        return String::new();
    }
    // Encoding fails only above bech32's length limit, and addresses are
    // checked against the shorter 255-byte limit where they enter.
    bech32::encode::<Bech32>(Hrp::parse_unchecked(HRP), addr).unwrap_or_default()
}

pub fn parse_bech32_address(text: &str) -> Result<Vec<u8>> {
    let invalid = |why: String| -> Error { sdk::invalid_address(why) };
    let checked = bech32::primitives::decode::CheckedHrpstring::new::<Bech32>(text)
        .map_err(|e| invalid(format!("decoding bech32 failed: {e}")))?;
    if checked.hrp() != Hrp::parse_unchecked(HRP) {
        return Err(invalid(format!("expected prefix {HRP}, got {}", checked.hrp())));
    }
    let addr: Vec<u8> = checked.byte_iter().collect();
    if addr.is_empty() || addr.len() > 255 {
        return Err(invalid(format!("address length {} is outside 1 to 255", addr.len())));
    }
    Ok(addr)
}
