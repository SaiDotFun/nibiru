//! Reading the JSON that the Go programs in `testdata` write.

use std::collections::BTreeMap;

use nibiru_node_store::store_key;
use nibiru_node_types::{Event, MemStore};
use serde::Deserialize;

/// `store/hex key` to hex value, or null for a deleted record.
pub type Changes = BTreeMap<String, Option<String>>;

#[derive(Deserialize)]
pub struct JsonEvent {
    kind: String,
    attributes: Vec<(String, String)>,
}

pub fn events(json: &[JsonEvent]) -> Vec<Event> {
    json.iter()
        .map(|e| Event {
            kind: e.kind.clone(),
            attributes: e.attributes.clone(),
        })
        .collect()
}

pub fn apply(state: &mut MemStore, changes: &Changes) {
    for (text, value) in changes {
        let (store, key) = text.split_once('/').unwrap();
        let key = store_key(store, &hex::decode(key).unwrap());
        match value {
            Some(value) => state.0.insert(key, hex::decode(value).unwrap()),
            None => state.0.remove(&key),
        };
    }
}
