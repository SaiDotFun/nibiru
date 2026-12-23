//! The contracts that every chain has from genesis on: x-upgrade, then
//! x-consensus. Go creates them after all sections of the genesis file, so on
//! a fresh chain they have the codes 1 and 2.

use std::io::Read;

use nibiru_node_fees::{module_address, TxGas};
use nibiru_node_types::{AnyMsg, BlockCtx, KvWrite};
use nibiru_node_wasm_host::proto::{
    AccessConfig, AccessType, CodeInfo, MsgInstantiateContract2,
};
use nibiru_node_wasm_host::{encode_address, keys, Ctx, State, WasmHost};
use nibiru_std::proto::nibiru::sudo::RoleMembers;
use prost::Message;
use serde_json::json;

use crate::block::consensus_params;
use crate::consensus::find_contract;
use crate::genesis::invalid;
use crate::genesis_wasm::next;
use crate::modules::{sudo_key, upgrade_contract_key};
use crate::sudo::sudoers;
use crate::Result;

const UPGRADE: &[u8] = include_bytes!("../../../../x/upgrade/x_upgrade.wasm.gz");
const CONSENSUS: &[u8] =
    include_bytes!("../../../../x/consensus/x_consensus.wasm.gz");

/// The versions of the Go modules, which x-upgrade keeps for migrations.
const MODULE_VERSIONS: [(&str, u64); 28] = [
    ("08-wasm", 1),
    ("auth", 4),
    ("authz", 2),
    ("bank", 4),
    ("capability", 1),
    ("consensus", 1),
    ("crisis", 2),
    ("devgas", 1),
    ("distribution", 3),
    ("epochs", 1),
    ("evidence", 1),
    ("evm", 1),
    ("feegrant", 2),
    ("genmsg", 0),
    ("genutil", 1),
    ("gov", 4),
    ("ibc", 4),
    ("inflation", 3),
    ("interchainaccounts", 2),
    ("oracle", 1),
    ("params", 1),
    ("slashing", 3),
    ("staking", 4),
    ("sudo", 2),
    ("tokenfactory", 1),
    ("transfer", 3),
    ("upgrade", 3),
    ("wasm", 4),
];

/// Creates the contracts that the genesis file does not hold. Without
/// consensus parameters, which only tests leave out, Go creates none.
pub(crate) fn create(
    store: &mut dyn KvWrite,
    host: &WasmHost,
    block: &BlockCtx,
) -> Result<()> {
    let Some(params) = consensus_params(&*store)? else {
        return Ok(());
    };
    let upgrade = match find_contract(&*store, "xupgrade")? {
        Some(address) => address,
        None => {
            let versions = MODULE_VERSIONS.map(|(name, version)| {
                format!(r#"{{"name":"{name}","version":"{version}"}}"#)
            });
            // The contract's history keeps these bytes, so they are Go's.
            let msg = format!(
                r#"{{"gov_authority":"{}","state":{{"plan":null,"completed":[],"module_versions":[{}],"protocol_version":null}}}}"#,
                encode_address(&module_address("gov")),
                versions.join(",")
            );
            instantiate(store, host, block, "x-upgrade", UPGRADE, msg)?
        }
    };
    allow_deployment(store, &upgrade)?;
    store.set(&upgrade_contract_key(), &upgrade)?;

    let consensus = match find_contract(&*store, "xconsensus")? {
        Some(address) => address,
        None => {
            let (block_limits, evidence, validator) =
                match (params.block, params.evidence, params.validator) {
                    (None, None, None) => return Ok(()),
                    (Some(b), Some(e), Some(v)) => (b, e, v),
                    _ => {
                        return Err(invalid(
                            "consensus_params",
                            "block, evidence and validator are all needed",
                        ))
                    }
                };
            let age = evidence.max_age_duration.unwrap_or_default();
            let age =
                i128::from(age.seconds) * 1_000_000_000 + i128::from(age.nanos);
            let msg = format!(
                r#"{{"params":{{"block":{{"max_bytes":"{}","max_gas":"{}"}},"evidence":{{"max_age_num_blocks":"{}","max_age_duration_ns":"{age}","max_bytes":"{}"}},"validator":{{"pub_key_types":{}}},"min_block_commit_duration_ms":null}}}}"#,
                block_limits.max_bytes,
                block_limits.max_gas,
                evidence.max_age_num_blocks,
                evidence.max_bytes,
                json!(validator.pub_key_types)
            );
            instantiate(store, host, block, "x-consensus", CONSENSUS, msg)?
        }
    };
    allow_deployment(store, &consensus)
}

/// Stores the code and creates its contract, which is its own admin. `name`
/// is the label and the salt.
fn instantiate(
    store: &mut dyn KvWrite,
    host: &WasmHost,
    block: &BlockCtx,
    name: &str,
    archive: &[u8],
    msg: String,
) -> Result<Vec<u8>> {
    let failed = |e: &dyn std::fmt::Display| invalid(name, e);
    let mut code = vec![];
    flate2::read::GzDecoder::new(archive)
        .read_to_end(&mut code)
        .map_err(|e| failed(&e))?;
    let creator = module_address(&name.replace('-', ""));
    let id = next(store, &keys::last_code_id())?;
    let nobody = AccessConfig {
        permission: AccessType::Nobody as i32,
        addresses: vec![],
    };
    let info = CodeInfo {
        code_hash: host.restore_code(&code)?,
        creator: encode_address(&creator),
        instantiate_config: nobody,
    };
    // Go's governance rules let the creator pass. Here it is on the list until
    // the contract exists.
    let mut open = info.clone();
    open.instantiate_config = AccessConfig {
        permission: AccessType::AnyOfAddresses as i32,
        addresses: vec![info.creator.clone()],
    };
    store.set(&keys::code(id), &open.encode_to_vec())?;
    store.set(&keys::last_code_id(), &(id + 1).to_be_bytes())?;
    let address = keys::predictable_address(
        &info.code_hash,
        &creator,
        name.as_bytes(),
        &[],
    );
    let msg = MsgInstantiateContract2 {
        sender: info.creator.clone().into(),
        admin: encode_address(&address).into(),
        code_id: id,
        label: name.into(),
        msg: msg.into_bytes(),
        funds: vec![],
        salt: name.as_bytes().to_vec(),
        fix_msg: false,
    };
    let msg = AnyMsg {
        type_url: "/cosmwasm.wasm.v1.MsgInstantiateContract2".into(),
        value: msg.encode_to_vec(),
    };
    let mut branch = nibiru_node_store::Overlay::new(&*store);
    let state = &mut State {
        store: &mut branch,
        gas: &mut TxGas::finite(u64::MAX),
        events: &mut vec![],
    };
    host.run_message_as(&Ctx::new(block), state, &creator, &msg)
        .map_err(|e| failed(&e))?;
    nibiru_node_store::apply(branch.into_batch(), store)?;
    store.set(&keys::code(id), &info.encode_to_vec())?;
    Ok(address)
}

/// Adds the contract to the role that may store code, because it migrates
/// itself.
fn allow_deployment(store: &mut dyn KvWrite, contract: &[u8]) -> Result<()> {
    const ROLE: &str = "wasm_deployer";
    let contract = encode_address(contract);
    let mut state = sudoers(&*store)?
        .ok_or_else(|| invalid("sudo", "no sudoers in the genesis file"))?;
    let has_role =
        |r: &RoleMembers| r.role == ROLE && r.members.contains(&contract);
    if state.root == contract || state.roles.iter().any(has_role) {
        return Ok(());
    }
    if store.get(&sudo_key(1))?.is_none() {
        // shortcut: x-sudo's contract would have to add the member itself.
        return Err(invalid("sudo", format!("{contract} is no {ROLE}")));
    }
    match state.roles.iter_mut().find(|r| r.role == ROLE) {
        Some(role) => {
            role.members.push(contract);
            role.members.sort();
        }
        None => {
            state.roles.push(RoleMembers {
                role: ROLE.into(),
                members: vec![contract],
            });
            state.roles.sort_by(|a, b| a.role.cmp(&b.role));
        }
    }
    Ok(store.set(&sudo_key(1), &state.encode_to_vec())?)
}

#[cfg(test)]
mod tests {
    use nibiru_node_store::store_key;
    use nibiru_node_types::{KvRead, MemStore};
    use nibiru_std::proto::nibiru::sudo::Sudoers;

    use super::*;
    use crate::block::set_consensus_params;
    use crate::go_block_test::recorded_state;
    use crate::steps::tests::modules;

    /// Go made these records at the genesis of the recorded chain.
    #[test]
    fn a_fresh_chain_gets_the_contracts_of_the_go_node() {
        let go = recorded_state();
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        let mut state = MemStore::default();
        let mut sudoers = Sudoers::decode(&go[&sudo_key(1)][..]).unwrap();
        sudoers.roles.clear();
        state.set(&sudo_key(1), &sudoers.encode_to_vec()).unwrap();
        let block = BlockCtx {
            time_unix_nanos: 1,
            ..Default::default()
        };
        create(&mut state, &modules.wasm, &block).unwrap();
        assert_eq!(state.range(None, None, false).unwrap().count(), 1);

        let go_state = {
            let mut all = MemStore::default();
            go.iter().for_each(|(k, v)| all.set(k, v).unwrap());
            all
        };
        let params = consensus_params(&go_state).unwrap().unwrap();
        set_consensus_params(&mut state, &params).unwrap();
        create(&mut state, &modules.wasm, &block).unwrap();
        // The recorded chain created another code and contract afterwards.
        let codes = state.get(&keys::last_code_id()).unwrap().unwrap();
        assert_eq!(codes, 3u64.to_be_bytes());
        let accounts = store_key("acc", b"");
        let records: Vec<_> = state
            .range(None, None, false)
            .unwrap()
            .map(|row| row.unwrap())
            .collect();
        let mut compared = 0;
        for (key, value) in &records {
            // Account numbers depend on the accounts of the genesis file.
            if *key != keys::last_code_id() && !key.starts_with(&accounts) {
                assert_eq!(go.get(key), Some(value), "{}", hex::encode(key));
                compared += 1;
            }
        }
        // Two contracts of 5 records each and their states, and the rest.
        assert!(compared > 40, "{compared}");

        // Both exist now, so nothing changes.
        create(&mut state, &modules.wasm, &block).unwrap();
        let again = state.range(None, None, false).unwrap();
        assert_eq!(again.map(|row| row.unwrap()).collect::<Vec<_>>(), records);
    }
}
