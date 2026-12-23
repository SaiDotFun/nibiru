use nibiru_std::cw::{
    to_json_binary, Binary, CosmosMsg, Deps, DepsMut, Env, MessageInfo, Order,
    Response, StdError, StdResult, Storage,
};
#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;

use crate::ctx::Ctx;
use crate::error::{ContractError, ContractResult};
use crate::msg::{
    CompletionResponse, ExecuteMsg, HostMsg, InstantiateMsg, QueryMsg,
    SlashResponse, SudoMsg,
};
use crate::state::{self, key};
use crate::types::{AccAddr, ConsAddr, Record, ValAddr, Validator};
use crate::{delegation, slash, types, validator};

const MAX_PAGE: u32 = 100;

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> ContractResult<Response> {
    reject_funds(&info)?;
    msg.params.validate()?;
    state::set_params(deps.storage, &msg.params);
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> ContractResult<Response<HostMsg>> {
    reject_funds(&info)?;
    let sender: AccAddr = info.sender.as_str().parse()?;
    let params = state::params(deps.storage)?;
    let mut ctx = Ctx::new(deps.storage, &env, params.bond_denom.clone());
    let mut data = None;
    match msg {
        ExecuteMsg::CreateValidator {
            description,
            commission,
            min_self_delegation,
            pubkey,
            value,
        } => validator::create(
            &mut ctx,
            &params,
            ValAddr(sender.0),
            pubkey.as_slice().try_into().map_err(|_| {
                StdError::generic_err("ed25519 keys have 32 bytes")
            })?,
            description,
            commission,
            min_self_delegation,
            value,
        )?,
        ExecuteMsg::EditValidator {
            description,
            commission_rate,
            min_self_delegation,
        } => validator::edit(
            &mut ctx,
            &params,
            ValAddr(sender.0),
            description,
            commission_rate,
            min_self_delegation,
        )?,
        ExecuteMsg::Delegate { validator, amount } => {
            delegation::msg_delegate(&mut ctx, sender, validator, amount)?
        }
        ExecuteMsg::BeginRedelegate {
            validator_src,
            validator_dst,
            amount,
        } => {
            let completion_time = delegation::begin_redelegate(
                &mut ctx,
                &params,
                sender,
                validator_src,
                validator_dst,
                amount,
            )?;
            data = Some(to_json_binary(&CompletionResponse { completion_time })?);
        }
        ExecuteMsg::Undelegate { validator, amount } => {
            let completion_time = Some(delegation::undelegate(
                &mut ctx, &params, sender, validator, amount,
            )?);
            data = Some(to_json_binary(&CompletionResponse { completion_time })?);
        }
        ExecuteMsg::CancelUnbondingDelegation {
            validator,
            amount,
            creation_height,
        } => delegation::cancel_unbonding(
            &mut ctx,
            sender,
            validator,
            amount,
            creation_height,
        )?,
    }
    Ok(respond(ctx, data))
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn sudo(
    deps: DepsMut,
    env: Env,
    msg: SudoMsg,
) -> ContractResult<Response<HostMsg>> {
    let params = state::params(deps.storage)?;
    let mut ctx = Ctx::new(deps.storage, &env, params.bond_denom);
    let mut data = None;
    match msg {
        SudoMsg::UpdateParams(params) => {
            params.validate()?;
            state::set_params(ctx.storage, &params);
        }
        SudoMsg::Slash {
            cons_addr,
            infraction_height,
            power,
            slash_factor,
        } => {
            let burned = slash::slash(
                &mut ctx,
                &cons_addr,
                infraction_height,
                power,
                slash_factor,
            )?;
            data = Some(to_json_binary(&SlashResponse { burned })?);
        }
        SudoMsg::Jail { cons_addr } => {
            let mut found = by_cons_addr(ctx.storage, &cons_addr)?;
            validator::jail(&mut ctx, &mut found)?;
        }
        SudoMsg::Unjail { cons_addr } => {
            let mut found = by_cons_addr(ctx.storage, &cons_addr)?;
            validator::unjail(&mut ctx, &mut found)?;
        }
    }
    Ok(respond(ctx, data))
}

fn by_cons_addr(
    storage: &dyn Storage,
    cons_addr: &ConsAddr,
) -> ContractResult<Validator> {
    state::validator_by_cons_addr(storage, cons_addr)?
        .ok_or(ContractError::NoValidatorFound)
}

fn respond(ctx: Ctx, data: Option<Binary>) -> Response<HostMsg> {
    let mut response = Response::new();
    response.data = data;
    if ctx.effects.is_empty() {
        return response;
    }
    response.add_message(CosmosMsg::Custom(HostMsg {
        staking: ctx.effects,
    }))
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    let storage = deps.storage;
    match msg {
        QueryMsg::Params {} => to_json_binary(&state::params(storage)?),
        QueryMsg::Validator { operator } => {
            to_json_binary(&state::validator(storage, &operator)?)
        }
        QueryMsg::ValidatorByConsAddr { cons_addr } => {
            to_json_binary(&state::validator_by_cons_addr(storage, &cons_addr)?)
        }
        QueryMsg::LastValidators {} => to_json_binary(
            &state::scan(storage, &[key::LAST_VALIDATOR_POWER])
                .map(|(key, _)| {
                    let operator = key::addresses(&key)?.swap_remove(0);
                    state::must_validator(storage, &ValAddr(operator))
                })
                .collect::<StdResult<Vec<_>>>()?,
        ),
        QueryMsg::Delegation {
            delegator,
            validator,
        } => to_json_binary(&state::delegation(
            storage, &delegator, &validator,
        )?),
        QueryMsg::DelegatorDelegations {
            delegator,
            start_after,
            limit,
        } => {
            let prefix = key::of(key::DELEGATION, &[&delegator.0]);
            let start = match start_after {
                // The next key after the last one the caller saw.
                Some(last) => [
                    key::of(key::DELEGATION, &[&delegator.0, &last.0]),
                    vec![0],
                ]
                .concat(),
                None => prefix.clone(),
            };
            let end = state::prefix_end(&prefix);
            to_json_binary(
                &storage
                    .range(Some(&start), Some(&end), Order::Ascending)
                    .take(limit.unwrap_or(MAX_PAGE).min(MAX_PAGE) as usize)
                    .map(|(_, value)| types::Delegation::decode(&value))
                    .collect::<StdResult<Vec<_>>>()?,
            )
        }
    }
}

fn reject_funds(info: &MessageInfo) -> ContractResult<()> {
    if !info.funds.is_empty() {
        return Err(StdError::generic_err("staking does not accept funds").into());
    }
    Ok(())
}

#[cfg(test)]
#[path = "contract_test.rs"]
mod tests;
