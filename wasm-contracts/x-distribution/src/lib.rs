#![doc = include_str!("../README.md")]
pub mod coins;
pub mod msg;
pub mod rewards;
pub mod state;

use nibiru_std::cw::{
    ensure, to_json_binary, Binary, Deps, DepsMut, Env, Event, MessageInfo,
    Order, QuerierWrapper, QueryRequest, Response, StdError, StdResult, Storage,
};
use nibiru_std::cw_state::Bound;
use nibiru_std::legacy_dec::LegacyDec as Dec;
use nibiru_std::xcontract::STAKING_ROLE;
use serde::de::DeserializeOwned;
use x_staking::msg::{Hook, QueryMsg as StakingQuery, ValidatorStake};
use x_staking::types::{AccAddr, Delegation, ValAddr, Validator};

use coins::DecCoins;
use msg::{
    DelegationReward, DelegationTotalRewardsResponse, ExecuteMsg, HostMsg,
    HostQuery, InstantiateMsg, QueryMsg, Slash, SudoMsg, Vote,
};
use state::{
    add_to_pool, Params, COMMUNITY_POOL, CONFIG, PARAMS, SLASHES, VALIDATORS,
    WITHDRAW_ADDRS,
};

const MAX_SLASHES: u32 = 100;

impl Params {
    fn validate(&self) -> StdResult<()> {
        ensure!(
            !self.community_tax.is_negative() && self.community_tax <= Dec::ONE,
            StdError::generic_err(
                "community tax should be non-negative and less than one"
            )
        );
        Ok(())
    }
}

/// The staking contract registered at this height.
struct Staking<'a> {
    querier: QuerierWrapper<'a, HostQuery>,
    address: String,
}

impl<'a> Staking<'a> {
    fn find(querier: QuerierWrapper<'a, HostQuery>) -> StdResult<Self> {
        let role = STAKING_ROLE.to_string();
        let address = querier
            .query::<Option<String>>(&QueryRequest::Custom(
                HostQuery::XContract { role },
            ))?
            .ok_or_else(|| StdError::generic_err("no staking contract"))?;
        Ok(Self { querier, address })
    }

    fn query<T: DeserializeOwned>(&self, msg: &StakingQuery) -> StdResult<T> {
        self.querier.query_wasm_smart(&self.address, msg)
    }

    fn stake(&self, operator: ValAddr) -> StdResult<ValidatorStake> {
        let query = StakingQuery::Validator { operator };
        self.query::<Option<Validator>>(&query)?
            .map(|validator| ValidatorStake::from(&validator))
            .ok_or_else(|| StdError::generic_err("validator does not exist"))
    }

    fn shares(&self, delegator: AccAddr, validator: ValAddr) -> StdResult<Dec> {
        let query = StakingQuery::Delegation {
            delegator,
            validator,
        };
        self.query::<Option<Delegation>>(&query)?
            .map(|delegation| delegation.shares)
            .ok_or_else(|| StdError::generic_err("delegation does not exist"))
    }

    fn delegations(&self, delegator: &AccAddr) -> StdResult<Vec<Delegation>> {
        let mut all: Vec<Delegation> = vec![];
        loop {
            let page: Vec<Delegation> =
                self.query(&StakingQuery::DelegatorDelegations {
                    delegator: delegator.clone(),
                    start_after: all.last().map(|d| d.validator.clone()),
                    limit: None,
                })?;
            if page.is_empty() {
                return Ok(all);
            }
            all.extend(page);
        }
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    _: DepsMut<HostQuery>,
    _: Env,
    info: MessageInfo,
    _: InstantiateMsg,
) -> StdResult<Response> {
    reject_funds(&info)?;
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
    let sender: AccAddr = info.sender.as_str().parse()?;
    let height = env.block.height;
    let storage = deps.storage;
    match msg {
        ExecuteMsg::SetWithdrawAddress { withdraw_address } => {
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
            WITHDRAW_ADDRS.save(
                storage,
                &sender.0,
                &Binary(withdraw_address.0.clone()),
            )?;
            Ok(Response::new().add_event(
                Event::new("set_withdraw_address").add_attribute(
                    "withdraw_address",
                    withdraw_address.to_string(),
                ),
            ))
        }
        ExecuteMsg::WithdrawDelegatorReward { validator } => {
            let staking = Staking::find(deps.querier)?;
            let stake = staking.stake(validator.clone())?;
            let shares = staking.shares(sender.clone(), validator)?;
            let (coins, response) =
                rewards::withdraw(storage, height, &sender, &stake, shares)?;
            rewards::start_delegation(storage, height, &sender, &stake, shares)?;
            Ok(response.set_data(to_json_binary(&coins)?))
        }
        ExecuteMsg::WithdrawValidatorCommission {} => {
            let (coins, response) =
                rewards::withdraw_commission(storage, &sender)?;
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
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(
    deps: DepsMut<HostQuery>,
    env: Env,
    msg: SudoMsg,
) -> StdResult<Response<HostMsg>> {
    match msg {
        SudoMsg::BeginBlock { fees, votes } => {
            let fees = DecCoins::from_coins(&fees)?;
            let shares = voting_shares(deps.querier, votes)?;
            rewards::allocate(deps.storage, &fees, shares)
        }
        SudoMsg::Hooks { hooks } => {
            let mut all = Response::new();
            for hook in hooks {
                let one = run_hook(deps.storage, env.block.height, hook)?;
                all = all.add_submessages(one.messages).add_events(one.events);
            }
            Ok(all)
        }
        SudoMsg::CommunityPoolFunded { amount } => {
            add_to_pool(deps.storage, &DecCoins::from_coins(&amount)?)?;
            Ok(Response::new())
        }
    }
}

fn run_hook(
    storage: &mut dyn Storage,
    height: u64,
    hook: Hook,
) -> StdResult<Response<HostMsg>> {
    match hook {
        Hook::AfterValidatorCreated { validator, .. } => {
            rewards::create_validator(storage, &validator.0)?;
        }
        Hook::AfterValidatorRemoved { validator, .. } => {
            return rewards::remove_validator(storage, &validator);
        }
        Hook::AfterValidatorBonded { .. } => {}
        Hook::BeforeDelegationCreated { validator, .. } => {
            let operator = &validator.operator.0;
            rewards::advance_period(storage, operator, validator.tokens)?;
        }
        Hook::BeforeDelegationSharesModified {
            delegator,
            validator,
            shares,
        } => {
            let (_, response) = rewards::withdraw(
                storage, height, &delegator, &validator, shares,
            )?;
            return Ok(response);
        }
        Hook::AfterDelegationModified {
            delegator,
            validator,
            shares,
        } => rewards::start_delegation(
            storage, height, &delegator, &validator, shares,
        )?,
        Hook::BeforeValidatorSlashed {
            validator,
            fraction,
        } => rewards::slash(storage, height, &validator, fraction)?,
    }
    Ok(Response::new())
}

fn voting_shares(
    querier: QuerierWrapper<HostQuery>,
    votes: Vec<Vote>,
) -> StdResult<Vec<rewards::Share>> {
    if votes.iter().all(|vote| vote.power == 0) {
        return Ok(vec![]);
    }
    let (cons_addrs, powers): (Vec<_>, Vec<_>) = votes
        .into_iter()
        .map(|vote| (vote.validator, vote.power))
        .unzip();
    let query = StakingQuery::ValidatorsByConsAddr { cons_addrs };
    let validators: Vec<Option<Validator>> =
        Staking::find(querier)?.query(&query)?;
    ensure!(
        validators.len() == powers.len(),
        StdError::generic_err("staking returned the wrong number of voters")
    );
    validators
        .into_iter()
        .zip(powers)
        .map(|(validator, power)| {
            let validator = validator.ok_or_else(|| {
                StdError::generic_err("voting validator does not exist")
            })?;
            Ok(rewards::Share {
                validator: validator.operator,
                commission_rate: validator.commission.commission_rates.rate,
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
                .may_load(storage, &validator.0)?
                .unwrap_or_default(),
        ),
        QueryMsg::WithdrawAddress { delegator } => {
            to_json_binary(&rewards::withdraw_address(storage, &delegator)?)
        }
        QueryMsg::DelegationRewards {
            delegator,
            validator,
        } => {
            let staking = Staking::find(deps.querier)?;
            let stake = staking.stake(validator.clone())?;
            let shares = staking.shares(delegator.clone(), validator)?;
            to_json_binary(&rewards::pending(
                storage, height, &delegator, &stake, shares,
            )?)
        }
        QueryMsg::DelegationTotalRewards { delegator } => {
            let staking = Staking::find(deps.querier)?;
            let mut response = DelegationTotalRewardsResponse {
                rewards: vec![],
                total: DecCoins::default(),
            };
            for delegation in staking.delegations(&delegator)? {
                let stake = staking.stake(delegation.validator.clone())?;
                let reward = rewards::pending(
                    storage,
                    height,
                    &delegator,
                    &stake,
                    delegation.shares,
                )?;
                response.total = response.total.add(&reward)?;
                response.rewards.push(DelegationReward {
                    validator: delegation.validator,
                    reward,
                });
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
                .sub_prefix(&validator.0)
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

fn ensure_authority(storage: &dyn Storage, sender: &AccAddr) -> StdResult<()> {
    let authority = CONFIG.load(storage)?.authority;
    ensure!(
        *sender == authority,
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
