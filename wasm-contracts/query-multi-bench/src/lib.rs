//! Query fixture for the Go benchmark. The bench_* routes exist only in its test host.
use cosmwasm_std::{
    entry_point, from_json, to_json_binary, to_json_vec, Binary, Coin,
    ContractResult, Deps, DepsMut, Empty, Env, MessageInfo, QueryRequest,
    Response, StdError, StdResult, SystemResult,
};
use nibiru_std::{
    proto::{cosmos::bank::v1beta1::*, NibiruStargateQuery},
    query_multi, MultiQueryResult,
};
use serde::{Deserialize, Serialize};

mod kv;

#[derive(Deserialize)]
pub struct QueryMsg {
    mode: Mode,
    addresses: Vec<String>,
    denom: String,
    mixed: bool,
    count: usize,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum Mode {
    Bank,
    Stargate,
    Raw,
    Multi,
    Typed,
    KvOne,
    KvBatch,
    KvWide,
    BytesOne,
    BytesBatch,
    BytesWide,
    BytesEcho,
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
enum BenchQuery<'a> {
    BenchRaw {
        path: String,
        data: Binary,
    },
    BenchBalances {
        addresses: &'a [String],
        denom: &'a str,
    },
}

fn custom_query(deps: Deps, custom: BenchQuery) -> StdResult<Binary> {
    match deps
        .querier
        .raw_query(&to_json_vec(&QueryRequest::Custom(custom))?)
    {
        SystemResult::Ok(ContractResult::Ok(value)) => Ok(value),
        SystemResult::Ok(ContractResult::Err(err)) => {
            Err(StdError::generic_err(err))
        }
        SystemResult::Err(err) => Err(StdError::generic_err(err.to_string())),
    }
}

#[entry_point]
pub fn instantiate(
    _: DepsMut,
    _: Env,
    _: MessageInfo,
    _: Empty,
) -> StdResult<Response> {
    Ok(Response::new())
}

fn request(
    address: &str,
    denom: &str,
    supply: bool,
) -> StdResult<QueryRequest<Empty>> {
    if supply {
        QuerySupplyOfRequest {
            denom: denom.into(),
        }
        .into_stargate_query()
    } else {
        QueryBalanceRequest {
            address: address.into(),
            denom: denom.into(),
        }
        .into_stargate_query()
    }
    .map_err(|e| StdError::generic_err(e.to_string()))
}

fn amount(item: &MultiQueryResult, supply: bool) -> StdResult<String> {
    let coin = if supply {
        item.decode::<QuerySupplyOfResponse>()?.amount
    } else {
        item.decode::<QueryBalanceResponse>()?.balance
    };
    coin.map(|c| c.amount)
        .ok_or_else(|| StdError::generic_err("missing coin"))
}

#[derive(Deserialize)]
struct Balance {
    #[serde(alias = "amount")]
    balance: Coin,
}

fn single(
    deps: Deps,
    mode: &Mode,
    address: &str,
    denom: &str,
    supply: bool,
) -> StdResult<String> {
    let coin = match mode {
        Mode::Bank if supply => deps.querier.query_supply(denom)?,
        Mode::Bank => deps.querier.query_balance(address, denom)?,
        Mode::Stargate => {
            deps.querier
                .query::<Balance>(&request(address, denom, supply)?)?
                .balance
        }
        Mode::Raw => {
            let QueryRequest::Stargate { path, data } =
                request(address, denom, supply)?
            else {
                return Err(StdError::generic_err("expected stargate"));
            };
            let raw = custom_query(deps, BenchQuery::BenchRaw { path, data })?;
            return amount(&MultiQueryResult::Data(raw.into()), supply);
        }
        _ => return Err(StdError::generic_err("expected single query mode")),
    };
    Ok(coin.amount.to_string())
}

#[entry_point]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    let QueryMsg {
        mode,
        addresses,
        denom,
        mixed,
        count,
    } = msg;
    if addresses.is_empty()
        || count > 4096
        || (mixed && matches!(mode, Mode::Typed))
    {
        return Err(StdError::generic_err("invalid benchmark input"));
    }
    let width = match mode {
        Mode::KvOne | Mode::BytesOne => 1,
        Mode::KvBatch | Mode::BytesBatch => 256,
        Mode::KvWide | Mode::BytesWide | Mode::BytesEcho => 2048,
        _ => 0,
    };
    if width != 0 {
        if mixed || count != addresses.len() {
            return Err(StdError::generic_err("invalid KV input"));
        }
        return kv::query(mode, addresses, denom, width);
    }
    let mut output = Vec::with_capacity(count);
    for start in (0..count).step_by(256) {
        let end = count.min(start + 256);
        let address = |i: usize| &addresses[i % addresses.len()];
        let supply = |i: usize| mixed && i % 2 == 1;
        match mode {
            Mode::Multi => {
                let batch = (start..end)
                    .map(|i| request(address(i), &denom, supply(i)))
                    .collect::<StdResult<_>>()?;
                let results = query_multi(&deps.querier, batch)?;
                for (i, item) in (start..end).zip(results) {
                    output.push(
                        amount(&item, supply(i))
                            .unwrap_or_else(|_| "error".into()),
                    );
                }
            }
            Mode::Typed => {
                let batch: Vec<_> =
                    (start..end).map(|i| address(i).clone()).collect();
                let response = custom_query(
                    deps,
                    BenchQuery::BenchBalances {
                        addresses: &batch,
                        denom: &denom,
                    },
                )?;
                output.extend(from_json::<Vec<String>>(response)?);
            }
            _ => {
                for i in start..end {
                    output.push(
                        single(deps, &mode, address(i), &denom, supply(i))
                            .unwrap_or_else(|_| "error".into()),
                    );
                }
            }
        }
    }
    to_json_binary(&output)
}

#[cfg(test)]
mod tests {
    use super::*;
    use cosmwasm_std::{
        coins,
        testing::{mock_dependencies, mock_env},
    };

    #[test]
    fn mixed_queries_keep_order_across_chunks() {
        let mut deps = mock_dependencies();
        deps.querier.update_balance("alice", coins(5, "unibi"));
        deps.querier.update_balance("bob", coins(7, "unibi"));
        let msg = QueryMsg {
            mode: Mode::Bank,
            addresses: vec!["alice".into(), "bob".into(), "bob".into()],
            denom: "unibi".into(),
            mixed: true,
            count: 259,
        };
        let result = query(deps.as_ref(), mock_env(), msg).unwrap();
        let amounts: Vec<String> = from_json(result).unwrap();
        assert_eq!(&amounts[252..], ["5", "12", "7", "12", "7", "12", "5"]);
    }

    #[test]
    fn stargate_json_accepts_both_response_fields() {
        for key in ["balance", "amount"] {
            let json =
                format!(r#"{{"{key}":{{"amount":"5","denom":"unibi"}}}}"#);
            assert_eq!(
                from_json::<Balance>(json).unwrap().balance.amount.u128(),
                5
            );
        }
    }
}
