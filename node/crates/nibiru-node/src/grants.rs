//! What a contract with a role may do to the bank when it is not called by its
//! module: only what the chain granted to the role. A port of Go's
//! `x/wasm/keeper/x_contract_grants.go`.

use nibiru_node_fees::{
    bech32_address, check_recipient, module_address, parse_bech32_address,
    validate_coins, validate_denom, Account, Accounts, Bank, Coin, GasKv,
    NativeBank,
};
use nibiru_node_store::store_key;
use nibiru_node_types::{Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, sdk, wasm::INVALID, wasm::UNKNOWN_MSG, RoleCaller,
};
use prost::Message;
use serde::{de::IgnoredAny, Deserialize};
use serde_json::value::RawValue;

use crate::effects::EffectCoin;
use crate::messages::{positive, proto_int};
use crate::messages_tokenfactory::Metadata;

const MINTER: &str = "minter";
const BURNER: &str = "burner";

/// Go's `maccPerms`: every module account and its permissions.
const MODULE_ACCOUNTS: [(&str, &[&str]); 16] = [
    ("fee_collector", &[]),
    ("distribution", &[]),
    ("inflation", &[MINTER, BURNER]),
    ("bonded_tokens_pool", &[BURNER, "staking"]),
    ("not_bonded_tokens_pool", &[BURNER, "staking"]),
    ("gov", &[BURNER]),
    ("oracle", &[]),
    ("transfer", &[MINTER, BURNER]),
    ("interchainaccounts", &[]),
    ("evm", &[MINTER, BURNER]),
    ("epochs", &[]),
    ("sudo", &[]),
    ("treasury_pool", &[]),
    ("wasm", &[BURNER]),
    ("tokenfactory", &[MINTER, BURNER]),
    ("feeibc", &[]),
];

/// `cosmwasm.wasm.v1.XGrant`. Its lists hold denoms, or prefixes that end in
/// `*`.
#[derive(Clone, PartialEq, Message)]
struct Grant {
    #[prost(string, tag = "1")]
    module: String,
    #[prost(string, repeated, tag = "2")]
    mint: Vec<String>,
    /// What the contract may burn of its own coins.
    #[prost(string, repeated, tag = "3")]
    burn: Vec<String>,
    #[prost(bool, tag = "4")]
    send_from_module: bool,
    #[prost(bool, tag = "5")]
    send_from_caller: bool,
    #[prost(bool, tag = "6")]
    act_as_module: bool,
    #[prost(string, repeated, tag = "7")]
    metadata: Vec<String>,
    #[prost(string, repeated, tag = "8")]
    burn_from_any: Vec<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
enum Operation {
    Mint {
        denom: String,
        amount: String,
        to: String,
    },
    /// Burns the contract's own coins when `from` is empty.
    Burn {
        denom: String,
        amount: String,
        #[serde(default)]
        from: String,
    },
    SendFromModule {
        to: String,
        amount: Vec<EffectCoin>,
    },
    SendFromCaller {
        from: String,
        to: String,
        amount: Vec<EffectCoin>,
    },
    AsModule(IgnoredAny),
    SetDenomMetadata {
        metadata: Metadata,
    },
}

fn grant_key(role: &str) -> Vec<u8> {
    store_key("wasm", &[&[0x13], role.as_bytes()].concat())
}

fn allowed(patterns: &[String], denom: &str) -> bool {
    patterns
        .iter()
        .any(|pattern| match pattern.strip_suffix('*') {
            Some(prefix) => denom.starts_with(prefix),
            None => pattern == denom,
        })
}

fn denied(text: String) -> wasm::Error {
    sdk::UNAUTHORIZED.wrap(format!("X contract: {text}"))
}

/// Performs one operation, if the grant of `role` has it.
pub(crate) fn apply_grant(
    caller: RoleCaller,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    role: &str,
    msg: &RawValue,
) -> wasm::Result<()> {
    // Go reads the grant without gas.
    let grant = store.get(&grant_key(role))?.unwrap_or_default();
    let grant = Grant::decode(&grant[..]).map_err(|e| {
        wasm::Error::Store(format!("corrupt grant of {role}: {e}"))
    })?;
    let operation = serde_json::from_str(msg.get())
        .map_err(|e| UNKNOWN_MSG.wrap(e.to_string()))?;
    let bank = &mut GasKv::new(store, gas);
    match operation {
        Operation::Mint { denom, amount, to } => {
            if !allowed(&grant.mint, &denom) {
                return Err(denied(format!("{role} may not mint {denom:?}")));
            }
            let coins = [coin(&denom, &amount)?];
            let to = parse_bech32_address(&to)?;
            refuse_module(bank, &to, "mint to")?;
            let module = module_with(&grant.module, MINTER)?;
            let own = module.ensure(bank)?;
            events.extend(NativeBank.mint(bank, &own, &coins)?);
            events.extend(NativeBank.send(bank, &own, &to, &coins)?);
        }
        Operation::Burn {
            denom,
            amount,
            from,
        } => {
            let coins = [coin(&denom, &amount)?];
            let from = match &from[..] {
                "" => caller.contract.to_vec(),
                from => parse_bech32_address(from)?,
            };
            let own = from == caller.contract;
            let denoms = if own {
                &grant.burn
            } else {
                &grant.burn_from_any
            };
            if !allowed(denoms, &denom) {
                if own || !grant.send_from_caller {
                    let from = bech32_address(&from);
                    return Err(denied(format!(
                        "{role} may not burn {denom:?} from {from}"
                    )));
                }
                check_signer(caller, &from)?;
            }
            refuse_module(bank, &from, "burn from")?;
            let module = module_with(&grant.module, BURNER)?;
            let own = module.ensure(bank)?;
            events.extend(NativeBank.send(bank, &from, &own, &coins)?);
            // Go reads the account again to burn.
            module.ensure(bank)?;
            events.extend(NativeBank.burn(bank, &own, &coins)?);
        }
        Operation::SendFromModule { to, amount } => {
            if !grant.send_from_module {
                return Err(denied(format!(
                    "{role} may not spend its module account"
                )));
            }
            let (address, coins) = payment(&to, &amount)?;
            let module = ModuleAccount::find(&grant.module)?;
            check_recipient(&address, &to)?;
            let from = module_address(module.name);
            events.extend(NativeBank.send(bank, &from, &address, &coins)?);
        }
        Operation::SendFromCaller { from, to, amount } => {
            if !grant.send_from_caller {
                return Err(denied(format!(
                    "{role} may not spend from its caller"
                )));
            }
            let from = parse_bech32_address(&from)?;
            let (to, coins) = payment(&to, &amount)?;
            check_signer(caller, &from)?;
            events.extend(NativeBank.send(bank, &from, &to, &coins)?);
        }
        Operation::AsModule(_) => {
            // shortcut: no role of the Go app has this grant. Port it when one
            // gets it. Until then such a grant stops the node.
            if grant.act_as_module {
                return Err(wasm::Error::Store(format!(
                    "{role} may act as its module, which this node cannot do"
                )));
            }
            return Err(denied(format!(
                "{role} may not act as its module account"
            )));
        }
        Operation::SetDenomMetadata { metadata } => {
            if !allowed(&grant.metadata, &metadata.base) {
                let base = &metadata.base;
                return Err(denied(format!(
                    "{role} may not set metadata for {base:?}"
                )));
            }
            metadata.validate().map_err(|e| INVALID.wrap(e))?;
            metadata.save(bank)?;
        }
    }
    Ok(())
}

/// Only an account that signed a direct call may lose its coins to it.
fn check_signer(caller: RoleCaller, from: &[u8]) -> wasm::Result<()> {
    if caller.signer == Some(from) {
        return Ok(());
    }
    let contract = bech32_address(caller.contract);
    let from = bech32_address(from);
    Err(denied(format!(
        "{from} is not the signer of this call to {contract}"
    )))
}

fn coin(denom: &str, amount: &str) -> wasm::Result<Coin> {
    let amount =
        proto_int(amount).map_err(|e| UNKNOWN_MSG.wrap(e.to_string()))?;
    let amount = match amount {
        Some(amount) => positive(Some(amount))?,
        None => None,
    };
    let amount = amount
        .ok_or_else(|| sdk::INVALID_COINS.wrap("amount must be positive"))?;
    validate_denom(denom).map_err(|e| sdk::INVALID_COINS.wrap(e))?;
    Ok(Coin::new(denom, amount))
}

fn payment(
    to: &str,
    amount: &[EffectCoin],
) -> wasm::Result<(Vec<u8>, Vec<Coin>)> {
    let to = parse_bech32_address(to)?;
    let coins = amount.iter().map(EffectCoin::parse);
    let mut coins = coins.collect::<wasm::Result<Vec<_>>>()?;
    coins.sort_by(|a, b| a.denom.cmp(&b.denom));
    if coins.is_empty() {
        return Err(sdk::INVALID_COINS.wrap("empty amount"));
    }
    validate_coins(&coins).map_err(|e| sdk::INVALID_COINS.wrap(e))?;
    Ok((to, coins))
}

/// Refuses module accounts, also gov's, which may receive transfers.
fn refuse_module(
    store: &dyn KvRead,
    address: &[u8],
    what: &str,
) -> wasm::Result<()> {
    let account = Accounts::get(store, address)?;
    let text = bech32_address(address);
    if matches!(account, Some(Account::Module(_)))
        || check_recipient(address, &text).is_err()
    {
        return Err(denied(format!("may not {what} {text}")));
    }
    Ok(())
}

struct ModuleAccount {
    name: &'static str,
    permissions: &'static [&'static str],
}

impl ModuleAccount {
    fn find(module: &str) -> wasm::Result<Self> {
        let known = MODULE_ACCOUNTS.iter().find(|(name, _)| *name == module);
        known
            .map(|&(name, permissions)| Self { name, permissions })
            .ok_or_else(|| denied(format!("unknown module account {module:?}")))
    }

    /// Go creates the account when a chain lacks it.
    fn ensure(&self, store: &mut dyn KvWrite) -> wasm::Result<[u8; 20]> {
        Ok(Accounts::ensure_module(store, self.name, self.permissions)?)
    }
}

fn module_with(module: &str, permission: &str) -> wasm::Result<ModuleAccount> {
    ModuleAccount::find(module)
        .ok()
        .filter(|account| account.permissions.contains(&permission))
        .ok_or_else(|| {
            denied(format!(
                "module account {module:?} lacks {permission} permission"
            ))
        })
}

#[cfg(test)]
#[path = "grants_test.rs"]
mod tests;
