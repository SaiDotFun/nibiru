use nibiru_std::cw::{
    to_json_binary, Binary, DenomMetadata, DenomUnit, Deps, Env, Uint256,
};
use nibiru_std::proto::cosmos::bank::v1beta1::Metadata as ProtoMetadata;
use prost::Message;

use crate::error::{ContractError, Result};
use crate::msg::{Coin, Holder, QueryMsg, WeiRemainder};
use crate::state::{self, Account, NET_WEI, NIBI, POLICY, WEI_PER_UNIBI};

const DEFAULT_LIMIT: u32 = 100;

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> Result<Binary> {
    let store = deps.storage;
    let size = |limit: Option<u32>| limit.unwrap_or(DEFAULT_LIMIT);
    let account = |address: Option<String>| {
        address.map(|address| Account::parse(&address)).transpose()
    };
    let answer = match msg {
        QueryMsg::Balance { address, denom } => {
            state::check_denom(&denom)?;
            let account = Account::parse(&address)?;
            let amount = state::balance(store, &account, &denom)?;
            to_json_binary(&Coin { denom, amount })
        }
        QueryMsg::Balances {
            address,
            start_after,
            limit,
        } => {
            let account = Account::parse(&address)?;
            let coins =
                state::balances(store, &account, start_after, size(limit))?;
            to_json_binary(&coins)
        }
        QueryMsg::WeiBalance { address } => {
            let account = Account::parse(&address)?;
            let total = state::balance(store, &account, NIBI)?
                .checked_mul(Uint256::from(WEI_PER_UNIBI))?
                .checked_add(state::wei(store, &account)?)?;
            to_json_binary(&total)
        }
        QueryMsg::WeiRemainders { start_after, limit } => {
            let after = account(start_after)?;
            let remainders: Vec<_> =
                state::wei_remainders(store, after, size(limit))?
                    .into_iter()
                    .map(|(address, wei)| WeiRemainder { address, wei })
                    .collect();
            to_json_binary(&remainders)
        }
        QueryMsg::NetWei {} => {
            to_json_binary(&NET_WEI.may_load(store)?.unwrap_or_default())
        }
        QueryMsg::Supply { denom } => {
            state::check_denom(&denom)?;
            let amount = state::supply(store, &denom)?;
            to_json_binary(&Coin { denom, amount })
        }
        QueryMsg::TotalSupply { start_after, limit } => to_json_binary(
            &state::total_supply(store, start_after, size(limit))?,
        ),
        QueryMsg::Metadata { denom } => {
            let record = store.get(&state::metadata_key(&denom));
            to_json_binary(&record.map(|r| metadata(&r)).transpose()?)
        }
        QueryMsg::AllMetadata { start_after, limit } => {
            let records =
                state::metadata_records(store, start_after, size(limit))
                    .iter()
                    .map(|record| metadata(record))
                    .collect::<Result<Vec<_>>>()?;
            to_json_binary(&records)
        }
        QueryMsg::Holders {
            denom,
            start_after,
            limit,
        } => {
            state::check_denom(&denom)?;
            let after = account(start_after)?;
            let holders = state::holders(store, &denom, after, size(limit))?
                .into_iter()
                .map(|account| {
                    let amount = state::balance(store, &account, &denom)?;
                    Ok(Holder {
                        address: account.as_str().to_string(),
                        balance: Coin {
                            denom: denom.clone(),
                            amount,
                        },
                    })
                })
                .collect::<Result<Vec<_>>>()?;
            to_json_binary(&holders)
        }
        QueryMsg::Policy {} => to_json_binary(&POLICY.load(store)?),
        QueryMsg::Minter { name } => {
            to_json_binary(&state::minter(store, &name)?)
        }
    };
    Ok(answer?)
}

fn metadata(record: &[u8]) -> Result<DenomMetadata> {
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
