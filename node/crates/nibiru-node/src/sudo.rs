//! The records of x/sudo. The x-sudo contract keeps each in an item of its
//! own, and the module's record is gone once the contract is active.

use nibiru_node_types::KvRead;
use nibiru_node_wasm_host::{self as wasm, keys};
use nibiru_std::proto::nibiru::sudo::Sudoers;
use prost::Message;
use serde::de::DeserializeOwned;

use crate::modules::sudo_key;

/// The root account and the members of each role.
pub(crate) fn sudoers(store: &dyn KvRead) -> wasm::Result<Option<Sudoers>> {
    // The module's record comes first, because its read is all that Go charges
    // without the contract. shortcut: with the contract Go does not charge for
    // this miss and for the role.
    match store.get(&sudo_key(1))? {
        Some(bytes) => Sudoers::decode(&bytes[..])
            .map(Some)
            .map_err(|e| corrupt("sudoers", e)),
        None => item(store, "sudoers"),
    }
}

/// Where the sudoers are.
pub(crate) fn sudoers_key(store: &dyn KvRead) -> wasm::Result<Vec<u8>> {
    let contract = store.get(&keys::x_contract("x/sudo"))?;
    Ok(contract.map_or_else(
        || sudo_key(1),
        |c| [&keys::contract_store(&c)[..], b"sudoers"].concat(),
    ))
}

/// The contract that lists calls for the start and end of each block. Go goes
/// on without one if the record is bad.
pub(crate) fn hooks_contract(
    store: &dyn KvRead,
) -> wasm::Result<Option<Vec<u8>>> {
    let text = match store.get(&sudo_key(3))? {
        Some(bytes) => String::from_utf8(bytes).unwrap_or_default(),
        None => item(store, "wasm_block_hooks_contract")
            .unwrap_or_else(|error| {
                eprintln!("x/sudo hooks contract: {error}");
                None
            })
            .unwrap_or_default(),
    };
    Ok(wasm::decode_address(&text).ok())
}

/// The same from where Go looks once it knows whether there is a contract, so
/// that a store with a meter charges what Go charges.
pub(crate) fn sudoers_of(
    store: &dyn KvRead,
    contract: Option<&[u8]>,
) -> wasm::Result<Option<Sudoers>> {
    match contract {
        Some(contract) => item_of(store, contract, "sudoers"),
        None => store
            .get(&sudo_key(1))?
            .map(|bytes| Sudoers::decode(&bytes[..]))
            .transpose()
            .map_err(|e| corrupt("sudoers", e)),
    }
}

fn item<T: DeserializeOwned>(
    store: &dyn KvRead,
    name: &str,
) -> wasm::Result<Option<T>> {
    let Some(contract) = store.get(&keys::x_contract("x/sudo"))? else {
        return Ok(None);
    };
    item_of(store, &contract, name)
}

fn item_of<T: DeserializeOwned>(
    store: &dyn KvRead,
    contract: &[u8],
    name: &str,
) -> wasm::Result<Option<T>> {
    let key = [&keys::contract_store(contract)[..], name.as_bytes()].concat();
    store
        .get(&key)?
        .map(|bytes| serde_json::from_slice(&bytes))
        .transpose()
        .map_err(|e| corrupt(name, e))
}

fn corrupt(name: &str, error: impl std::fmt::Display) -> wasm::Error {
    wasm::Error::Store(format!("corrupt x/sudo {name}: {error}"))
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::{GasKv, TxGas};
    use nibiru_node_types::{GasMeter, KvWrite, MemStore};
    use nibiru_node_wasm_host::encode_address;
    use nibiru_std::proto::nibiru::sudo::RoleMembers;

    use super::*;

    const CONTRACT: [u8; 32] = [7; 32];

    fn with_contract(name: &str, json: &str) -> MemStore {
        let mut state = MemStore::default();
        state.set(&keys::x_contract("x/sudo"), &CONTRACT).unwrap();
        let key = [&keys::contract_store(&CONTRACT)[..], name.as_bytes()];
        state.set(&key.concat(), json.as_bytes()).unwrap();
        state
    }

    #[test]
    fn sudoers_come_from_the_module_or_its_contract() {
        assert_eq!(sudoers(&MemStore::default()).unwrap(), None);
        let want = Sudoers {
            root: "nibi1root".into(),
            roles: vec![RoleMembers {
                role: "wasm_deployer".into(),
                members: vec!["nibi1a".into()],
            }],
        };
        let mut native = MemStore::default();
        native.set(&sudo_key(1), &want.encode_to_vec()).unwrap();
        assert_eq!(sudoers(&native).unwrap().unwrap(), want);
        let contract = with_contract(
            "sudoers",
            r#"{"root":"nibi1root","roles":[{"role":"wasm_deployer","members":["nibi1a"]}]}"#,
        );
        assert_eq!(sudoers(&contract).unwrap().unwrap(), want);
    }

    /// Go looks for the contract without gas, then reads one record.
    #[test]
    fn a_meter_sees_one_read_of_the_sudoers() {
        let json = r#"{"root":"nibi1root","roles":[]}"#;
        let mut state = with_contract("sudoers", json);
        let mut gas = TxGas::finite(100_000);
        let kv = GasKv::new(&mut state, &mut gas);
        let got = sudoers_of(&kv, Some(&CONTRACT)).unwrap().unwrap();
        assert_eq!(got.root, "nibi1root");
        assert_eq!(gas.used(), 1000 + 3 * (1 + 32 + 7 + json.len() as u64));
    }

    #[test]
    fn the_hooks_contract_comes_from_the_module_or_its_contract() {
        let text = encode_address(&[9; 32]);
        let mut native = MemStore::default();
        assert_eq!(hooks_contract(&native).unwrap(), None);
        native.set(&sudo_key(3), b"").unwrap();
        assert_eq!(hooks_contract(&native).unwrap(), None);
        native.set(&sudo_key(3), text.as_bytes()).unwrap();
        assert_eq!(hooks_contract(&native).unwrap().unwrap(), [9; 32]);
        let name = "wasm_block_hooks_contract";
        let contract = with_contract(name, &format!("{text:?}"));
        assert_eq!(hooks_contract(&contract).unwrap().unwrap(), [9; 32]);
        for bad in ["\"\"", "\"nibi1x\"", "7"] {
            let contract = with_contract(name, bad);
            assert_eq!(hooks_contract(&contract).unwrap(), None);
        }
    }
}
