//! Storage layout.
//!
//! These records equal the Go bank store, byte for byte, so migrating them
//! is a copy and raw readers of balances keep their keys:
//!
//! | Key                               | Value                      |
//! |-----------------------------------|----------------------------|
//! | `0x00 denom`                      | supply, decimal text       |
//! | `0x01 denom`                      | protobuf bank `Metadata`   |
//! | `0x02 len(addr) addr denom`       | balance, decimal text      |
//! | `0x03 denom 0x00 len(addr) addr`  | `0x00`, index of holders   |
//! | `0x0f bech32(addr) 0x00`          | wei below one unibi, 32-byte big endian |
//!
//! Zero amounts are never stored. A balance and its index record exist
//! together, so a write touches the index only when a balance starts or
//! stops being zero, and never has to read it.
//!
//! Three records are new:
//!
//! - `policy`: JSON [`Policy`]. It replaces the Go params (`0x05`) and
//!   send-enabled flags (`0x04`), and holds the authority and blocked
//!   addresses that Go keeps in memory. One read covers every rule a
//!   transfer must check.
//! - `minter/NAME`: JSON [`Minter`].
//! - `net_wei`: JSON signed integer. NIBI is conserved as
//!   `sum(balances) * 10^12 + sum(wei) = supply * 10^12 + net_wei`.

use std::collections::{BTreeMap, BTreeSet};

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    from_json, to_json_vec, DenomMetadata, DenomUnit, Int256, Order, Record, Storage, Uint256,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::Item;
use nibiru_std::proto::cosmos::bank::v1beta1::{
    DenomUnit as ProtoUnit, Metadata as ProtoMetadata,
};
use prost::Message;

use crate::error::{ContractError, Result};
use crate::msg::Coin;

pub const SUPPLY: u8 = 0x00;
pub const METADATA: u8 = 0x01;
pub const BALANCE: u8 = 0x02;
pub const HOLDER: u8 = 0x03;
pub const WEI: u8 = 0x0f;

pub const POLICY: Item<Policy> = Item::new("policy");
pub const NET_WEI: Item<Int256> = Item::new("net_wei");

/// The bank coin whose balance the EVM reads with 18 decimals.
pub const NIBI: &str = "unibi";
pub const WEI_PER_UNIBI: u64 = 1_000_000_000_000;
/// Account of the `fee_collector` module.
pub const FEE_COLLECTOR: &str = "nibi17xpfvakm2amg962yls6f84z3kell8c5l8u8ezw";

const PREFIX: &str = "nibi";

/// The rules a transfer checks, kept in one record.
#[cw_serde]
pub struct Policy {
    /// May change send restrictions through [`crate::msg::ExecuteMsg`].
    pub authority: String,
    pub default_send_enabled: bool,
    /// Denoms that differ from the default.
    pub send_enabled: BTreeMap<String, bool>,
    /// Accounts that may not receive user sends, attached funds or payouts.
    pub blocked: BTreeSet<String>,
}

impl Policy {
    pub fn check_enabled(&self, coins: &[Coin]) -> Result<()> {
        for Coin { denom, .. } in coins {
            let enabled = self.send_enabled.get(denom);
            if !enabled.unwrap_or(&self.default_send_enabled) {
                return Err(ContractError::SendDisabled(denom.clone()));
            }
        }
        Ok(())
    }

    pub fn check_recipient(&self, to: &Account) -> Result<()> {
        if self.blocked.contains(to.as_str()) {
            return Err(ContractError::Blocked(to.text.clone()));
        }
        Ok(())
    }
}

/// What one named minter may do.
#[cw_serde]
pub struct Minter {
    /// Mints into and burns from this account. A contract may use the minter
    /// when it is this account.
    pub account: String,
    /// Exact denoms, or prefixes that end in `*`.
    pub denoms: Vec<String>,
    pub mint: bool,
    pub burn: bool,
}

impl Minter {
    pub fn covers(&self, denom: &str) -> bool {
        self.denoms.iter().any(|pattern| {
            match pattern.strip_suffix('*') {
                Some(prefix) => denom.starts_with(prefix),
                None => denom == pattern,
            }
        })
    }
}

fn minter_key(name: &str) -> Vec<u8> {
    format!("minter/{name}").into_bytes()
}

pub fn minter(store: &dyn Storage, name: &str) -> Result<Option<Minter>> {
    let record = store.get(&minter_key(name));
    Ok(record.map(from_json).transpose()?)
}

pub fn set_minter(
    store: &mut dyn Storage,
    name: &str,
    minter: Option<&Minter>,
) -> Result<()> {
    match minter {
        Some(minter) => {
            Account::parse(&minter.account)?;
            store.set(&minter_key(name), &to_json_vec(minter)?);
        }
        None => store.remove(&minter_key(name)),
    }
    Ok(())
}

/// A validated account address: its canonical text and its raw key.
#[derive(Clone, Debug, PartialEq)]
pub struct Account {
    text: String,
    /// The address bytes behind one length byte, as the store keys use them.
    key: Vec<u8>,
}

impl Account {
    pub fn parse(input: &str) -> Result<Self> {
        let invalid = || ContractError::InvalidAddress(input.to_string());
        let (prefix, words, variant) =
            bech32::decode(input).map_err(|_| invalid())?;
        let bytes = Vec::from_base32(&words).map_err(|_| invalid())?;
        let len = u8::try_from(bytes.len()).map_err(|_| invalid())?;
        if prefix != PREFIX || variant != Variant::Bech32 || len == 0 {
            return Err(invalid());
        }
        let mut key = vec![len];
        key.extend(bytes);
        Ok(Self {
            text: input.to_ascii_lowercase(),
            key,
        })
    }

    /// Reads the length-prefixed address at the start of a key.
    fn from_key(key: &[u8]) -> Result<Self> {
        let corrupt = ContractError::Corrupt("address key");
        let Some(raw) = key.first().and_then(|n| key.get(1..=*n as usize))
        else {
            return Err(corrupt);
        };
        let text = bech32::encode(PREFIX, raw.to_base32(), Variant::Bech32)
            .map_err(|_| corrupt)?;
        Ok(Self {
            text,
            key: key[..=raw.len()].to_vec(),
        })
    }

    pub fn as_str(&self) -> &str {
        &self.text
    }
}

pub fn check_denom(denom: &str) -> Result<()> {
    let bytes = denom.as_bytes();
    if (3..=128).contains(&bytes.len())
        && bytes[0].is_ascii_alphabetic()
        && bytes
            .iter()
            .all(|b| b.is_ascii_alphanumeric() || b"/:._-".contains(b))
    {
        return Ok(());
    }
    Err(ContractError::InvalidDenom(denom.to_string()))
}

fn key(prefix: u8, parts: &[&[u8]]) -> Vec<u8> {
    let mut key = vec![prefix];
    parts.iter().for_each(|part| key.extend(*part));
    key
}

pub fn balance_key(account: &Account, denom: &str) -> Vec<u8> {
    key(BALANCE, &[&account.key, denom.as_bytes()])
}

fn holder_key(denom: &str, account: &Account) -> Vec<u8> {
    key(HOLDER, &[denom.as_bytes(), &[0], &account.key])
}

fn wei_key(account: &Account) -> Vec<u8> {
    key(WEI, &[account.text.as_bytes(), &[0]])
}

fn decode_amount(bytes: &[u8]) -> Result<Uint256> {
    std::str::from_utf8(bytes)
        .ok()
        .and_then(|text| text.parse().ok())
        .ok_or(ContractError::Corrupt("amount"))
}

fn load_amount(store: &dyn Storage, key: &[u8]) -> Result<Uint256> {
    store
        .get(key)
        .map_or(Ok(Uint256::zero()), |bytes| decode_amount(&bytes))
}

fn save_amount(store: &mut dyn Storage, key: &[u8], amount: Uint256) {
    if amount.is_zero() {
        store.remove(key);
    } else {
        store.set(key, amount.to_string().as_bytes());
    }
}

pub fn balance(
    store: &dyn Storage,
    account: &Account,
    denom: &str,
) -> Result<Uint256> {
    load_amount(store, &balance_key(account, denom))
}

/// Replaces a balance. `old` is the stored amount, which every caller has
/// just read; it decides whether the holder index changes.
pub fn set_balance(
    store: &mut dyn Storage,
    account: &Account,
    denom: &str,
    old: Uint256,
    new: Uint256,
) {
    if old == new {
        return;
    }
    save_amount(store, &balance_key(account, denom), new);
    if new.is_zero() {
        store.remove(&holder_key(denom, account));
    } else if old.is_zero() {
        store.set(&holder_key(denom, account), &[0]);
    }
}

pub fn supply(store: &dyn Storage, denom: &str) -> Result<Uint256> {
    load_amount(store, &key(SUPPLY, &[denom.as_bytes()]))
}

pub fn set_supply(store: &mut dyn Storage, denom: &str, amount: Uint256) {
    save_amount(store, &key(SUPPLY, &[denom.as_bytes()]), amount);
}

fn decode_wei(bytes: &[u8]) -> Result<Uint256> {
    let bytes = <[u8; 32]>::try_from(bytes)
        .map_err(|_| ContractError::Corrupt("wei remainder"))?;
    Ok(Uint256::from_be_bytes(bytes))
}

/// The part of an account's NIBI below one unibi, in wei.
pub fn wei(store: &dyn Storage, account: &Account) -> Result<Uint256> {
    store
        .get(&wei_key(account))
        .map_or(Ok(Uint256::zero()), |bytes| decode_wei(&bytes))
}

pub fn set_wei(store: &mut dyn Storage, account: &Account, amount: Uint256) {
    if amount.is_zero() {
        store.remove(&wei_key(account));
    } else {
        store.set(&wei_key(account), &amount.to_be_bytes());
    }
}

fn metadata_key(denom: &str) -> Vec<u8> {
    key(METADATA, &[denom.as_bytes()])
}

/// Up to `limit` records under `prefix` whose suffix sorts after `after`,
/// with the prefix cut off.
fn page(
    store: &dyn Storage,
    prefix: Vec<u8>,
    after: Option<Vec<u8>>,
    limit: u32,
) -> Vec<Record> {
    let start = match after {
        Some(after) => [prefix.as_slice(), &after, &[0]].concat(),
        None => prefix.clone(),
    };
    // The next prefix. An address can end in 0xff, so carry.
    let mut end = prefix.clone();
    while end.last() == Some(&0xff) {
        end.pop();
    }
    if let Some(last) = end.last_mut() {
        *last += 1;
    }
    store
        .range(Some(&start), Some(&end), Order::Ascending)
        .take(limit as usize)
        .map(|(key, value)| (key[prefix.len()..].to_vec(), value))
        .collect()
}

fn text(bytes: Vec<u8>) -> Result<String> {
    String::from_utf8(bytes).map_err(|_| ContractError::Corrupt("key text"))
}

fn coins(records: Vec<Record>) -> Result<Vec<Coin>> {
    records
        .into_iter()
        .map(|(denom, amount)| {
            Ok(Coin {
                denom: text(denom)?,
                amount: decode_amount(&amount)?,
            })
        })
        .collect()
}

pub fn balances(
    store: &dyn Storage,
    account: &Account,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<Coin>> {
    let prefix = key(BALANCE, &[&account.key]);
    coins(page(store, prefix, after.map(String::into_bytes), limit))
}

pub fn total_supply(
    store: &dyn Storage,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<Coin>> {
    let after = after.map(String::into_bytes);
    coins(page(store, vec![SUPPLY], after, limit))
}

/// Stores metadata as the Go keeper does. Whoever creates the metadata
/// validates its text.
pub fn set_metadata(
    store: &mut dyn Storage,
    metadata: DenomMetadata,
) -> Result<()> {
    check_denom(&metadata.base)?;
    let record = ProtoMetadata {
        description: metadata.description,
        denom_units: metadata
            .denom_units
            .into_iter()
            .map(|unit| ProtoUnit {
                denom: unit.denom,
                exponent: unit.exponent,
                aliases: unit.aliases,
            })
            .collect(),
        base: metadata.base,
        display: metadata.display,
        name: metadata.name,
        symbol: metadata.symbol,
        uri: metadata.uri,
        uri_hash: metadata.uri_hash,
    };
    store.set(&metadata_key(&record.base), &record.encode_to_vec());
    Ok(())
}

fn decode_metadata(record: &[u8]) -> Result<DenomMetadata> {
    let record = ProtoMetadata::decode(record)
        .map_err(|_| ContractError::Corrupt("metadata"))?;
    Ok(DenomMetadata {
        description: record.description,
        denom_units: record
            .denom_units
            .into_iter()
            .map(|unit| DenomUnit {
                denom: unit.denom,
                exponent: unit.exponent,
                aliases: unit.aliases,
            })
            .collect(),
        base: record.base,
        display: record.display,
        name: record.name,
        symbol: record.symbol,
        uri: record.uri,
        uri_hash: record.uri_hash,
    })
}

pub fn metadata(
    store: &dyn Storage,
    denom: &str,
) -> Result<Option<DenomMetadata>> {
    let record = store.get(&metadata_key(denom));
    record.map(|record| decode_metadata(&record)).transpose()
}

pub fn all_metadata(
    store: &dyn Storage,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<DenomMetadata>> {
    let after = after.map(String::into_bytes);
    page(store, vec![METADATA], after, limit)
        .into_iter()
        .map(|(_, record)| decode_metadata(&record))
        .collect()
}

pub fn holders(
    store: &dyn Storage,
    denom: &str,
    after: Option<Account>,
    limit: u32,
) -> Result<Vec<Account>> {
    let prefix = key(HOLDER, &[denom.as_bytes(), &[0]]);
    page(store, prefix, after.map(|account| account.key), limit)
        .into_iter()
        .map(|(key, _)| Account::from_key(&key))
        .collect()
}

pub fn wei_remainders(
    store: &dyn Storage,
    after: Option<Account>,
    limit: u32,
) -> Result<Vec<(String, Uint256)>> {
    let after = after.map(|account| [account.text.as_bytes(), &[0]].concat());
    page(store, vec![WEI], after, limit)
        .into_iter()
        .map(|(mut key, value)| {
            key.pop();
            Ok((text(key)?, decode_wei(&value)?))
        })
        .collect()
}
