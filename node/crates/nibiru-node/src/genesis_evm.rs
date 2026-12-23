//! Imports the `evm` section of a genesis file: parameters, contracts and
//! FunToken mappings.

use nibiru_node_evm::layout::{code_hash, code_key, slot_key, EVM};
use nibiru_node_fees::{parse_bech32_address, validate_denom, Accounts, U256};
use nibiru_node_store::store_key;
use nibiru_node_types::KvWrite;
use prost::Message;
use revm::primitives::{keccak256, Address, Bytes, B256};
use serde::Deserialize;
use serde_json::{json, value::RawValue, Value};
use sha2::{Digest, Sha256};

use crate::evm::params_key;
use crate::genesis::invalid;
use crate::Result;

const FACTORY: &str = "nibi1ecqy9wrgxqqqp4z2tyqymf22qp0lmnulf283ls";
const FACTORY_CODE_HASH: &str =
    "0xc4d5542b53a8b779595a20a8ddd60e58a6c49d3c3decc2df83ced1c69c8ca807";

#[derive(Deserialize)]
pub(crate) struct EvmGenesis {
    params: ParamsJson,
    #[serde(default)]
    accounts: Vec<ContractJson>,
    #[serde(default)]
    funtoken_mappings: Vec<MappingJson>,
}

#[derive(Deserialize)]
struct ParamsJson {
    #[serde(default)]
    extra_eips: Vec<String>,
    #[serde(default)]
    evm_channels: Vec<String>,
    create_funtoken_fee: String,
    canonical_wnibi: Address,
    #[serde(default)]
    wasm_plugins: Vec<PluginJson>,
}

#[derive(Deserialize)]
struct PluginJson {
    name: String,
    addr: String,
}

#[derive(Deserialize)]
struct ContractJson {
    address: Address,
    #[serde(default)]
    code: Bytes,
    #[serde(default)]
    storage: Vec<SlotJson>,
}

#[derive(Deserialize)]
struct SlotJson {
    key: B256,
    value: B256,
}

#[derive(Deserialize)]
struct MappingJson {
    erc20_addr: Address,
    bank_denom: String,
    #[serde(default)]
    is_made_from_coin: bool,
}

/// `eth.evm.v1.Params` without `extra_eips`. `nibiru-std` lacks the last two
/// fields.
#[derive(Clone, PartialEq, Message)]
struct Params {
    #[prost(string, repeated, tag = "8")]
    evm_channels: Vec<String>,
    #[prost(string, tag = "9")]
    create_funtoken_fee: String,
    #[prost(bytes = "vec", tag = "10")]
    canonical_wnibi: Vec<u8>,
    #[prost(message, repeated, tag = "11")]
    wasm_plugins: Vec<Plugin>,
}

#[derive(Clone, PartialEq, Message)]
struct Plugin {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(string, tag = "2")]
    addr: String,
}

/// `eth.evm.v1.FunToken`, whose address Go stores as 20 raw bytes.
#[derive(Clone, PartialEq, Message)]
struct Mapping {
    #[prost(bytes = "vec", tag = "1")]
    erc20: Vec<u8>,
    #[prost(string, tag = "2")]
    denom: String,
    #[prost(bool, tag = "3")]
    from_coin: bool,
}

/// Adds the account of the ERC-2470 factory to the `auth` section, as Go does
/// before its modules read the file. The factory's code is in `evm`.
pub(crate) fn with_factory_account(auth: &RawValue) -> Result<String> {
    let mut auth: Value =
        serde_json::from_str(auth.get()).map_err(|e| invalid("auth", e))?;
    let accounts = auth["accounts"]
        .as_array_mut()
        .ok_or_else(|| invalid("auth", "accounts is not a list"))?;
    let mut next = 0;
    for account in accounts.iter() {
        let base = account.get("base_account").unwrap_or(account);
        if base["address"] == FACTORY {
            return Ok(auth.to_string());
        }
        let number = base["account_number"].as_str().unwrap_or_default();
        let number: u64 = number.parse().map_err(|e| {
            invalid("auth", format!("account_number {number}: {e}"))
        })?;
        next = next.max(number.saturating_add(1));
    }
    accounts.push(json!({
        "@type": "/eth.types.v1.EthAccount",
        "base_account": {
            "address": FACTORY,
            "pub_key": null,
            "account_number": next.to_string(),
            "sequence": "0",
        },
        "code_hash": FACTORY_CODE_HASH,
    }));
    Ok(auth.to_string())
}

pub(crate) fn init(store: &mut dyn KvWrite, genesis: EvmGenesis) -> Result<()> {
    set_params(store, genesis.params)?;
    Accounts::ensure_module(store, EVM, &["minter", "burner"])?;
    for contract in &genesis.accounts {
        set_contract(store, contract)?;
    }
    for mapping in genesis.funtoken_mappings {
        set_mapping(store, mapping)?;
    }
    Ok(())
}

fn set_params(store: &mut dyn KvWrite, params: ParamsJson) -> Result<()> {
    if !params.extra_eips.is_empty() {
        return Err(invalid("evm", "this node cannot run extra_eips"));
    }
    let fee = &params.create_funtoken_fee;
    let fee = U256::from_str_radix(fee, 10)
        .map_err(|_| invalid("evm", format!("create_funtoken_fee {fee}")))?;
    let mut plugins = vec![];
    for PluginJson { name, addr } in params.wasm_plugins {
        let wrong = |why: &str| invalid("evm", format!("plugin {name}: {why}"));
        // The name ends at a zero byte in its key.
        if name.is_empty() || name.contains('\0') {
            return Err(wrong("bad name"));
        }
        let contract =
            parse_bech32_address(&addr).map_err(|e| wrong(&e.to_string()))?;
        let key = store_key(EVM, &[&[9], name.as_bytes(), &[0]].concat());
        if store.get(&key)?.is_some() {
            return Err(wrong("duplicate name"));
        }
        store.set(&key, &contract)?;
        plugins.push(Plugin { name, addr });
    }
    let params = Params {
        evm_channels: params.evm_channels,
        create_funtoken_fee: fee.to_string(),
        canonical_wnibi: params.canonical_wnibi.to_vec(),
        wasm_plugins: plugins,
    };
    Ok(store.set(&params_key(), &params.encode_to_vec())?)
}

fn set_contract(store: &mut dyn KvWrite, contract: &ContractJson) -> Result<()> {
    let ContractJson {
        address,
        code,
        storage,
    } = contract;
    let wrong = |why: &str| invalid("evm", format!("contract {address}: {why}"));
    let account = Accounts::get(store, &address[..])?
        .ok_or_else(|| wrong("the auth section has no account for it"))?;
    if !code.is_empty() {
        let hash = keccak256(code);
        if code_hash(&account) != hash {
            return Err(wrong("the account has another code hash"));
        }
        store.set(&code_key(&hash), code)?;
    }
    for SlotJson { key, value } in storage {
        store.set(&slot_key(address, (*key).into()), &value[..])?;
    }
    Ok(())
}

fn set_mapping(store: &mut dyn KvWrite, mapping: MappingJson) -> Result<()> {
    let MappingJson {
        erc20_addr: erc20,
        bank_denom: denom,
        is_made_from_coin: from_coin,
    } = mapping;
    validate_denom(&denom).map_err(|e| invalid("evm", e))?;
    let id = Sha256::digest(format!("{erc20}|{denom}"));
    let by_erc20 = [&[6], &erc20[..], &id[..]].concat();
    let by_denom = [&[7], denom.as_bytes(), &[0], &id[..]].concat();
    let record = Mapping {
        erc20: erc20.to_vec(),
        denom,
        from_coin,
    };
    let key = [&[5], &id[..]].concat();
    store.set(&store_key(EVM, &key), &record.encode_to_vec())?;
    store.set(&store_key(EVM, &by_erc20), &[])?;
    Ok(store.set(&store_key(EVM, &by_denom), &[])?)
}
