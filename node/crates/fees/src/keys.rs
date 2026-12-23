use nibiru_node_types::{KvRead, Result as KvResult};

use crate::{sdk, Result};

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

/// The account address text. An empty address is the empty string, as in Go.
pub fn bech32_address(addr: &[u8]) -> String {
    nibiru_node_tx::to_bech32(addr)
}

pub fn parse_bech32_address(text: &str) -> Result<Vec<u8>> {
    nibiru_node_tx::from_bech32(text).map_err(|e| sdk::invalid_address(e.msg))
}
