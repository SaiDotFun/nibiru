//! The records of x/sudo. The x-sudo contract keeps each in an item of its
//! own, and the module's record is gone once the contract is active.

use nibiru_node_fees::GasKv;
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, keys};
use nibiru_std::proto::nibiru::sudo::{RoleMembers, Sudoers};
use prost::Message;
use serde::de::DeserializeOwned;

use crate::modules::sudo_key;

/// The root account and the members of each role.
pub(crate) fn sudoers(store: &dyn KvRead) -> wasm::Result<Option<Sudoers>> {
    read(store, &sudoers_key(store)?)
}

/// The same for the gas of one read. Go looks for the contract without gas.
pub(crate) fn paid_sudoers(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
) -> wasm::Result<Option<Sudoers>> {
    let key = sudoers_key(&*store)?;
    read(&GasKv::new(store, gas), &key)
}

fn read(store: &dyn KvRead, key: &[u8]) -> wasm::Result<Option<Sudoers>> {
    let Some(bytes) = store.get(key)? else {
        return Ok(None);
    };
    let sudoers = if key == sudo_key(1) {
        Sudoers::decode(&bytes[..]).map_err(|e| corrupt("sudoers", e))
    } else {
        serde_json::from_slice(&bytes).map_err(|e| corrupt("sudoers", e))
    };
    sudoers.map(Some)
}

/// Go's `CheckPermissions`: the root has every role. `actor` is an address as
/// Go writes it.
pub(crate) fn has_role(sudoers: &Sudoers, actor: &str, role: &str) -> bool {
    let holds = |entry: &RoleMembers| {
        entry.role == role && entry.members.iter().any(|m| m == actor)
    };
    sudoers.root == actor || sudoers.roles.iter().any(holds)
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

fn item<T: DeserializeOwned>(
    store: &dyn KvRead,
    name: &str,
) -> wasm::Result<Option<T>> {
    let Some(contract) = store.get(&keys::x_contract("x/sudo"))? else {
        return Ok(None);
    };
    let key = [&keys::contract_store(&contract)[..], name.as_bytes()].concat();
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
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;
    use nibiru_node_wasm_host::encode_address;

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
        let got = paid_sudoers(&mut state, &mut gas).unwrap().unwrap();
        assert_eq!(got.root, "nibi1root");
        assert_eq!(gas.used(), 1000 + 3 * (1 + 32 + 7 + json.len() as u64));
    }

    #[test]
    fn the_root_and_the_members_have_a_role() {
        let sudoers = Sudoers {
            root: "root".into(),
            roles: vec![RoleMembers {
                role: "chain_params".into(),
                members: vec!["a".into()],
            }],
        };
        let has = |actor, role| has_role(&sudoers, actor, role);
        assert!(has("root", "tf_oper") && has("a", "chain_params"));
        assert!(!has("a", "tf_oper") && !has("b", "chain_params"));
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
