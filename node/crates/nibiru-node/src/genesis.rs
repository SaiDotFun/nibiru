//! Writes the genesis file's `app_state` into an empty state.

use std::collections::BTreeMap;

use nibiru_node_fees::{init_auth, init_bank};
use nibiru_node_types::KvWrite;
use nibiru_node_wasm_host::WasmHost;
use nibiru_std::proto::cosmos::staking::v1beta1::Params as StakingParams;
use nibiru_std::proto::nibiru::sudo::{RoleMembers, Sudoers, ZeroGasActors};
use prost::Message;
use serde::de::IgnoredAny;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::block::set_staking_params;
use crate::modules::sudo_key;
use crate::{genesis_evm, genesis_wasm};
use crate::{Error, Result};

pub(crate) fn invalid(what: &str, why: impl std::fmt::Display) -> Error {
    Error::Node(format!("{what}: {why}"))
}

fn parse<'a, T: Deserialize<'a>>(
    section: &str,
    json: &'a RawValue,
) -> Result<T> {
    serde_json::from_str(json.get()).map_err(|e| invalid(section, e))
}

/// `app_state` has one JSON object per module.
pub(crate) fn init(
    store: &mut dyn KvWrite,
    wasm: &WasmHost,
    app_state: &str,
) -> Result<()> {
    let sections: BTreeMap<String, &RawValue> =
        serde_json::from_str(app_state).map_err(|e| invalid("app_state", e))?;
    for (name, json) in &sections {
        match name.as_str() {
            "auth" => {
                let json = genesis_evm::with_factory_account(json)?;
                init_auth(store, &json)?
            }
            "bank" => init_bank(store, json.get())?,
            "staking" => init_staking(store, parse(name, json)?)?,
            "genutil" => refuse_gen_txs(parse(name, json)?)?,
            "evm" => genesis_evm::init(store, parse(name, json)?)?,
            "sudo" => init_sudo(store, parse(name, json)?)?,
            "wasm" => genesis_wasm::init(store, wasm, parse(name, json)?)?,
            // Here a contract does the work of the module, and its state is in
            // the `wasm` section, or no part of this node does it.
            _ => eprintln!(
                "genesis: ignoring section {name}, which has no module yet"
            ),
        }
    }
    Ok(())
}

#[derive(Deserialize)]
struct GenutilGenesis {
    #[serde(default)]
    gen_txs: Vec<IgnoredAny>,
}

/// Genesis transactions create the first validators, which here takes the
/// x-staking contract. A chain gets that by an upgrade, and the genesis file
/// that it exports then has no such transactions.
fn refuse_gen_txs(genesis: GenutilGenesis) -> Result<()> {
    if genesis.gen_txs.is_empty() {
        return Ok(());
    }
    Err(invalid(
        "genutil",
        "gen_txs need the x-staking contract, which a new chain does not have; \
         remove them and list the validators in the genesis file",
    ))
}

#[derive(Deserialize)]
struct StakingGenesis {
    params: StakingParamsJson,
}

#[derive(Deserialize)]
struct StakingParamsJson {
    unbonding_time: String,
    max_validators: u32,
    max_entries: u32,
    historical_entries: u32,
    bond_denom: String,
    min_commission_rate: String,
}

/// Only the parameters: the validators are those of the genesis file, for good.
fn init_staking(store: &mut dyn KvWrite, genesis: StakingGenesis) -> Result<()> {
    let p = genesis.params;
    if p.historical_entries == 0 {
        // The node reads its last block from these entries after a restart.
        return Err(invalid("staking", "historical_entries must be above 0"));
    }
    let seconds = p
        .unbonding_time
        .strip_suffix('s')
        .and_then(|s| s.parse().ok());
    let seconds = seconds.ok_or_else(|| {
        invalid("staking", format!("unbonding_time {}", p.unbonding_time))
    })?;
    let rate = decimal(&p.min_commission_rate).ok_or_else(|| {
        invalid(
            "staking",
            format!("min_commission_rate {}", p.min_commission_rate),
        )
    })?;
    let params = StakingParams {
        unbonding_time: Some(prost_types::Duration { seconds, nanos: 0 }),
        max_validators: p.max_validators,
        max_entries: p.max_entries,
        historical_entries: p.historical_entries,
        bond_denom: p.bond_denom,
        min_commission_rate: rate.to_string(),
    };
    Ok(set_staking_params(store, &params)?)
}

/// A decimal with up to 18 places, as the integer that Go stores.
fn decimal(text: &str) -> Option<u128> {
    let (whole, fraction) = text.split_once('.').unwrap_or((text, ""));
    let digits = |t: &str| t.bytes().all(|b| b.is_ascii_digit());
    if whole.is_empty()
        || fraction.len() > 18
        || !digits(whole)
        || !digits(fraction)
    {
        return None;
    }
    format!("{whole}{fraction:0<18}").parse().ok()
}

#[derive(Deserialize)]
struct SudoGenesis {
    sudoers: SudoersJson,
    zero_gas_actors: Option<ZeroGasActors>,
    #[serde(default)]
    wasm_block_hooks_contract: String,
}

#[derive(Deserialize)]
struct SudoersJson {
    root: String,
    #[serde(default)]
    roles: Vec<RoleMembers>,
}

fn init_sudo(store: &mut dyn KvWrite, genesis: SudoGenesis) -> Result<()> {
    let check = |address: &String| {
        nibiru_node_fees::parse_bech32_address(address)
            .map_err(|e| invalid("sudo", e))
    };
    let SudoersJson { root, mut roles } = genesis.sudoers;
    check(&root)?;
    let hooks = genesis.wasm_block_hooks_contract;
    if !hooks.is_empty() {
        check(&hooks)?;
    }
    for role in &mut roles {
        role.members.iter().try_for_each(|m| check(m).map(drop))?;
        role.members.sort();
        role.members.dedup();
    }
    roles.sort_by(|a, b| a.role.cmp(&b.role));
    store.set(&sudo_key(1), &Sudoers { root, roles }.encode_to_vec())?;
    if let Some(actors) = genesis.zero_gas_actors {
        store.set(&sudo_key(2), &actors.encode_to_vec())?;
    }
    Ok(store.set(&sudo_key(3), hooks.as_bytes())?)
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::MemStore;

    use super::*;
    use crate::steps::tests::modules;

    #[test]
    fn a_file_with_genesis_transactions_is_refused() {
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        let run = |txs: &str| {
            let file = format!(r#"{{"genutil":{{"gen_txs":[{txs}]}}}}"#);
            init(&mut MemStore::default(), &modules.wasm, &file)
        };
        run("").unwrap();
        let error = run(r#"{"body":{}}"#).unwrap_err().to_string();
        assert!(error.contains("x-staking"), "{error}");
    }

    #[test]
    fn the_factory_gets_the_next_account_number_once() {
        let auth = |accounts: &str| {
            let json = format!(r#"{{"accounts":[{accounts}]}}"#);
            let json = RawValue::from_string(json).unwrap();
            let json = genesis_evm::with_factory_account(&json).unwrap();
            serde_json::from_str::<serde_json::Value>(&json).unwrap()["accounts"]
                .take()
        };
        let module = r#"{"base_account":{"address":"b","account_number":"4"}}"#;
        let accounts = auth(&format!(
            r#"{{"address":"a","account_number":"0"}},{module}"#
        ));
        assert_eq!(accounts[2]["base_account"]["account_number"], "5");
        let again = auth(&accounts[2].to_string());
        assert_eq!(again.as_array().unwrap().len(), 1);
    }
}
