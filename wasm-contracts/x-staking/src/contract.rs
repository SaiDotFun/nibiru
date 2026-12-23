use nibiru_std::cw::{
    to_json_binary, Binary, CosmosMsg, Deps, DepsMut, Env, MessageInfo, Order,
    QueryRequest, Response, StdError, StdResult, Storage, Uint128,
};
use prost::Message;
#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;

use crate::ctx::Ctx;
use crate::error::{ContractError, ContractResult};
use crate::msg::{
    CompletionResponse, ConsensusStatus, ExecuteMsg, HostMsg, HostQuery,
    InstantiateMsg, QueryMsg, SudoMsg, TallyDelegations, TallyValidator,
    TallyValidators, UnjailInfo, SLASHING_ROLE,
};
use crate::state::{self, key};
use crate::types::{AccAddr, ConsAddr, Record, ValAddr, Validator};
use crate::{delegation, slash, types, validator, valset};

const MAX_PAGE: u32 = 100;

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn instantiate(
    deps: DepsMut<HostQuery>,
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
    deps: DepsMut<HostQuery>,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> ContractResult<Response<HostMsg>> {
    reject_funds(&info)?;
    if matches!(msg, ExecuteMsg::Slash { .. } | ExecuteMsg::Unjail { .. }) {
        let slashing: Option<String> =
            deps.querier.query(&QueryRequest::Custom(HostQuery::XContract {
                role: SLASHING_ROLE.to_string(),
            }))?;
        if slashing.as_deref() != Some(info.sender.as_str()) {
            return Err(StdError::generic_err(
                "only the x/slashing contract can slash and unjail",
            )
            .into());
        }
    }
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
        ExecuteMsg::Slash {
            consensus_address,
            infraction_height,
            power,
            fraction,
            jail,
        } => {
            let cons_addr = ConsAddr(consensus_address.into());
            let burned = slash::slash(
                &mut ctx,
                &cons_addr,
                infraction_height.i64(),
                power.i64(),
                fraction,
            )?;
            // Slashing never removes the validator itself.
            let found =
                state::validator_by_cons_addr(ctx.storage, &cons_addr)?;
            if let (true, Some(mut found)) = (jail, found) {
                validator::jail(&mut ctx, &mut found)?;
            }
            data = Some(to_json_binary(&burned)?);
        }
        ExecuteMsg::Unjail { consensus_address } => {
            let mut found = state::validator_by_cons_addr(
                ctx.storage,
                &ConsAddr(consensus_address.into()),
            )?
            .ok_or(ContractError::NoValidatorFound)?;
            validator::unjail(&mut ctx, &mut found)?;
        }
    }
    Ok(respond(ctx, data))
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn sudo(
    deps: DepsMut<HostQuery>,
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
        SudoMsg::EndBlock {} => {
            let updates = valset::end_block(&mut ctx)?;
            data = Some(updates.encode_to_vec().into());
        }
    }
    Ok(respond(ctx, data))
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
pub fn query(deps: Deps<HostQuery>, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    let storage = deps.storage;
    match msg {
        QueryMsg::Params {} => to_json_binary(&state::params(storage)?),
        QueryMsg::Validator { operator } => {
            to_json_binary(&state::validator(storage, &operator)?)
        }
        QueryMsg::ValidatorsByConsAddr { cons_addrs } => to_json_binary(
            &cons_addrs
                .iter()
                .map(|addr| state::validator_by_cons_addr(storage, addr))
                .collect::<StdResult<Vec<_>>>()?,
        ),
        QueryMsg::ConsensusStatus { addresses } => to_json_binary(
            &addresses
                .into_iter()
                .map(|addr| {
                    let found = state::validator_by_cons_addr(
                        storage,
                        &ConsAddr(addr.into()),
                    )?;
                    Ok(found.map_or_else(ConsensusStatus::default, |v| {
                        ConsensusStatus {
                            found: true,
                            jailed: v.jailed,
                            unbonded: v.is_unbonded(),
                        }
                    }))
                })
                .collect::<StdResult<Vec<_>>>()?,
        ),
        QueryMsg::UnjailInfo { operator } => {
            to_json_binary(&unjail_info(storage, operator)?)
        }
        QueryMsg::TallyValidators {} => {
            to_json_binary(&tally_validators(storage)?)
        }
        QueryMsg::TallyDelegations { delegators } => {
            let delegations = delegators
                .iter()
                .map(|delegator| {
                    let prefix = key::of(key::DELEGATION, &[&delegator.0]);
                    state::scan(storage, &prefix)
                        .map(|(_, value)| {
                            let d = types::Delegation::decode(&value)?;
                            Ok((d.validator, d.shares))
                        })
                        .collect()
                })
                .collect::<StdResult<_>>()?;
            to_json_binary(&TallyDelegations { delegations })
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

fn unjail_info(
    storage: &dyn Storage,
    account: AccAddr,
) -> StdResult<Option<UnjailInfo>> {
    let operator = ValAddr(account.0.clone());
    let Some(validator) = state::validator(storage, &operator)? else {
        return Ok(None);
    };
    let self_delegation = state::delegation(storage, &account, &operator)?
        .map(|d| -> StdResult<Uint128> {
            let tokens = validator.tokens_from_shares(d.shares)?;
            Ok(tokens.truncate_int()?.try_into()?)
        })
        .transpose()?;
    Ok(Some(UnjailInfo {
        consensus_address: validator.cons_addr().0.into(),
        jailed: validator.jailed,
        min_self_delegation: validator.min_self_delegation,
        self_delegation,
    }))
}

fn tally_validators(storage: &dyn Storage) -> StdResult<TallyValidators> {
    let mut bonded_tokens = Uint128::zero();
    for (_, value) in state::scan(storage, &[key::VALIDATOR]) {
        let validator = Validator::decode(&value)?;
        if validator.is_bonded() {
            bonded_tokens = bonded_tokens.checked_add(validator.tokens)?;
        }
    }
    let max = state::params(storage)?.max_validators as usize;
    let prefix = [key::VALIDATOR_BY_POWER];
    let mut validators = vec![];
    for (_, operator) in storage.range(
        Some(&prefix),
        Some(&state::prefix_end(&prefix)),
        Order::Descending,
    ) {
        if validators.len() == max {
            break;
        }
        let validator = state::must_validator(storage, &ValAddr(operator))?;
        if validator.is_bonded() {
            validators.push(TallyValidator {
                operator: validator.operator,
                tokens: validator.tokens,
                shares: validator.delegator_shares,
            });
        }
    }
    Ok(TallyValidators {
        bonded_tokens,
        validators,
    })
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
