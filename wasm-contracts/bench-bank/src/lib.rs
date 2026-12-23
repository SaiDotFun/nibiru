//! Minimal contract bank for the x/wasm bank benchmark.
//!
//! One instance acts as the bank: balances, a user send, a host send (what a
//! Go keeper would call), and a balance query. A second instance stands in for
//! a Sai perp: it accepts funded calls and makes the bank calls a trade makes,
//! through x/bank or through a bank contract.

use nibiru_std::cw::{
    to_json_binary, BankMsg, Binary, Coin, CosmosMsg, Deps, DepsMut, Env, MessageInfo, QueryRequest, Response, StdError, StdResult,
    Storage, Uint128, WasmMsg, WasmQuery,
};
use nibiru_std::cw_schema::cw_serde;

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

/// Key holding the bank contract address when this instance is a perp
/// stand-in that settles through a contract bank.
const BANK_KEY: &[u8] = b"bank";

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

fn move_coins(storage: &mut dyn Storage, from: &str, to: &str, amount: &[Coin]) -> StdResult<()> {
    for coin in amount {
        let value = coin.amount.u128();
        let have = balance(storage, from, &coin.denom)?;
        let left = have.checked_sub(value).ok_or_else(|| {
            StdError::generic_err(format!("insufficient {}: {have} < {value}", coin.denom))
        })?;
        set_balance(storage, from, &coin.denom, left);
        let got = balance(storage, to, &coin.denom)?;
        let total = got
            .checked_add(value)
            .ok_or_else(|| StdError::generic_err("balance overflow"))?;
        set_balance(storage, to, &coin.denom, total);
    }
    Ok(())
}

#[cw_serde]
pub struct InstantiateMsg {
    /// Set only on a perp stand-in that settles through a contract bank.
    pub bank: Option<String>,
}

#[cw_serde]
pub enum ExecuteMsg {
    /// Bank: move coins from the sender.
    Send { to_address: String, amount: Vec<Coin> },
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

#[cw_serde]
pub enum SudoMsg {
    /// Bank: a host move, as fee deduction or attached funds would make.
    Send {
        from_address: String,
        to_address: String,
        amount: Vec<Coin>,
    },
    /// Bank: create coins.
    Mint { to_address: String, amount: Vec<Coin> },
}

#[cw_serde]
pub enum QueryMsg {
    Balance { address: String, denom: String },
}

#[cw_serde]
pub struct BalanceResponse {
    pub amount: Coin,
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(deps: DepsMut, _: Env, _: MessageInfo, msg: InstantiateMsg) -> StdResult<Response> {
    if let Some(bank) = msg.bank {
        let bank = deps.api.addr_validate(&bank)?;
        deps.storage.set(BANK_KEY, bank.as_bytes());
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(deps: DepsMut, env: Env, info: MessageInfo, msg: ExecuteMsg) -> StdResult<Response> {
    match msg {
        ExecuteMsg::Send { to_address, amount } => {
            let to = deps.api.addr_validate(&to_address)?;
            move_coins(deps.storage, info.sender.as_str(), to.as_str(), &amount)?;
            Ok(Response::new())
        }
        ExecuteMsg::Noop {} => Ok(Response::new()),
        ExecuteMsg::Trade { payout_to, payout, vault, settle } => {
            let me = env.contract.address.to_string();
            let bank = deps
                .storage
                .get(BANK_KEY)
                .map(String::from_utf8)
                .transpose()
                .map_err(|_| StdError::generic_err("corrupt bank address"))?;
            let have = match &bank {
                None => deps.querier.query_balance(&me, &payout.denom)?.amount,
                Some(bank) => {
                    let query = QueryMsg::Balance { address: me, denom: payout.denom.clone() };
                    let resp: BalanceResponse = deps.querier.query(&QueryRequest::Wasm(
                        WasmQuery::Smart { contract_addr: bank.clone(), msg: to_json_binary(&query)? },
                    ))?;
                    resp.amount.amount
                }
            };
            if have < payout.amount + settle.amount {
                return Err(StdError::generic_err("perp stand-in is underfunded"));
            }
            let noop = to_json_binary(&ExecuteMsg::Noop {})?;
            let msgs: Vec<CosmosMsg> = match bank {
                None => vec![
                    BankMsg::Send { to_address: payout_to, amount: vec![payout] }.into(),
                    WasmMsg::Execute { contract_addr: vault, msg: noop, funds: vec![settle] }.into(),
                ],
                Some(bank) => {
                    let send = |to_address: String, coin: Coin| -> StdResult<CosmosMsg> {
                        Ok(WasmMsg::Execute {
                            contract_addr: bank.clone(),
                            msg: to_json_binary(&ExecuteMsg::Send { to_address, amount: vec![coin] })?,
                            funds: vec![],
                        }
                        .into())
                    };
                    vec![
                        send(payout_to, payout)?,
                        send(vault.clone(), settle)?,
                        WasmMsg::Execute { contract_addr: vault, msg: noop, funds: vec![] }.into(),
                    ]
                }
            };
            Ok(Response::new().add_messages(msgs))
        }
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(deps: DepsMut, _: Env, msg: SudoMsg) -> StdResult<Response> {
    match msg {
        SudoMsg::Send { from_address, to_address, amount } => {
            move_coins(deps.storage, &from_address, &to_address, &amount)?;
        }
        SudoMsg::Mint { to_address, amount } => {
            for coin in amount {
                let got = balance(deps.storage, &to_address, &coin.denom)?;
                let total = got
                    .checked_add(coin.amount.u128())
                    .ok_or_else(|| StdError::generic_err("balance overflow"))?;
                set_balance(deps.storage, &to_address, &coin.denom, total);
            }
        }
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::Balance { address, denom } => {
            let amount = Uint128::new(balance(deps.storage, &address, &denom)?);
            to_json_binary(&BalanceResponse { amount: Coin { denom, amount } })
        }
    }
}

#[cfg(test)]
mod tests;
