//! Writes the `auth` and `bank` sections of a genesis file's `app_state`.

use std::collections::{BTreeMap, BTreeSet};

use nibiru_node_types::KvWrite;
use nibiru_std::proto::cosmos::auth::v1beta1::{
    BaseAccount, ModuleAccount, Params,
};
use nibiru_std::proto::cosmos::bank::v1beta1 as bank;
use prost::Message;
use prost_types::Any;
use ruint::aliases::U256;
use serde::{Deserialize, Deserializer};
use serde_json::Value;

use crate::account::EthAccount;
use crate::bank::{set_amount, set_balance, set_remainder, supply_key, STORE};
use crate::coin::parse_amount;
use crate::keys::key;
use crate::{
    parse_bech32_address, sdk, validate_coins, validate_denom, Account,
    Accounts, Coin, Error, Result, FEE_COLLECTOR, WEI_PER_UNIBI,
};

/// Writes accounts and the auth parameters, from the JSON of `app_state.auth`.
pub fn init_auth(store: &mut dyn KvWrite, json: &str) -> Result<()> {
    let genesis: AuthGenesis =
        serde_json::from_str(json).map_err(|e| invalid("auth", e))?;
    let p = genesis.params;
    if p.tx_sig_limit == 0
        || p.max_memo_characters == 0
        || p.tx_size_cost_per_byte == 0
        || p.sig_verify_cost_ed25519 == 0
        || p.sig_verify_cost_secp256k1 == 0
    {
        return Err(invalid("auth", "a parameter is zero"));
    }
    let params = Params {
        max_memo_characters: p.max_memo_characters,
        tx_sig_limit: p.tx_sig_limit,
        tx_size_cost_per_byte: p.tx_size_cost_per_byte,
        sig_verify_cost_ed25519: p.sig_verify_cost_ed25519,
        sig_verify_cost_secp256k1: p.sig_verify_cost_secp256k1,
    };
    store.set(&key("acc", &[&[0x00]]), &params.encode_to_vec())?;

    let mut accounts = genesis
        .accounts
        .into_iter()
        .map(GenesisAccount::build)
        .collect::<Result<Vec<_>>>()?;
    number_accounts(&mut accounts);
    let mut addresses = BTreeSet::new();
    for account in &accounts {
        let address = parse_bech32_address(&account.base().address)?;
        Accounts::set(store, &address, account)?;
        if !addresses.insert(address) {
            return Err(invalid(
                "auth",
                format!("two accounts for {}", account.base().address),
            ));
        }
    }
    if let Some(last) = accounts.iter().map(|a| a.base().account_number).max() {
        let next = last
            .checked_add(1)
            .ok_or_else(|| invalid("auth", "account number is too large"))?;
        Accounts::set_next_number(store, next)?;
    }
    Accounts::ensure_module(store, FEE_COLLECTOR, &[])?;
    Ok(())
}

/// Genesis tools leave every account at number 0. The first account with a
/// number keeps it, and the others get the lowest free ones.
fn number_accounts(accounts: &mut [Account]) {
    let mut used = BTreeSet::new();
    let mut repeated: BTreeMap<u64, Vec<usize>> = BTreeMap::new();
    for (i, account) in accounts.iter().enumerate() {
        let number = account.base().account_number;
        if !used.insert(number) {
            repeated.entry(number).or_default().push(i);
        }
    }
    let mut free = 0;
    for i in repeated.into_values().flatten() {
        while !used.insert(free) {
            free += 1;
        }
        accounts[i].base_mut().account_number = free;
    }
}

/// Writes balances, supply and denom settings, from the JSON of
/// `app_state.bank`.
pub fn init_bank(store: &mut dyn KvWrite, json: &str) -> Result<()> {
    let genesis: BankGenesis =
        serde_json::from_str(json).map_err(|e| invalid("bank", e))?;
    let default_send_enabled = genesis.params.default_send_enabled;
    let params = bank::Params {
        default_send_enabled,
        ..Default::default()
    };
    store.set(&key(STORE, &[&[0x05]]), &params.encode_to_vec())?;
    // `params.send_enabled` is the old place for these. Newer entries win.
    let entries = genesis
        .params
        .send_enabled
        .iter()
        .chain(&genesis.send_enabled);
    for entry in entries {
        validate_denom(&entry.denom).map_err(|e| invalid("bank", e))?;
        let value: &[u8] = if entry.enabled { &[0x08, 0x01] } else { &[] };
        store.set(&key(STORE, &[&[0x04], entry.denom.as_bytes()]), value)?;
    }

    let mut supply: BTreeMap<String, U256> = BTreeMap::new();
    let mut addresses = BTreeSet::new();
    for balance in &genesis.balances {
        let address = parse_bech32_address(&balance.address)?;
        for Coin { denom, amount } in coins(&balance.coins)? {
            set_balance(store, &address, &denom, amount)?;
            let total = supply.entry(denom).or_default();
            *total = total
                .checked_add(amount)
                .ok_or_else(|| invalid("bank", "supply is over 256 bits"))?;
        }
        if !addresses.insert(address) {
            return Err(invalid(
                "bank",
                format!("two balances for {}", balance.address),
            ));
        }
    }
    let stated: BTreeMap<_, _> = coins(&genesis.supply)?
        .into_iter()
        .map(|c| (c.denom, c.amount))
        .collect();
    if !stated.is_empty() && stated != supply {
        return Err(invalid("bank", "supply is not the sum of the balances"));
    }
    for (denom, amount) in &supply {
        set_amount(store, &supply_key(denom), *amount)?;
    }

    for metadata in genesis.denom_metadata {
        let record = key(STORE, &[&[0x01], metadata.base.as_bytes()]);
        store.set(&record, &metadata.build().encode_to_vec())?;
    }
    for wei in &genesis.wei_balances {
        let amount = U256::from(wei.wei_store_bal);
        if amount >= WEI_PER_UNIBI {
            return Err(invalid(
                "bank",
                format!("wei remainder {amount} is over 10^12"),
            ));
        }
        set_remainder(store, &parse_bech32_address(&wei.addr_bech32)?, amount)?;
    }
    Ok(())
}

fn invalid(module: &str, why: impl std::fmt::Display) -> Error {
    sdk::invalid_request(format!("{module} genesis: {why}"))
}

fn coins(json: &[JsonCoin]) -> Result<Vec<Coin>> {
    let coins = json
        .iter()
        .map(|c| {
            Ok(Coin::new(
                c.denom.clone(),
                parse_amount(c.amount.as_bytes())?,
            ))
        })
        .collect::<Result<Vec<_>>>()?;
    validate_coins(&coins).map_err(|e| invalid("bank", e))?;
    Ok(coins)
}

/// Protobuf JSON writes 64-bit numbers as strings.
fn number<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<u64, D::Error> {
    match Value::deserialize(d)? {
        Value::String(text) => text.parse().map_err(serde::de::Error::custom),
        value => value
            .as_u64()
            .ok_or_else(|| serde::de::Error::custom("expected a number")),
    }
}

#[derive(Deserialize)]
struct AuthGenesis {
    params: AuthParams,
    #[serde(default)]
    accounts: Vec<GenesisAccount>,
}

#[derive(Deserialize)]
struct AuthParams {
    #[serde(deserialize_with = "number")]
    max_memo_characters: u64,
    #[serde(deserialize_with = "number")]
    tx_sig_limit: u64,
    #[serde(deserialize_with = "number")]
    tx_size_cost_per_byte: u64,
    #[serde(deserialize_with = "number")]
    sig_verify_cost_ed25519: u64,
    #[serde(deserialize_with = "number")]
    sig_verify_cost_secp256k1: u64,
}

#[derive(Deserialize)]
#[serde(tag = "@type")]
enum GenesisAccount {
    #[serde(rename = "/cosmos.auth.v1beta1.BaseAccount")]
    Base(JsonBase),
    #[serde(rename = "/cosmos.auth.v1beta1.ModuleAccount")]
    Module {
        base_account: JsonBase,
        name: String,
        permissions: Vec<String>,
    },
    #[serde(rename = "/eth.types.v1.EthAccount")]
    Eth {
        base_account: JsonBase,
        code_hash: String,
    },
}

#[derive(Deserialize)]
struct JsonBase {
    address: String,
    #[serde(default)]
    pub_key: Option<JsonKey>,
    #[serde(deserialize_with = "number")]
    account_number: u64,
    #[serde(deserialize_with = "number")]
    sequence: u64,
}

#[derive(Deserialize)]
struct JsonKey {
    #[serde(rename = "@type")]
    type_url: String,
    /// Base64, for every key but a multisig.
    #[serde(default)]
    key: String,
    #[serde(default)]
    threshold: u32,
    #[serde(default)]
    public_keys: Vec<JsonKey>,
}

impl GenesisAccount {
    fn build(self) -> Result<Account> {
        Ok(match self {
            GenesisAccount::Base(base) => Account::Base(base.build()?),
            GenesisAccount::Module {
                base_account,
                name,
                permissions,
            } => {
                let base_account = Some(base_account.build()?);
                Account::Module(ModuleAccount {
                    base_account,
                    name,
                    permissions,
                })
            }
            GenesisAccount::Eth {
                base_account,
                code_hash,
            } => Account::Eth(EthAccount {
                base_account: Some(base_account.build()?),
                code_hash,
            }),
        })
    }
}

impl JsonBase {
    fn build(self) -> Result<BaseAccount> {
        Ok(BaseAccount {
            address: self.address,
            pub_key: self.pub_key.map(JsonKey::build).transpose()?,
            account_number: self.account_number,
            sequence: self.sequence,
        })
    }
}

impl JsonKey {
    fn build(self) -> Result<Any> {
        #[derive(Clone, PartialEq, Message)]
        struct Single {
            #[prost(bytes = "vec", tag = "1")]
            key: Vec<u8>,
        }
        #[derive(Clone, PartialEq, Message)]
        struct Multisig {
            #[prost(uint32, tag = "1")]
            threshold: u32,
            #[prost(message, repeated, tag = "2")]
            public_keys: Vec<Any>,
        }
        let value = if self.public_keys.is_empty() {
            use base64::prelude::{Engine, BASE64_STANDARD};
            let key = BASE64_STANDARD
                .decode(self.key)
                .map_err(|e| invalid("auth", e))?;
            Single { key }.encode_to_vec()
        } else {
            let public_keys = self
                .public_keys
                .into_iter()
                .map(JsonKey::build)
                .collect::<Result<_>>()?;
            Multisig {
                threshold: self.threshold,
                public_keys,
            }
            .encode_to_vec()
        };
        Ok(Any {
            type_url: self.type_url,
            value,
        })
    }
}

#[derive(Deserialize)]
struct BankGenesis {
    params: BankParams,
    #[serde(default)]
    balances: Vec<JsonBalance>,
    #[serde(default)]
    supply: Vec<JsonCoin>,
    #[serde(default)]
    denom_metadata: Vec<JsonMetadata>,
    #[serde(default)]
    send_enabled: Vec<JsonSendEnabled>,
    #[serde(default)]
    wei_balances: Vec<JsonWei>,
}

#[derive(Deserialize)]
struct BankParams {
    #[serde(default)]
    send_enabled: Vec<JsonSendEnabled>,
    default_send_enabled: bool,
}

#[derive(Deserialize)]
struct JsonSendEnabled {
    denom: String,
    enabled: bool,
}

#[derive(Deserialize)]
struct JsonBalance {
    address: String,
    coins: Vec<JsonCoin>,
}

#[derive(Deserialize)]
struct JsonCoin {
    denom: String,
    amount: String,
}

#[derive(Deserialize)]
struct JsonWei {
    addr_bech32: String,
    #[serde(deserialize_with = "number")]
    wei_store_bal: u64,
}

#[derive(Deserialize)]
#[serde(default)]
#[derive(Default)]
struct JsonMetadata {
    description: String,
    denom_units: Vec<JsonUnit>,
    base: String,
    display: String,
    name: String,
    symbol: String,
    uri: String,
    uri_hash: String,
}

#[derive(Deserialize)]
struct JsonUnit {
    denom: String,
    exponent: u32,
    #[serde(default)]
    aliases: Vec<String>,
}

impl JsonMetadata {
    fn build(self) -> bank::Metadata {
        let unit = |u: JsonUnit| bank::DenomUnit {
            denom: u.denom,
            exponent: u.exponent,
            aliases: u.aliases,
        };
        bank::Metadata {
            description: self.description,
            denom_units: self.denom_units.into_iter().map(unit).collect(),
            base: self.base,
            display: self.display,
            name: self.name,
            symbol: self.symbol,
            uri: self.uri,
            uri_hash: self.uri_hash,
        }
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::MemStore;
    use serde::Deserialize;

    use super::*;
    use crate::testutil::{apply, Changes};

    #[derive(Deserialize)]
    struct File {
        genesis: Vector,
    }

    /// Two genesis sections and every record Go's `InitGenesis` wrote.
    #[derive(Deserialize)]
    struct Vector {
        auth: Value,
        bank: Value,
        records: Changes,
    }

    #[test]
    fn writes_the_records_go_writes() {
        let file: File =
            serde_json::from_str(include_str!("../testdata/bank.json")).unwrap();
        let mut want = MemStore::default();
        apply(&mut want, &file.genesis.records);
        let mut got = MemStore::default();
        init_auth(&mut got, &file.genesis.auth.to_string()).unwrap();
        init_bank(&mut got, &file.genesis.bank.to_string()).unwrap();
        for key in got.0.keys().chain(want.0.keys()) {
            let text = |s: &MemStore| {
                s.0.get(key)
                    .map(|v| String::from_utf8_lossy(v).into_owned())
            };
            assert_eq!(
                text(&got),
                text(&want),
                "{}",
                String::from_utf8_lossy(key)
            );
        }
        assert!(got.0 == want.0);
    }

    #[test]
    fn rejects_an_account_number_with_no_next_one() {
        let file: File =
            serde_json::from_str(include_str!("../testdata/bank.json")).unwrap();
        let mut auth = file.genesis.auth;
        let number = auth["accounts"]
            .as_array_mut()
            .unwrap()
            .iter_mut()
            .find_map(|a| a.get_mut("account_number"))
            .unwrap();
        *number = u64::MAX.to_string().into();
        let result = init_auth(&mut MemStore::default(), &auth.to_string());
        assert!(result.unwrap_err().to_string().contains("too large"));
    }

    #[test]
    fn rejects_a_supply_that_differs_from_the_balances() {
        let json = |supply: &str| {
            let address = crate::bech32_address(&[1; 20]);
            format!(
                r#"{{"params": {{"default_send_enabled": true}},
                    "balances": [{{"address": "{address}", "coins": [{{"denom": "unibi", "amount": "5"}}]}}],
                    "supply": [{{"denom": "unibi", "amount": "{supply}"}}]}}"#
            )
        };
        init_bank(&mut MemStore::default(), &json("5")).unwrap();
        assert!(init_bank(&mut MemStore::default(), &json("6")).is_err());
    }
}
