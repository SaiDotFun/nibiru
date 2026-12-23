use nibiru_node_fees::{Error, Result};
use nibiru_node_store::store_key;
use nibiru_node_types::KvRead;
use nibiru_std::proto::nibiru::sudo::ZeroGasActors;
use prost::Message;

/// The contract that took over the sudo module's records, if there is one. Go
/// charges no gas for this lookup, so pass a store without a meter.
pub fn sudo_contract(store: &dyn KvRead) -> Result<Option<Vec<u8>>> {
    Ok(store.get(&store_key("wasm", b"\x11x/sudo"))?)
}

/// Senders and contracts that the sudo module exempts from fees, from the
/// module's own record or from that of its contract.
pub fn zero_gas_actors(
    store: &dyn KvRead,
    contract: Option<&[u8]>,
) -> Result<ZeroGasActors> {
    if let Some(contract) = contract {
        let key = [&[3u8][..], contract, b"zero_gas_actors"].concat();
        // With a missing or malformed record Go goes on, and nobody is exempt.
        return Ok(store
            .get(&store_key("wasm", &key))?
            .and_then(|json| parse_actors(&json).ok())
            .unwrap_or_default());
    }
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

/// Reads the contract's record as Go does: any capitals in a key, null for an
/// empty list, and fields it does not know.
/// shortcut: of one key in two spellings Go takes the last, this the one in
/// lower case; the contract writes each key once.
fn parse_actors(json: &[u8]) -> serde_json::Result<ZeroGasActors> {
    let mut actors = ZeroGasActors::default();
    let record: serde_json::Map<String, serde_json::Value> =
        serde_json::from_slice(json)?;
    for (key, value) in record {
        let list = match key.to_ascii_lowercase().as_str() {
            "senders" => &mut actors.senders,
            "contracts" => &mut actors.contracts,
            "always_zero_gas_contracts" => &mut actors.always_zero_gas_contracts,
            _ => continue,
        };
        *list = serde_json::from_value::<Option<_>>(value)?.unwrap_or_default();
    }
    Ok(actors)
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::{GasKv, TxGas};
    use nibiru_node_types::{GasMeter, MemStore};

    use super::*;

    const CONTRACT: [u8; 32] = [7; 32];

    /// The senders that are exempt, and the gas it takes to read them.
    fn senders(state: &MemStore) -> (Vec<String>, u64) {
        let contract = sudo_contract(state).unwrap();
        let (mut state, mut gas) = (state.clone(), TxGas::finite(100_000));
        let kv = GasKv::new(&mut state, &mut gas);
        let actors = zero_gas_actors(&kv, contract.as_deref()).unwrap();
        (actors.senders, gas.used())
    }

    fn module_record(state: &mut MemStore) {
        let actors = ZeroGasActors {
            senders: vec!["module".into()],
            ..Default::default()
        };
        let key = [&[2u8][..], &[0; 8]].concat();
        state
            .0
            .insert(store_key("sudo", &key), actors.encode_to_vec());
    }

    #[test]
    fn reads_the_module() {
        let mut state = MemStore::default();
        assert_eq!(senders(&state), (vec![], 1000 + 3 * 9));
        module_record(&mut state);
        assert_eq!(senders(&state).0, ["module"]);
    }

    #[test]
    fn reads_the_contract_once_it_is_registered() {
        let mut state = MemStore::default();
        module_record(&mut state);
        let role = store_key("wasm", b"\x11x/sudo");
        state.0.insert(role, CONTRACT.to_vec());
        let key = [&[3u8][..], &CONTRACT[..], b"zero_gas_actors"].concat();
        assert_eq!(senders(&state), (vec![], 1000 + 3 * 48));

        let json = br#"{"senders":["contract"],"contracts":[],"always_zero_gas_contracts":[]}"#;
        state.0.insert(store_key("wasm", &key), json.to_vec());
        let gas = 1000 + 3 * (48 + json.len() as u64);
        assert_eq!(senders(&state), (vec!["contract".into()], gas));

        state.0.insert(store_key("wasm", &key), b"{".to_vec());
        assert_eq!(senders(&state).0, Vec::<String>::new());
    }
}
