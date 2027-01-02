//! Answers the two staking queries of the tally from values given at
//! instantiation, for tests that run x-gov on a real VM.

use std::collections::BTreeMap;

use nibiru_std::cw::{
    entry_point, to_json_binary, Binary, Deps, DepsMut, Empty, Env, MessageInfo,
    Response, StdResult,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::Item;

#[cw_serde]
pub struct Validator {
    operator: String,
    tokens: String,
    shares: String,
}

#[cw_serde]
pub struct Validators {
    bonded_tokens: String,
    validators: Vec<Validator>,
}

#[cw_serde]
pub struct Staking {
    validators: Validators,
    /// (operator, shares) pairs by delegator.
    delegations: BTreeMap<String, Vec<(String, String)>>,
}

#[cw_serde]
pub enum QueryMsg {
    TallyValidators {},
    TallyDelegations { delegators: Vec<String> },
}

#[cw_serde]
pub struct Delegations {
    delegations: Vec<Vec<(String, String)>>,
}

const STAKING: Item<Staking> = Item::new("staking");

#[entry_point]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    _info: MessageInfo,
    msg: Staking,
) -> StdResult<Response> {
    STAKING.save(deps.storage, &msg)?;
    Ok(Response::new())
}

#[entry_point]
pub fn execute(
    _deps: DepsMut,
    _env: Env,
    _info: MessageInfo,
    _msg: Empty,
) -> StdResult<Response> {
    Ok(Response::new())
}

#[entry_point]
pub fn query(deps: Deps, _env: Env, msg: QueryMsg) -> StdResult<Binary> {
    let staking = STAKING.load(deps.storage)?;
    match msg {
        QueryMsg::TallyValidators {} => to_json_binary(&staking.validators),
        QueryMsg::TallyDelegations { delegators } => {
            to_json_binary(&Delegations {
                delegations: delegators
                    .iter()
                    .map(|d| staking.delegations.get(d).cloned())
                    .map(Option::unwrap_or_default)
                    .collect(),
            })
        }
    }
}
