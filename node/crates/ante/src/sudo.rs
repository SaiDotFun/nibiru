use nibiru_node_fees::{Error, Result};
use nibiru_node_store::store_key;
use nibiru_node_types::KvRead;
use nibiru_std::proto::nibiru::sudo::ZeroGasActors;
use prost::Message;

/// Senders and contracts that the sudo module exempts from fees.
pub fn zero_gas_actors(store: &dyn KvRead) -> Result<ZeroGasActors> {
    let key = store_key("sudo", &[&[2u8][..], &0u64.to_be_bytes()].concat());
    match store.get(&key)? {
        None => Ok(ZeroGasActors::default()),
        Some(bytes) => ZeroGasActors::decode(bytes.as_slice()).map_err(|e| {
            Error::Node(nibiru_node_types::Error::Store(format!(
                "zero-gas actors: {e}"
            )))
        }),
    }
}
