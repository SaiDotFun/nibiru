//! Stand-in record encoding until `search/crates/codec` is merged.

use nibiru_search_types::Result;
use serde::{de::DeserializeOwned, Serialize};

use crate::engine::storage;

pub fn encode(record: &impl Serialize) -> Result<Vec<u8>> {
    serde_json::to_vec(record).map_err(storage)
}

pub fn decode<T: DeserializeOwned>(bytes: &[u8]) -> Result<T> {
    serde_json::from_slice(bytes).map_err(storage)
}
