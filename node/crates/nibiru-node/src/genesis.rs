//! Writes the genesis file's `app_state` into an empty state.

use std::collections::BTreeMap;

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_fees::{init_auth, init_bank};
use nibiru_node_types::KvWrite;
use nibiru_node_wasm_host::{keys, proto, WasmHost};
use nibiru_std::proto::cosmos::staking::v1beta1::Params as StakingParams;
use nibiru_std::proto::nibiru::sudo::{RoleMembers, Sudoers, ZeroGasActors};
use prost::Message;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::block::set_staking_params;
use crate::modules::sudo_key;
use crate::{Error, Result};

fn invalid(what: &str, why: impl std::fmt::Display) -> Error {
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
            "auth" => init_auth(store, json.get())?,
            "bank" => init_bank(store, json.get())?,
            "staking" => init_staking(store, parse(name, json)?)?,
            "sudo" => init_sudo(store, parse(name, json)?)?,
            "wasm" => init_wasm(store, wasm, parse(name, json)?)?,
            // shortcut: this node has no such module yet. Fail here instead
            // once genesis files of the Go node must start it.
            _ => eprintln!(
                "genesis: ignoring section {name}, which has no module yet"
            ),
        }
    }
    Ok(())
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
    if !genesis.wasm_block_hooks_contract.is_empty() {
        return Err(invalid("sudo", "this node does not run block hooks yet"));
    }
    let check = |address: &String| {
        nibiru_node_fees::parse_bech32_address(address)
            .map_err(|e| invalid("sudo", e))
    };
    let SudoersJson { root, mut roles } = genesis.sudoers;
    check(&root)?;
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
    Ok(store.set(&sudo_key(3), b"")?)
}

#[derive(Deserialize)]
struct WasmGenesis {
    params: WasmParamsJson,
    #[serde(default)]
    codes: Vec<serde::de::IgnoredAny>,
    #[serde(default)]
    contracts: Vec<serde::de::IgnoredAny>,
    #[serde(default)]
    sequences: Vec<SequenceJson>,
}

#[derive(Deserialize)]
struct WasmParamsJson {
    code_upload_access: AccessJson,
    instantiate_default_permission: String,
}

#[derive(Deserialize)]
struct AccessJson {
    permission: String,
    #[serde(default)]
    addresses: Vec<String>,
}

#[derive(Deserialize)]
struct SequenceJson {
    id_key: String,
    value: String,
}

fn access_type(name: &str) -> Result<i32> {
    let kind = match name {
        "Nobody" => proto::AccessType::Nobody,
        "Everybody" => proto::AccessType::Everybody,
        "AnyOfAddresses" => proto::AccessType::AnyOfAddresses,
        _ => return Err(invalid("wasm", format!("access type {name}"))),
    };
    Ok(kind as i32)
}

fn init_wasm(
    store: &mut dyn KvWrite,
    _: &WasmHost,
    genesis: WasmGenesis,
) -> Result<()> {
    if !genesis.codes.is_empty() || !genesis.contracts.is_empty() {
        return Err(invalid(
            "wasm",
            "contracts in the genesis file are not supported yet",
        ));
    }
    let access = genesis.params.code_upload_access;
    let params = proto::Params {
        code_upload_access: proto::AccessConfig {
            permission: access_type(&access.permission)?,
            addresses: access.addresses,
        },
        instantiate_default_permission: access_type(
            &genesis.params.instantiate_default_permission,
        )?,
    };
    store.set(&keys::params(), &params.encode_to_vec())?;
    for sequence in genesis.sequences {
        let key = STANDARD
            .decode(&sequence.id_key)
            .map_err(|e| invalid("wasm", e))?;
        let value: u64 =
            sequence.value.parse().map_err(|e| invalid("wasm", e))?;
        store.set(
            &nibiru_node_store::store_key(keys::STORE, &key),
            &value.to_be_bytes(),
        )?;
    }
    Ok(())
}
