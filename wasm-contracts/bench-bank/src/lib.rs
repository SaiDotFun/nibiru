//! Minimal contract bank for the x/wasm bank benchmark.
//!
//! It speaks the subset of x-bank's messages the benchmark uses, so the
//! harness drives both the same way: host-only sudo moves and a balance
//! query. A second instance stands in for a Sai perp: it accepts funded calls
//! and makes the bank calls a trade makes. The host routes those to whichever
//! bank is under test.

use nibiru_std::cw::{
    to_json_binary, BankMsg, Binary, Coin, CosmosMsg, Deps, DepsMut, Env,
    MessageInfo, Response, StdError, StdResult, Storage, Uint128, WasmMsg,
};
use nibiru_std::cw_schema::cw_serde;

/// Account of the `fee_collector` module, as in x-bank.
pub const FEE_COLLECTOR: &str = "nibi17xpfvakm2amg962yls6f84z3kell8c5l8u8ezw";

/// Balance key: `b`, the bech32 address, a zero byte, then the denom. The value
/// is the amount as 16 big-endian bytes. Hosts read it raw with this layout.
pub fn balance_key(address: &str, denom: &str) -> Vec<u8> {
    let mut key = Vec::with_capacity(2 + address.len() + denom.len());
    key.push(b'b');
    key.extend_from_slice(address.as_bytes());
    key.push(0);
    key.extend_from_slice(denom.as_bytes());
    key
}

fn balance(storage: &dyn Storage, address: &str, denom: &str) -> StdResult<u128> {
    match storage.get(&balance_key(address, denom)) {
        None => Ok(0),
        Some(raw) => Ok(u128::from_be_bytes(
            raw.as_slice()
                .try_into()
                .map_err(|_| StdError::generic_err("corrupt balance"))?,
        )),
    }
}

fn set_balance(storage: &mut dyn Storage, address: &str, denom: &str, amount: u128) {
    let key = balance_key(address, denom);
    if amount == 0 {
        storage.remove(&key);
    } else {
        storage.set(&key, &amount.to_be_bytes());
    }
}

fn add(storage: &mut dyn Storage, to: &str, coin: &Coin) -> StdResult<()> {
    let total = balance(storage, to, &coin.denom)?
        .checked_add(coin.amount.u128())
        .ok_or_else(|| StdError::generic_err("balance overflow"))?;
    set_balance(storage, to, &coin.denom, total);
    Ok(())
}

fn move_coins(storage: &mut dyn Storage, from: &str, to: &str, amount: &[Coin]) -> StdResult<()> {
    for coin in amount {
        let value = coin.amount.u128();
        let have = balance(storage, from, &coin.denom)?;
        let left = have.checked_sub(value).ok_or_else(|| {
            StdError::generic_err(format!("insufficient {}: {have} < {value}", coin.denom))
        })?;
        set_balance(storage, from, &coin.denom, left);
        add(storage, to, coin)?;
    }
    Ok(())
}

#[cw_serde]
#[derive(Default)]
pub struct InstantiateMsg {
    #[serde(default)]
    pub genesis: Genesis,
}

#[cw_serde]
#[derive(Default)]
pub struct Genesis {
    pub balances: Vec<Balance>,
}

#[cw_serde]
pub struct Balance {
    pub address: String,
    pub coins: Vec<Coin>,
}

#[cw_serde]
pub enum ExecuteMsg {
    /// Funded-call target that does nothing.
    Noop {},
    /// Perp stand-in: read its own balance, pay out to a trader, and settle
    /// fees through a funded call to a vault.
    Trade {
        payout_to: String,
        payout: Coin,
        vault: String,
        settle: Coin,
    },
}

/// Host-only moves, named and shaped as in x-bank. The host has already
/// validated every address.
#[cw_serde]
pub enum SudoMsg {
    Send { from: String, to: String, amount: Vec<Coin> },
    Transfer { from: String, to: String, amount: Vec<Coin> },
    AttachFunds { from: String, contract: String, amount: Vec<Coin> },
    PayFee { payer: String, amount: Vec<Coin> },
}

#[cw_serde]
pub enum QueryMsg {
    /// Returns a `Coin`.
    Balance { address: String, denom: String },
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(deps: DepsMut, _: Env, _: MessageInfo, msg: InstantiateMsg) -> StdResult<Response> {
    for Balance { address, coins } in msg.genesis.balances {
        let address = deps.api.addr_validate(&address)?;
        for coin in &coins {
            add(deps.storage, address.as_str(), coin)?;
        }
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(deps: DepsMut, env: Env, _: MessageInfo, msg: ExecuteMsg) -> StdResult<Response> {
    match msg {
        ExecuteMsg::Noop {} => Ok(Response::new()),
        ExecuteMsg::Trade { payout_to, payout, vault, settle } => {
            let have = deps.querier.query_balance(env.contract.address, &payout.denom)?.amount;
            if have < payout.amount + settle.amount {
                return Err(StdError::generic_err("perp stand-in is underfunded"));
            }
            let msgs: Vec<CosmosMsg> = vec![
                BankMsg::Send { to_address: payout_to, amount: vec![payout] }.into(),
                WasmMsg::Execute {
                    contract_addr: vault,
                    msg: to_json_binary(&ExecuteMsg::Noop {})?,
                    funds: vec![settle],
                }
                .into(),
            ];
            Ok(Response::new().add_messages(msgs))
        }
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(deps: DepsMut, _: Env, msg: SudoMsg) -> StdResult<Response> {
    match msg {
        SudoMsg::Send { from, to, amount } | SudoMsg::Transfer { from, to, amount } => {
            move_coins(deps.storage, &from, &to, &amount)?
        }
        SudoMsg::AttachFunds { from, contract, amount } => {
            move_coins(deps.storage, &from, &contract, &amount)?
        }
        SudoMsg::PayFee { payer, amount } => move_coins(deps.storage, &payer, FEE_COLLECTOR, &amount)?,
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::Balance { address, denom } => {
            let amount = Uint128::new(balance(deps.storage, &address, &denom)?);
            to_json_binary(&Coin { denom, amount })
        }
    }
}

#[cfg(test)]
mod tests;
