//! The `wasm` section of a genesis file, as x/wasm/keeper/genesis.go reads it.
//! It holds the codes and the contracts with their state and protocol roles.

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_fees::validate_denom;
use nibiru_node_store::store_key;
use nibiru_node_types::KvWrite;
use nibiru_node_wasm_host::proto::{
    self, AbsoluteTxPosition, AccessConfig, CodeInfo, ContractCodeHistoryEntry,
    ContractInfo, HistoryOperation,
};
use nibiru_node_wasm_host::{decode_address, keys, WasmHost};
use prost::Message;
use serde::de::{Error as _, IgnoredAny};
use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;

use crate::genesis::invalid;
use crate::Result;

#[derive(Deserialize)]
pub(crate) struct WasmGenesis<'a> {
    params: Params,
    #[serde(default)]
    codes: Vec<Code>,
    #[serde(borrow, default)]
    contracts: Vec<Contract<'a>>,
    #[serde(default)]
    sequences: Vec<Sequence>,
}

#[derive(Deserialize)]
struct Params {
    code_upload_access: Access,
    instantiate_default_permission: String,
}

#[derive(Deserialize)]
struct Access {
    permission: String,
    #[serde(default)]
    addresses: Vec<String>,
}

#[derive(Deserialize)]
struct Code {
    #[serde(deserialize_with = "number")]
    code_id: u64,
    code_info: Info,
    #[serde(deserialize_with = "base64")]
    code_bytes: Vec<u8>,
    #[serde(default)]
    pinned: bool,
}

#[derive(Deserialize)]
struct Info {
    #[serde(deserialize_with = "base64")]
    code_hash: Vec<u8>,
    creator: String,
    instantiate_config: Access,
}

#[derive(Deserialize)]
struct Contract<'a> {
    contract_address: String,
    contract_info: InstanceInfo,
    #[serde(default)]
    contract_state: Vec<Model>,
    #[serde(borrow)]
    contract_code_history: Vec<History<'a>>,
    #[serde(default)]
    x_role: String,
    x_grant: Option<Grant>,
}

#[derive(Deserialize)]
struct InstanceInfo {
    #[serde(deserialize_with = "number")]
    code_id: u64,
    creator: String,
    #[serde(default)]
    admin: String,
    label: String,
    created: Position,
    #[serde(default)]
    ibc_port_id: String,
    extension: Option<IgnoredAny>,
}

#[derive(Deserialize)]
struct Position {
    #[serde(deserialize_with = "number")]
    block_height: u64,
    #[serde(deserialize_with = "number")]
    tx_index: u64,
}

#[derive(Deserialize)]
struct Model {
    #[serde(deserialize_with = "hex")]
    key: Vec<u8>,
    #[serde(deserialize_with = "base64")]
    value: Vec<u8>,
}

#[derive(Deserialize)]
struct History<'a> {
    operation: String,
    #[serde(deserialize_with = "number")]
    code_id: u64,
    updated: Position,
    /// Go keeps the bytes of the file.
    #[serde(borrow)]
    msg: &'a RawValue,
}

/// What a role may do in ordinary transactions: the message `XGrant`.
#[derive(Clone, PartialEq, Deserialize, Message)]
struct Grant {
    #[prost(string, tag = "1")]
    #[serde(default)]
    module: String,
    #[prost(string, repeated, tag = "2")]
    #[serde(default)]
    mint: Vec<String>,
    #[prost(string, repeated, tag = "3")]
    #[serde(default)]
    burn: Vec<String>,
    #[prost(bool, tag = "4")]
    #[serde(default)]
    send_from_module: bool,
    #[prost(bool, tag = "5")]
    #[serde(default)]
    send_from_caller: bool,
    #[prost(bool, tag = "6")]
    #[serde(default)]
    act_as_module: bool,
    #[prost(string, repeated, tag = "7")]
    #[serde(default)]
    metadata: Vec<String>,
    #[prost(string, repeated, tag = "8")]
    #[serde(default)]
    burn_from_any: Vec<String>,
}

#[derive(Deserialize)]
struct Sequence {
    #[serde(deserialize_with = "base64")]
    id_key: Vec<u8>,
    #[serde(deserialize_with = "number")]
    value: u64,
}

fn number<'de, D: Deserializer<'de>>(
    json: D,
) -> std::result::Result<u64, D::Error> {
    String::deserialize(json)?.parse().map_err(D::Error::custom)
}

/// Go writes null for no bytes.
fn base64<'de, D: Deserializer<'de>>(
    json: D,
) -> std::result::Result<Vec<u8>, D::Error> {
    let text = Option::<String>::deserialize(json)?.unwrap_or_default();
    STANDARD.decode(text).map_err(D::Error::custom)
}

fn hex<'de, D: Deserializer<'de>>(
    json: D,
) -> std::result::Result<Vec<u8>, D::Error> {
    hex::decode(String::deserialize(json)?).map_err(D::Error::custom)
}

impl From<Position> for AbsoluteTxPosition {
    fn from(p: Position) -> Self {
        Self {
            block_height: p.block_height,
            tx_index: p.tx_index,
        }
    }
}

fn wrong(why: impl std::fmt::Display) -> crate::Error {
    invalid("wasm", why)
}

fn address(text: &str) -> Result<Vec<u8>> {
    decode_address(text).map_err(|e| wrong(format!("address {text:?}: {e}")))
}

fn access_type(name: &str) -> Result<i32> {
    let kind = match name {
        "Nobody" => proto::AccessType::Nobody,
        "Everybody" => proto::AccessType::Everybody,
        "AnyOfAddresses" => proto::AccessType::AnyOfAddresses,
        _ => return Err(wrong(format!("access type {name}"))),
    };
    Ok(kind as i32)
}

fn access(access: Access) -> Result<AccessConfig> {
    Ok(AccessConfig {
        permission: access_type(&access.permission)?,
        addresses: access.addresses,
    })
}

/// Writes a record that must not exist yet.
fn add(store: &mut dyn KvWrite, key: &[u8], value: &[u8]) -> Result<()> {
    if store.get(key)?.is_some() {
        return Err(wrong(format!("duplicate record {}", hex::encode(key))));
    }
    Ok(store.set(key, value)?)
}

pub(crate) fn init(
    store: &mut dyn KvWrite,
    host: &WasmHost,
    genesis: WasmGenesis,
) -> Result<()> {
    let params = proto::Params {
        code_upload_access: access(genesis.params.code_upload_access)?,
        instantiate_default_permission: access_type(
            &genesis.params.instantiate_default_permission,
        )?,
    };
    store.set(&keys::params(), &params.encode_to_vec())?;
    let last_code = genesis.codes.iter().map(|c| c.code_id).max().unwrap_or(0);
    for code in genesis.codes {
        init_code(store, host, code)?;
    }
    for contract in genesis.contracts {
        let name = contract.contract_address.clone();
        init_contract(store, contract)
            .map_err(|e| wrong(format!("contract {name}: {e}")))?;
    }
    for Sequence { id_key, value } in genesis.sequences {
        add(
            store,
            &store_key(keys::STORE, &id_key),
            &value.to_be_bytes(),
        )?;
    }
    let next_code = next(store, &keys::last_code_id())?;
    if next_code <= last_code {
        return Err(wrong(format!(
            "the next code {next_code} must be above {last_code}"
        )));
    }
    let id = next(store, &keys::last_contract_id())?;
    let unused = keys::classic_address(id, id);
    if store.get(&keys::contract(&unused))?.is_some() {
        return Err(wrong(format!("contract sequence {id} was used already")));
    }
    Ok(host.load_pinned(store)?)
}

/// The number that a sequence gives next.
pub(crate) fn next(store: &dyn KvWrite, key: &[u8]) -> Result<u64> {
    let Some(bytes) = store.get(key)? else {
        return Ok(1);
    };
    let bytes = bytes.try_into().map_err(|_| wrong("bad sequence"))?;
    Ok(u64::from_be_bytes(bytes))
}

/// shortcut: Go also takes compressed code. Its exports have none, so it is
/// refused here until a file needs it.
fn init_code(
    store: &mut dyn KvWrite,
    host: &WasmHost,
    code: Code,
) -> Result<()> {
    let id = code.code_id;
    let hash = host.restore_code(&code.code_bytes)?;
    if hash != code.code_info.code_hash {
        return Err(wrong(format!("code {id} has another hash")));
    }
    let info = CodeInfo {
        code_hash: hash,
        creator: code.code_info.creator,
        instantiate_config: access(code.code_info.instantiate_config)?,
    };
    add(store, &keys::code(id), &info.encode_to_vec())?;
    if code.pinned {
        store.set(&keys::pinned(id), &[1])?;
    }
    Ok(())
}

fn init_contract(store: &mut dyn KvWrite, contract: Contract) -> Result<()> {
    let info = contract.contract_info;
    let addr = address(&contract.contract_address)?;
    let creator = address(&info.creator)?;
    if store.get(&keys::code(info.code_id))?.is_none() {
        return Err(wrong(format!("no code {}", info.code_id)));
    }
    if info.extension.is_some() {
        return Err(wrong("contract extensions are not supported"));
    }
    if !contract.x_role.is_empty() {
        check_role(&contract.x_role, &addr, &info.admin)?;
        add(store, &keys::x_contract(&contract.x_role), &addr)?;
        add(store, &keys::x_role(&addr), contract.x_role.as_bytes())?;
    }
    if let Some(grant) = contract.x_grant {
        if contract.x_role.is_empty() {
            return Err(wrong("a grant without a role"));
        }
        check_grant(&grant)?;
        let key = [&[0x13], contract.x_role.as_bytes()].concat();
        store.set(&store_key(keys::STORE, &key), &grant.encode_to_vec())?;
    }
    let info = ContractInfo {
        code_id: info.code_id,
        creator: info.creator,
        admin: info.admin,
        label: info.label,
        created: Some(info.created.into()),
        ibc_port_id: info.ibc_port_id,
        extension: None,
    };
    add(store, &keys::contract(&addr), &info.encode_to_vec())?;

    let mut entries = vec![];
    for entry in contract.contract_code_history {
        entries.push(history(entry)?);
    }
    let (Some(first), Some(last)) = (entries.first(), entries.last()) else {
        return Err(wrong("no code history"));
    };
    let updated = |e: &ContractCodeHistoryEntry| e.updated.clone();
    let created = updated(first).unwrap_or_default();
    store.set(&keys::by_creator(&creator, &created, &addr), &[])?;
    let changed = updated(last).unwrap_or_default();
    store.set(&keys::by_code(last.code_id, &changed, &addr), &[])?;
    for (position, entry) in (1u64..).zip(&entries) {
        let mut key = keys::history(&addr);
        key.extend(position.to_be_bytes());
        store.set(&key, &entry.encode_to_vec())?;
    }
    let prefix = keys::contract_store(&addr);
    for Model { key, value } in contract.contract_state {
        add(store, &[&prefix[..], &key].concat(), &value)?;
    }
    Ok(())
}

fn history(entry: History) -> Result<ContractCodeHistoryEntry> {
    let name = entry
        .operation
        .strip_prefix("CONTRACT_CODE_HISTORY_OPERATION_TYPE_");
    let operation = match name {
        Some("INIT") => HistoryOperation::Init,
        Some("MIGRATE") => HistoryOperation::Migrate,
        Some("GENESIS") => HistoryOperation::Genesis,
        _ => return Err(wrong(format!("operation {}", entry.operation))),
    };
    Ok(ContractCodeHistoryEntry {
        operation: operation as i32,
        code_id: entry.code_id,
        updated: Some(entry.updated.into()),
        msg: entry.msg.get().into(),
    })
}

/// Go's `ValidateXContract`: only the chain may change a contract with a role.
fn check_role(role: &str, addr: &[u8], admin: &str) -> Result<()> {
    let name = role.strip_prefix("x/").unwrap_or_default().as_bytes();
    let known =
        |b: &u8| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'_';
    let ok = name.first().is_some_and(u8::is_ascii_lowercase)
        && name.iter().all(known);
    if !ok || addr.len() != 32 || !admin.is_empty() {
        return Err(wrong(format!("role {role:?}, its address or admin")));
    }
    Ok(())
}

fn check_grant(grant: &Grant) -> Result<()> {
    let needs_module = grant.send_from_module
        || grant.act_as_module
        || [&grant.mint, &grant.burn, &grant.burn_from_any]
            .iter()
            .any(|denoms| !denoms.is_empty());
    if grant.module.is_empty() && needs_module {
        return Err(wrong("the grant needs a module account"));
    }
    if grant.module.ends_with("-adapter") {
        return Err(wrong(format!("grant module {}", grant.module)));
    }
    let denoms = [&grant.mint, &grant.burn, &grant.burn_from_any];
    let denoms = denoms.into_iter().flatten();
    // Only metadata may be granted for every denom.
    let metadata = grant.metadata.iter().filter(|d| *d != "*");
    for denom in denoms.chain(metadata) {
        validate_denom(denom.strip_suffix('*').unwrap_or(denom))
            .map_err(|e| wrong(format!("grant denom {denom:?}: {e}")))?;
    }
    Ok(())
}
