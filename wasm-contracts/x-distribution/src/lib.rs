pub mod decimal;
pub mod msg;
pub mod rewards;
pub mod state;

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    ensure, to_json_binary, Binary, Deps, DepsMut, Env, Event, MessageInfo,
    Order, QuerierWrapper, QueryRequest, Response, StdError, StdResult,
};
use nibiru_std::cw_state::Bound;
use serde::de::DeserializeOwned;

use decimal::{Dec, DecCoins};
use msg::{
    Commission, DelegationReward, DelegationTotalRewardsResponse, ExecuteMsg,
    HostMsg, HostQuery, InstantiateMsg, QueryMsg, Slash, Stake, StakingHook,
    StakingQuery, SudoMsg, ValidatorStake, Vote,
};
use state::{
    add_to_pool, Params, COMMUNITY_POOL, CONFIG, PARAMS, SLASHES, VALIDATORS,
    WITHDRAW_ADDRS,
};

const ACCOUNT_PREFIX: &str = "nibi";
const OPERATOR_PREFIX: &str = "nibivaloper";
const STAKING_ROLE: &str = "x/staking";
const MAX_SLASHES: u32 = 100;

fn decode(prefix: &str, address: &str) -> StdResult<Vec<u8>> {
    let invalid =
        || StdError::generic_err(format!("invalid {prefix} address {address}"));
    let (hrp, words, variant) =
        bech32::decode(address).map_err(|_| invalid())?;
    let bytes = Vec::<u8>::from_base32(&words).map_err(|_| invalid())?;
    ensure!(
        hrp == prefix
            && variant == Variant::Bech32
            && matches!(bytes.len(), 20 | 32)
            && address.bytes().all(|b| !b.is_ascii_uppercase()),
        invalid()
    );
    Ok(bytes)
}

fn encode(prefix: &str, bytes: &[u8]) -> StdResult<String> {
    bech32::encode(prefix, bytes.to_base32(), Variant::Bech32)
        .map_err(|err| StdError::generic_err(err.to_string()))
}

fn account(address: &str) -> StdResult<Vec<u8>> {
    decode(ACCOUNT_PREFIX, address)
}

fn operator(address: &str) -> StdResult<Vec<u8>> {
    decode(OPERATOR_PREFIX, address)
}

pub(crate) fn account_string(bytes: &[u8]) -> StdResult<String> {
    encode(ACCOUNT_PREFIX, bytes)
}

pub(crate) fn operator_string(bytes: &[u8]) -> StdResult<String> {
    encode(OPERATOR_PREFIX, bytes)
}

impl Params {
    fn validate(&self) -> StdResult<()> {
        ensure!(
            !self.community_tax.is_negative()
                && self.community_tax <= Dec::one(),
            StdError::generic_err(
                "community tax should be non-negative and less than one"
            )
        );
        Ok(())
    }
}

/// The address registered for the staking role at this height.
fn staking_contract(querier: &QuerierWrapper<HostQuery>) -> StdResult<String> {
    let role = STAKING_ROLE.to_string();
    querier
        .query::<Option<String>>(&QueryRequest::Custom(HostQuery::XContract {
            role,
        }))?
        .ok_or_else(|| StdError::generic_err("no staking contract"))
}

fn query_staking<T: DeserializeOwned>(
    querier: &QuerierWrapper<HostQuery>,
    query: &StakingQuery,
) -> StdResult<T> {
    querier.query_wasm_smart(staking_contract(querier)?, query)
}

fn delegation_stake(
    querier: &QuerierWrapper<HostQuery>,
    delegator: String,
    validator: String,
) -> StdResult<Stake> {
    let query = StakingQuery::DelegationStake {
        delegator,
        validator,
    };
    query_staking::<Option<Stake>>(querier, &query)?
        .ok_or_else(|| StdError::generic_err("delegation does not exist"))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut<HostQuery>,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> StdResult<Response> {
    reject_funds(&info)?;
    account(&msg.config.authority)?;
    account(&msg.config.module_account)?;
    msg.params.validate()?;
    CONFIG.save(deps.storage, &msg.config)?;
    PARAMS.save(deps.storage, &msg.params)?;
    COMMUNITY_POOL.save(deps.storage, &msg.community_pool)?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut<HostQuery>,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> StdResult<Response<HostMsg>> {
    reject_funds(&info)?;
    let sender = info.sender.into_string();
    let height = env.block.height;
    let storage = deps.storage;
    match msg {
        ExecuteMsg::SetWithdrawAddress { withdraw_address } => {
            let address = account(&withdraw_address)?;
            let blocked = HostQuery::BlockedAddr {
                address: withdraw_address.clone(),
            };
            ensure!(
                !deps.querier.query::<bool>(&QueryRequest::Custom(blocked))?,
                StdError::generic_err(format!(
                    "{withdraw_address} is not allowed to receive external \
                     funds"
                ))
            );
            ensure!(
                PARAMS.load(storage)?.withdraw_addr_enabled,
                StdError::generic_err("set withdraw address disabled")
            );
            let delegator = account(&sender)?;
            WITHDRAW_ADDRS.save(storage, &delegator, &Binary(address))?;
            Ok(Response::new().add_event(
                Event::new("set_withdraw_address")
                    .add_attribute("withdraw_address", withdraw_address),
            ))
        }
        ExecuteMsg::WithdrawDelegatorReward { validator } => {
            let (del, val) = (account(&sender)?, operator(&validator)?);
            let stake = delegation_stake(&deps.querier, sender, validator)?;
            let (coins, response) = rewards::withdraw(
                storage,
                height,
                &del,
                &val,
                &stake,
                Response::new(),
            )?;
            rewards::start_delegation(storage, height, &del, &val, &stake)?;
            Ok(response.set_data(to_json_binary(&coins)?))
        }
        ExecuteMsg::WithdrawValidatorCommission {} => {
            let (coins, response) =
                rewards::withdraw_commission(storage, &account(&sender)?)?;
            Ok(response.set_data(to_json_binary(&coins)?))
        }
        ExecuteMsg::FundCommunityPool { amount } => {
            add_to_pool(storage, &DecCoins::from_coins(&amount)?)?;
            if amount.is_empty() {
                return Ok(Response::new());
            }
            Ok(Response::new().add_message(HostMsg::SendFromCaller {
                from: sender,
                to: CONFIG.load(storage)?.module_account,
                amount,
            }))
        }
        ExecuteMsg::UpdateParams { params } => {
            ensure_authority(storage, &sender)?;
            params.validate()?;
            PARAMS.save(storage, &params)?;
            Ok(Response::new())
        }
        ExecuteMsg::CommunityPoolSpend { recipient, amount } => {
            ensure_authority(storage, &sender)?;
            account(&recipient)?;
            rewards::spend_pool(storage, &DecCoins::from_coins(&amount)?)?;
            if amount.is_empty() {
                return Ok(Response::new());
            }
            // The host refuses recipients that bank blocks.
            Ok(Response::new().add_message(HostMsg::SendFromModule {
                to: recipient,
                amount,
            }))
        }
        ExecuteMsg::StakingHooks { hooks } => {
            ensure!(
                sender == staking_contract(&deps.querier)?,
                StdError::generic_err("only staking can call staking hooks")
            );
            hooks
                .into_iter()
                .try_fold(Response::new(), |response, hook| {
                    run_hook(storage, height, hook, response)
                })
        }
    }
}

fn run_hook(
    storage: &mut dyn nibiru_std::cw::Storage,
    height: u64,
    hook: StakingHook,
    response: Response<HostMsg>,
) -> StdResult<Response<HostMsg>> {
    match hook {
        StakingHook::AfterValidatorCreated { validator } => {
            rewards::create_validator(storage, &operator(&validator)?)?;
        }
        StakingHook::AfterValidatorRemoved { validator } => {
            return rewards::remove_validator(
                storage,
                &operator(&validator)?,
                response,
            );
        }
        StakingHook::BeforeDelegationCreated { validator, tokens } => {
            let validator = operator(&validator)?;
            rewards::advance_period(storage, &validator, tokens.try_into()?)?;
        }
        StakingHook::BeforeDelegationSharesModified {
            delegator,
            validator,
            stake,
        } => {
            let (_, response) = rewards::withdraw(
                storage,
                height,
                &account(&delegator)?,
                &operator(&validator)?,
                &stake,
                response,
            )?;
            return Ok(response);
        }
        StakingHook::AfterDelegationModified {
            delegator,
            validator,
            stake,
        } => rewards::start_delegation(
            storage,
            height,
            &account(&delegator)?,
            &operator(&validator)?,
            &stake,
        )?,
        StakingHook::BeforeValidatorSlashed {
            validator,
            tokens,
            fraction,
        } => rewards::slash(
            storage,
            height,
            &operator(&validator)?,
            tokens.try_into()?,
            fraction,
        )?,
    }
    Ok(response)
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(
    deps: DepsMut<HostQuery>,
    _: Env,
    msg: SudoMsg,
) -> StdResult<Response<HostMsg>> {
    match msg {
        SudoMsg::BeginBlock { fees, votes } => {
            let fees = DecCoins::from_coins(&fees)?;
            let shares = voting_shares(&deps.querier, votes)?;
            rewards::allocate(deps.storage, &fees, shares, Response::new())
        }
        SudoMsg::CommunityPoolFunded { amount } => {
            add_to_pool(deps.storage, &DecCoins::from_coins(&amount)?)?;
            Ok(Response::new())
        }
    }
}

fn voting_shares(
    querier: &QuerierWrapper<HostQuery>,
    votes: Vec<Vote>,
) -> StdResult<Vec<rewards::Share>> {
    if votes.iter().all(|vote| vote.power == 0) {
        return Ok(vec![]);
    }
    let (addresses, powers): (Vec<_>, Vec<_>) = votes
        .into_iter()
        .map(|vote| (vote.address, vote.power))
        .unzip();
    let query = StakingQuery::CommissionsByConsAddr { addresses };
    let commissions: Vec<Option<Commission>> = query_staking(querier, &query)?;
    ensure!(
        commissions.len() == powers.len(),
        StdError::generic_err("staking returned the wrong number of voters")
    );
    commissions
        .into_iter()
        .zip(powers)
        .map(|(commission, power)| {
            let commission = commission.ok_or_else(|| {
                StdError::generic_err("voting validator does not exist")
            })?;
            Ok(rewards::Share {
                validator: operator(&commission.validator)?,
                commission_rate: commission.rate,
                power,
            })
        })
        .collect()
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(
    deps: Deps<HostQuery>,
    env: Env,
    msg: QueryMsg,
) -> StdResult<Binary> {
    let storage = deps.storage;
    let height = env.block.height;
    match msg {
        QueryMsg::Config {} => to_json_binary(&CONFIG.load(storage)?),
        QueryMsg::Params {} => to_json_binary(&PARAMS.load(storage)?),
        QueryMsg::CommunityPool {} => {
            to_json_binary(&COMMUNITY_POOL.load(storage)?)
        }
        QueryMsg::ValidatorRewards { validator } => to_json_binary(
            &VALIDATORS
                .may_load(storage, &operator(&validator)?)?
                .unwrap_or_default(),
        ),
        QueryMsg::WithdrawAddress { delegator } => to_json_binary(
            &rewards::withdraw_address(storage, &account(&delegator)?)?,
        ),
        QueryMsg::DelegationRewards {
            delegator,
            validator,
        } => {
            let (del, val) = (account(&delegator)?, operator(&validator)?);
            let stake = delegation_stake(&deps.querier, delegator, validator)?;
            to_json_binary(&rewards::pending(
                storage, height, &del, &val, &stake,
            )?)
        }
        QueryMsg::DelegationTotalRewards { delegator } => {
            let del = account(&delegator)?;
            let query = StakingQuery::DelegatorStakes { delegator };
            let stakes: Vec<ValidatorStake> =
                query_staking(&deps.querier, &query)?;
            let mut response = DelegationTotalRewardsResponse {
                rewards: Vec::with_capacity(stakes.len()),
                total: DecCoins::default(),
            };
            for ValidatorStake { validator, stake } in stakes {
                let val = operator(&validator)?;
                let reward =
                    rewards::pending(storage, height, &del, &val, &stake)?;
                response.total = response.total.add(&reward)?;
                response
                    .rewards
                    .push(DelegationReward { validator, reward });
            }
            to_json_binary(&response)
        }
        QueryMsg::ValidatorSlashes {
            validator,
            start_after,
            limit,
        } => {
            let limit = limit.unwrap_or(MAX_SLASHES).min(MAX_SLASHES);
            let slashes: Vec<Slash> = SLASHES
                .sub_prefix(&operator(&validator)?)
                .range(
                    storage,
                    start_after.map(Bound::exclusive),
                    None,
                    Order::Ascending,
                )
                .take(limit as usize)
                .map(|entry| {
                    let ((height, period), fraction) = entry?;
                    Ok(Slash {
                        height,
                        period,
                        fraction,
                    })
                })
                .collect::<StdResult<_>>()?;
            to_json_binary(&slashes)
        }
        QueryMsg::Holdings {} => {
            let mut total = COMMUNITY_POOL.load(storage)?;
            for entry in VALIDATORS.range(storage, None, None, Order::Ascending)
            {
                total = total.add(&entry?.1.outstanding)?;
            }
            to_json_binary(&total)
        }
    }
}

fn ensure_authority(
    storage: &dyn nibiru_std::cw::Storage,
    sender: &str,
) -> StdResult<()> {
    let authority = CONFIG.load(storage)?.authority;
    ensure!(
        sender == authority,
        StdError::generic_err(format!(
            "invalid authority; expected {authority}, got {sender}"
        ))
    );
    Ok(())
}

fn reject_funds(info: &MessageInfo) -> StdResult<()> {
    ensure!(
        info.funds.is_empty(),
        StdError::generic_err("distribution does not accept attached funds")
    );
    Ok(())
}

#[cfg(test)]
mod tests;
#[cfg(test)]
mod trace_test;
