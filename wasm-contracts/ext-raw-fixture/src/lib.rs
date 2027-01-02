//! Integration fixture for the native module reader. See app/module_kv_test.go.
use nibiru_std::cw::{
    entry_point, to_json_binary, Binary, Deps, DepsMut, Empty, Env, MessageInfo,
    Response, StdError, StdResult,
};
use nibiru_std::ext_raw::{
    BankBalances, BankSupply, ExtKeys, Module, RawRead, SlashingSigningInfos,
    StakingDelegations, StakingValidators,
};
use serde::Deserialize;

#[entry_point]
pub fn instantiate(
    _: DepsMut,
    _: Env,
    _: MessageInfo,
    _: Empty,
) -> StdResult<Response> {
    Ok(Response::new())
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Query {
    Balances {
        addresses: Vec<String>,
        denom: String,
    },
    Mixed {
        account: String,
        operator: String,
        consensus: String,
    },
    Sizes {
        keys: Vec<Binary>,
    },
}

fn value<T>(read: RawRead<T>) -> StdResult<T> {
    match read {
        RawRead::Value(v) => Ok(v),
        RawRead::Missing => Err(StdError::generic_err("missing record")),
        RawRead::DecodeError => Err(StdError::generic_err("invalid record")),
    }
}

#[entry_point]
pub fn query(deps: Deps, _: Env, msg: Query) -> StdResult<Binary> {
    match msg {
        Query::Balances { addresses, denom } => {
            let amounts = deps
                .querier
                .query_ext_raw(BankBalances::new(&addresses, &denom))?;
            to_json_binary(
                &amounts
                    .into_iter()
                    .map(value)
                    .collect::<StdResult<Vec<_>>>()?,
            )
        }
        Query::Mixed {
            account,
            operator,
            consensus,
        } => {
            let (balances, supply, validators, delegations, signers) =
                deps.querier.query_ext_raw((
                    BankBalances::new(&[&account], "unibi"),
                    BankSupply::new(&["unibi"]),
                    StakingValidators::new(&[&operator]),
                    StakingDelegations::new(&[(&account, &operator)]),
                    SlashingSigningInfos::new(&[consensus]),
                ))?;
            to_json_binary(&(
                value(balances.into_iter().next().unwrap())?.to_string(),
                value(supply.into_iter().next().unwrap())?.to_string(),
                value(validators.into_iter().next().unwrap())?.tokens,
                value(delegations.into_iter().next().unwrap())?.shares,
                value(signers.into_iter().next().unwrap())?
                    .missed_blocks_counter
                    .to_string(),
            ))
        }
        Query::Sizes { keys } => {
            let values = deps
                .querier
                .query_ext_raw(ExtKeys::new(Module::Staking, &keys))?;
            to_json_binary(
                &values
                    .into_iter()
                    .map(|v| v.map(|b| b.len()))
                    .collect::<Vec<_>>(),
            )
        }
    }
}
