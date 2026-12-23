use bech32::{Bech32, Hrp};
use nibiru_node_types::{KvRead, Result as KvResult};

use crate::{sdk, Error, Result};

/// A state key whose key part is the concatenation of `parts`.
pub(crate) fn key(store: &str, parts: &[&[u8]]) -> Vec<u8> {
    nibiru_node_store::store_key(store, &parts.concat())
}

/// Reads a range that holds one key, which `GasKv` charges as Go's `Has`.
pub(crate) fn has(store: &dyn KvRead, key: &[u8]) -> KvResult<bool> {
    let end = [key, &[0]].concat();
    Ok(store
        .range(Some(key), Some(&end), false)?
        .next()
        .transpose()?
        .is_some())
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
    let checked =
        bech32::primitives::decode::CheckedHrpstring::new::<Bech32>(text)
            .map_err(|e| invalid(format!("decoding bech32 failed: {e}")))?;
    if checked.hrp() != Hrp::parse_unchecked(HRP) {
        return Err(invalid(format!(
            "expected prefix {HRP}, got {}",
            checked.hrp()
        )));
    }
    let addr: Vec<u8> = checked.byte_iter().collect();
    if addr.is_empty() || addr.len() > 255 {
        return Err(invalid(format!(
            "address length {} is outside 1 to 255",
            addr.len()
        )));
    }
    Ok(addr)
}
