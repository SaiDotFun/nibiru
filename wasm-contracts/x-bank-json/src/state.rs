//! Storage layout.
//!
//! Every record is JSON behind a `cw_state` map or item, and every integer is
//! a JSON string. `map` below is `len(name) name`, with a two-byte length:
//!
//! | Key                            | Value                               |
//! |--------------------------------|-------------------------------------|
//! | `map(supply) denom`            | `"123"`                             |
//! | `map(metadata) denom`          | [`DenomMetadata`]                   |
//! | `map(balance) len addr denom`  | `"123"`                             |
//! | `map(holder) len denom addr`   | `{}`, index of holders              |
//! | `map(wei) addr`                | `"123"`, wei below one unibi        |
//! | `map(minter) name`             | [`Minter`]                          |
//! | `policy`                       | [`Policy`]                          |
//! | `net_wei`                      | signed integer                      |
//!
//! Addresses in keys are raw bytes, about half the size of the bech32 text.
//! Balances and supply keep the Go store's order. Holders do not: Go sorts
//! them by address length first, so accounts come before contracts there.
//!
//! Zero amounts are never stored. A balance and its index record exist
//! together, so a write touches the index only when a balance starts or
//! stops being zero, and never has to read it.
//!
//! NIBI is conserved as
//! `sum(balances) * 10^12 + sum(wei) = supply * 10^12 + net_wei`.

use std::collections::{BTreeMap, BTreeSet};

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    DenomMetadata, Empty, Int256, Order, StdResult, Storage, Uint256,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Bound, Item, Map};

use crate::error::{ContractError, Result};
use crate::msg::Coin;

pub const SUPPLY: Map<&str, Uint256> = Map::new("supply");
pub const METADATA: Map<&str, DenomMetadata> = Map::new("metadata");
pub const BALANCE: Map<(&[u8], &str), Uint256> = Map::new("balance");
pub const HOLDER: Map<(&str, &[u8]), Empty> = Map::new("holder");
pub const WEI: Map<&[u8], Uint256> = Map::new("wei");
pub const MINTER: Map<&str, Minter> = Map::new("minter");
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
        self.denoms
            .iter()
            .any(|pattern| match pattern.strip_suffix('*') {
                Some(prefix) => denom.starts_with(prefix),
                None => denom == pattern,
            })
    }
}

pub fn minter(store: &dyn Storage, name: &str) -> Result<Option<Minter>> {
    Ok(MINTER.may_load(store, name)?)
}

pub fn set_minter(
    store: &mut dyn Storage,
    name: &str,
    minter: Option<&Minter>,
) -> Result<()> {
    match minter {
        Some(minter) => {
            Account::parse(&minter.account)?;
            MINTER.save(store, name, minter)?;
        }
        None => MINTER.remove(store, name),
    }
    Ok(())
}

/// A validated account address: its canonical text and its raw bytes.
#[derive(Clone, Debug, PartialEq)]
pub struct Account {
    text: String,
    raw: Vec<u8>,
}

impl Account {
    pub fn parse(input: &str) -> Result<Self> {
        let invalid = || ContractError::InvalidAddress(input.to_string());
        let (prefix, words, variant) =
            bech32::decode(input).map_err(|_| invalid())?;
        let raw = Vec::from_base32(&words).map_err(|_| invalid())?;
        if prefix != PREFIX
            || variant != Variant::Bech32
            || !(1..=255).contains(&raw.len())
        {
            return Err(invalid());
        }
        Ok(Self {
            text: input.to_ascii_lowercase(),
            raw,
        })
    }

    fn from_raw(raw: Vec<u8>) -> Result<Self> {
        let text = bech32::encode(PREFIX, raw.to_base32(), Variant::Bech32)
            .map_err(|_| ContractError::Corrupt("address key"))?;
        Ok(Self { text, raw })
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

/// The stored amount, or zero when there is no record.
fn amount(record: StdResult<Option<Uint256>>) -> Result<Uint256> {
    Ok(record?.unwrap_or_default())
}

const INFALLIBLE: &str = "an integer or empty struct always serializes";

pub fn balance(
    store: &dyn Storage,
    account: &Account,
    denom: &str,
) -> Result<Uint256> {
    amount(BALANCE.may_load(store, (&account.raw, denom)))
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
    let raw = account.raw.as_slice();
    if new.is_zero() {
        BALANCE.remove(store, (raw, denom));
        HOLDER.remove(store, (denom, raw));
        return;
    }
    BALANCE.save(store, (raw, denom), &new).expect(INFALLIBLE);
    if old.is_zero() {
        let index = HOLDER.save(store, (denom, raw), &Empty {});
        index.expect(INFALLIBLE);
    }
}

pub fn supply(store: &dyn Storage, denom: &str) -> Result<Uint256> {
    amount(SUPPLY.may_load(store, denom))
}

pub fn set_supply(store: &mut dyn Storage, denom: &str, amount: Uint256) {
    if amount.is_zero() {
        SUPPLY.remove(store, denom);
    } else {
        SUPPLY.save(store, denom, &amount).expect(INFALLIBLE);
    }
}

/// The part of an account's NIBI below one unibi, in wei.
pub fn wei(store: &dyn Storage, account: &Account) -> Result<Uint256> {
    amount(WEI.may_load(store, &account.raw))
}

pub fn set_wei(store: &mut dyn Storage, account: &Account, amount: Uint256) {
    if amount.is_zero() {
        WEI.remove(store, &account.raw);
    } else {
        WEI.save(store, &account.raw, &amount).expect(INFALLIBLE);
    }
}

pub fn metadata(
    store: &dyn Storage,
    denom: &str,
) -> Result<Option<DenomMetadata>> {
    Ok(METADATA.may_load(store, denom)?)
}

/// Whoever creates the metadata validates its text.
pub fn set_metadata(
    store: &mut dyn Storage,
    metadata: DenomMetadata,
) -> Result<()> {
    check_denom(&metadata.base)?;
    Ok(METADATA.save(store, &metadata.base, &metadata)?)
}

fn coin(record: StdResult<(String, Uint256)>) -> Result<Coin> {
    let (denom, amount) = record?;
    Ok(Coin { denom, amount })
}

pub fn balances(
    store: &dyn Storage,
    account: &Account,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<Coin>> {
    let after = after.as_deref().map(Bound::exclusive);
    BALANCE
        .prefix(&account.raw)
        .range(store, after, None, Order::Ascending)
        .take(limit as usize)
        .map(coin)
        .collect()
}

pub fn total_supply(
    store: &dyn Storage,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<Coin>> {
    let after = after.as_deref().map(Bound::exclusive);
    SUPPLY
        .range(store, after, None, Order::Ascending)
        .take(limit as usize)
        .map(coin)
        .collect()
}

/// Metadata ordered by base denom.
pub fn all_metadata(
    store: &dyn Storage,
    after: Option<String>,
    limit: u32,
) -> Result<Vec<DenomMetadata>> {
    let after = after.as_deref().map(Bound::exclusive);
    METADATA
        .range(store, after, None, Order::Ascending)
        .take(limit as usize)
        .map(|record| Ok(record?.1))
        .collect()
}

pub fn holders(
    store: &dyn Storage,
    denom: &str,
    after: Option<Account>,
    limit: u32,
) -> Result<Vec<Account>> {
    let after = after.as_ref().map(|a| Bound::exclusive(a.raw.as_slice()));
    HOLDER
        .prefix(denom)
        .keys(store, after, None, Order::Ascending)
        .take(limit as usize)
        .map(|raw| Account::from_raw(raw?))
        .collect()
}

pub fn wei_remainders(
    store: &dyn Storage,
    after: Option<Account>,
    limit: u32,
) -> Result<Vec<(String, Uint256)>> {
    let after = after.as_ref().map(|a| Bound::exclusive(a.raw.as_slice()));
    WEI.range(store, after, None, Order::Ascending)
        .take(limit as usize)
        .map(|record| {
            let (raw, wei) = record?;
            Ok((Account::from_raw(raw)?.text, wei))
        })
        .collect()
}
