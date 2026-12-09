#[cfg(not(feature = "library"))]
use cosmwasm_std::entry_point;
use cosmwasm_std::{
    to_json_binary, BankMsg, Binary, Coin, CosmosMsg, Deps, DepsMut, Env, Event,
    MessageInfo, Response, StdError, StdResult, Storage, Timestamp, Uint128,
};
use cw20::Denom;
use std::cmp::min;

use serde_json::to_string;

use crate::errors::ContractError;
use crate::migration::{V1Schedule, LEGACY_SCHEDULES};
use crate::msg::{
    from_vesting_to_query_output, DeregisterUserResponse, ExecuteMsg,
    InstantiateMsg, NativeDenom, QueryMsg, RewardUserRequest,
    RewardUserResponse, VestingAccountResponse, VestingData, VestingSchedule,
    VestingScheduleQueryOutput,
};
use crate::state::{
    VestingAccount, Whitelist, DENOM, UNALLOCATED_AMOUNT, VESTING_ACCOUNTS,
    WHITELIST,
};

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> StdResult<Response> {
    // Funds validation
    if info.funds.len() != 1 {
        return Err(StdError::generic_err(
            "must deposit exactly one type of token",
        ));
    }
    if info.funds[0].amount.is_zero() {
        return Err(StdError::generic_err("must deposit some token"));
    }
    // Managers validation
    if msg.managers.is_empty() {
        return Err(StdError::generic_err("managers cannot be empty"));
    }

    deps.api.addr_validate(&msg.admin)?;
    for manager in msg.managers.iter() {
        deps.api.addr_validate(manager)?;
    }

    let unallocated_amount = info.funds[0].amount;
    let denom = &info.funds[0].denom;

    UNALLOCATED_AMOUNT.save(deps.storage, &unallocated_amount)?;
    DENOM.save(deps.storage, denom)?;
    WHITELIST.save(
        deps.storage,
        &Whitelist {
            members: msg.managers.into_iter().collect(),
            admin: msg.admin,
        },
    )?;

    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response, ContractError> {
    match msg {
        ExecuteMsg::RewardUsers {
            rewards,
            vesting_schedule,
        } => reward_users(deps, env, info, rewards, vesting_schedule),
        ExecuteMsg::DeregisterVestingAccounts { addresses } => {
            deregister_vesting_accounts(deps, env, info, addresses)
        }
        ExecuteMsg::Claim { denoms, recipient } => {
            claim(deps, env, info, denoms, recipient)
        }
        ExecuteMsg::Withdraw { amount } => withdraw(deps, env, info, amount),
    }
}

/// Allow the contract owner to withdraw the funds of the campaign
///
/// Ensures the requested amount is less than or equal to the unallocated amount
pub fn withdraw(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    amount: Uint128,
) -> Result<Response, ContractError> {
    let whitelist = WHITELIST.load(deps.storage)?;
    let mut unallocated_amount = UNALLOCATED_AMOUNT.load(deps.storage)?;
    let denom = DENOM.load(deps.storage)?;

    if !whitelist.is_admin(&info.sender) {
        return Err(StdError::generic_err("Unauthorized").into());
    }
    let recipient = info.sender.as_str();

    let amount_max = min(amount, unallocated_amount);
    if amount_max.is_zero() {
        return Err(StdError::generic_err("Nothing to withdraw").into());
    }

    unallocated_amount -= amount_max;
    UNALLOCATED_AMOUNT.save(deps.storage, &unallocated_amount)?;

    Ok(Response::new()
        .add_messages(vec![build_send_msg(&denom, amount_max, recipient)])
        .add_attribute("action", "withdraw")
        .add_attribute("recipient", recipient)
        .add_attribute("amount", amount_max.to_string())
        .add_attribute("unallocated_amount", unallocated_amount.to_string()))
}

fn reward_users(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    rewards: Vec<RewardUserRequest>,
    vesting_schedule: VestingSchedule,
) -> Result<Response, ContractError> {
    let mut res = vec![];

    let whitelist = WHITELIST.load(deps.storage)?;
    if !(whitelist.is_member(&info.sender) || whitelist.is_admin(&info.sender)) {
        return Err(StdError::generic_err(format!(
            "Sender {} is unauthorized to reward users.",
            info.sender
        ))
        .into());
    }

    let unallocated_amount = UNALLOCATED_AMOUNT.load(deps.storage)?;

    let total_requested: Uint128 =
        rewards.iter().map(|req| req.vesting_amount).sum();
    if total_requested > unallocated_amount {
        return Err(StdError::generic_err(format!(
            "Insufficient funds for all rewards. Contract has {} available but trying to allocate {}",
            unallocated_amount, total_requested
        ))
        .into());
    }
    vesting_schedule.validate()?;

    let mut events = vec![];
    for req in rewards {
        // validate amounts and cliff details if there's one
        req.validate()?;

        let result = register_vesting_account(
            deps.storage,
            &req.user_address,
            req.vesting_amount,
            req.cliff_amount,
            &vesting_schedule,
        );

        match result {
            Ok(event) => {
                events.push(event);
                res.push(RewardUserResponse {
                    user_address: req.user_address,
                    success: true,
                    error_msg: "".to_string(),
                });
            }
            Err(error) => {
                res.push(RewardUserResponse {
                    user_address: req.user_address,
                    success: false,
                    error_msg: format!(
                        "Failed to register vesting account: {}",
                        error
                    ),
                });
            }
        }
    }

    UNALLOCATED_AMOUNT
        .save(deps.storage, &(unallocated_amount - total_requested))?;

    Ok(Response::new()
        .add_events(events)
        .add_attribute("method", "reward_users")
        .set_data(to_json_binary(&res).unwrap()))
}

fn register_vesting_account(
    storage: &mut dyn Storage,
    address: &str,
    vesting_amount: Uint128,
    cliff_amount: Uint128,
    vesting_schedule: &VestingSchedule,
) -> Result<Event, ContractError> {
    // vesting_account existence check
    if VESTING_ACCOUNTS.has(storage, address) {
        return Err(StdError::generic_err(format!(
            "User {} already has a vesting account",
            address
        ))
        .into());
    }
    vesting_schedule.validate()?;

    VESTING_ACCOUNTS.save(
        storage,
        address,
        &VestingAccount {
            address: address.to_string(),
            vesting_amount,
            cliff_amount,
            vesting_schedule: vesting_schedule.clone(),
            claimed_amount: Uint128::zero(),
        },
    )?;

    Ok(Event::new("register_vesting_account").add_attributes([
        ("action", "register_vesting_account"),
        ("address", address),
        ("vesting_amount", &vesting_amount.to_string()),
    ]))
}

fn deregister_vesting_accounts(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    addresses: Vec<String>,
) -> Result<Response, ContractError> {
    let whitelist = WHITELIST.load(deps.storage)?;
    if !(whitelist.is_member(&info.sender) || whitelist.is_admin(&info.sender)) {
        return Err(StdError::generic_err(format!(
            "Sender {} is not authorized to deregister vesting accounts.",
            info.sender
        ))
        .into());
    }

    let mut res = vec![];
    let mut events = vec![];
    let mut messages: Vec<CosmosMsg> = vec![];

    for address in addresses {
        let result = deregister_vesting_account(
            deps.storage,
            env.block.time,
            &address,
            &whitelist.admin,
            &mut messages,
        );

        match result {
            Ok(event) => {
                events.push(event);
                res.push(DeregisterUserResponse {
                    user_address: address,
                    success: true,
                    error_msg: "".to_string(),
                });
            }
            Err(error) => {
                res.push(DeregisterUserResponse {
                    user_address: address,
                    success: false,
                    error_msg: format!(
                        "Failed to deregister vesting account: {}",
                        error
                    ),
                });
            }
        }
    }

    Ok(Response::new()
        .add_messages(messages)
        .add_events(events)
        .add_attribute("action", "deregister_vesting_accounts")
        .set_data(to_json_binary(&res).unwrap()))
}

fn deregister_vesting_account(
    storage: &mut dyn Storage,
    timestamp: Timestamp,
    address: &str,
    admin_address: &str,
    messages: &mut Vec<CosmosMsg>,
) -> Result<Event, ContractError> {
    if LEGACY_SCHEDULES.has(storage, address) {
        return Err(StdError::generic_err(
            "V1 vesting position cannot be deregistered",
        )
        .into());
    }
    let account = VESTING_ACCOUNTS.may_load(storage, address)?;
    let denom = DENOM.load(storage)?;

    if account.is_none() {
        return Err(StdError::generic_err(format!(
            "User {} does not have a vesting account.",
            address,
        ))
        .into());
    }
    let account = account.unwrap();

    // remove vesting account
    VESTING_ACCOUNTS.remove(storage, address);

    let vested_amount = account.vested_amount(timestamp)?;
    let left_vesting_amount =
        account.vesting_amount.checked_sub(vested_amount)?;

    let recoverable_amount = account.vesting_amount - account.claimed_amount;
    // transfer all that's unclaimed to the admin

    send_if_amount_is_not_zero(
        messages,
        recoverable_amount,
        &denom,
        admin_address,
    )?;

    Ok(Event::new("deregister_vesting_account").add_attributes([
        ("action", "deregister_vesting_account"),
        ("address", address),
        ("vesting_amount", &account.vesting_amount.to_string()),
        ("vested_amount", &vested_amount.to_string()),
        ("left_vesting_amount", &left_vesting_amount.to_string()),
        ("claimed_amount", &account.claimed_amount.to_string()),
        ("recoverable_amount", &recoverable_amount.to_string()),
    ]))
}

///
/// creates a send message if the amount to send is not zero
///
fn send_if_amount_is_not_zero(
    messages: &mut Vec<CosmosMsg>,
    amount: Uint128,
    denom: &str,
    recipient: &str,
) -> Result<(), ContractError> {
    if !amount.is_zero() {
        messages.push(build_send_msg(denom, amount, recipient));
    }

    Ok(())
}

fn claim(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    legacy_denoms: Option<Vec<NativeDenom>>,
    payout: Option<String>,
) -> Result<Response, ContractError> {
    let recipient = info.sender.as_str();
    let denom = DENOM.load(deps.storage)?;
    let legacy = LEGACY_SCHEDULES.has(deps.storage, recipient);
    let mut response = Response::new()
        .add_attribute("action", "claim")
        .add_attribute("address", recipient);
    let payout = match (legacy, legacy_denoms, payout) {
        (true, Some(denoms), payout) => {
            if denoms.is_empty() {
                return Ok(response);
            }
            if !matches!(denoms.as_slice(), [NativeDenom::Native(requested)] if requested == &denom)
            {
                return Err(StdError::generic_err(
                    "claim requires the migrated native denomination",
                )
                .into());
            }
            payout
                .map(|address| deps.api.addr_validate(&address))
                .transpose()?
        }
        (_, None, None) => None,
        _ => {
            return Err(StdError::generic_err(
                "legacy claim arguments require a migrated V1 position",
            )
            .into())
        }
    };

    // vesting_account existence check
    let account = VESTING_ACCOUNTS.may_load(deps.storage, recipient)?;
    if account.is_none() {
        return Err(StdError::generic_err(format!(
            "vesting entry is not found for denom {}",
            to_string(&denom).unwrap(),
        ))
        .into());
    }

    let mut account = account.unwrap();
    let vested_amount = account.vested_amount(env.block.time)?;
    let claimed_amount = account.claimed_amount;

    let claimable_amount = vested_amount.checked_sub(claimed_amount)?;
    if claimable_amount.is_zero() {
        if legacy {
            return Ok(response);
        }
        return Err(StdError::generic_err("nothing left to claim").into());
    }

    if legacy {
        let denom_json = to_string(&NativeDenom::Native(denom.clone()))
            .map_err(|err| {
                StdError::serialize_err("native denomination", err)
            })?;
        response = response.add_attribute("vesting_denom", denom_json);
    }
    account.claimed_amount = vested_amount;
    if account.claimed_amount == account.vesting_amount {
        VESTING_ACCOUNTS.remove(deps.storage, recipient);
        LEGACY_SCHEDULES.remove(deps.storage, recipient);
    } else {
        VESTING_ACCOUNTS.save(deps.storage, recipient, &account)?;
    }

    Ok(response
        .add_message(build_send_msg(
            &denom,
            claimable_amount,
            payout
                .as_ref()
                .map_or(recipient, |address| address.as_str()),
        ))
        .add_attribute("vesting_amount", account.vesting_amount.to_string())
        .add_attribute("vested_amount", vested_amount.to_string())
        .add_attribute("claim_amount", claimable_amount.to_string()))
}

fn build_send_msg(denom: &str, amount: Uint128, to: &str) -> CosmosMsg {
    BankMsg::Send {
        to_address: to.to_string(),
        amount: vec![Coin {
            denom: denom.to_string(),
            amount,
        }],
    }
    .into()
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn query(deps: Deps, env: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::VestingAccount {
            address,
            start_after,
            limit,
        } => {
            let legacy = LEGACY_SCHEDULES.has(deps.storage, &address);
            let mut response = vesting_account(deps, &env, address)?;
            if legacy {
                // Legacy cursor keys put all CW20 denoms before native denoms.
                if limit == Some(0) {
                    response.vestings.clear();
                } else if let Some(Denom::Native(boundary)) = start_after {
                    response.vestings.retain(|row| {
                        let NativeDenom::Native(denom) = &row.vesting_denom;
                        denom > &boundary
                    });
                }
            }
            to_json_binary(&response)
        }
        QueryMsg::VestingAccounts { address } => {
            to_json_binary(&vesting_accounts(deps, &env, address)?)
        }
    }
}

// query multiple vesting accounts, with the provided vec of addresses
fn vesting_accounts(
    deps: Deps,
    env: &Env,
    addresses: Vec<String>,
) -> StdResult<Vec<VestingAccountResponse>> {
    let mut res = vec![];
    for address in addresses {
        res.push(vesting_account(deps, env, address)?);
    }
    Ok(res)
}

/// address: Bech 32 address for the owner of the vesting accounts. This will be
///   the prefix we filter by in state.
fn vesting_account(
    deps: Deps,
    env: &Env,
    address: String,
) -> StdResult<VestingAccountResponse> {
    let account = VESTING_ACCOUNTS.may_load(deps.storage, address.as_str())?;
    let whitelist = WHITELIST.load(deps.storage)?;
    let denom = DENOM.load(deps.storage)?;

    match account {
        None => Ok(VestingAccountResponse {
            address,
            vestings: vec![],
        }),
        Some(account) => {
            let vested_amount = account.vested_amount(env.block.time)?;

            let legacy_schedule =
                LEGACY_SCHEDULES.may_load(deps.storage, &address)?;
            let vesting_schedule_query = match &legacy_schedule {
                Some(V1Schedule::LinearVesting {
                    start_time,
                    end_time,
                    vesting_amount,
                }) => VestingScheduleQueryOutput::LinearVesting {
                    start_time: *start_time,
                    end_time: *end_time,
                    vesting_amount: *vesting_amount,
                },
                _ => from_vesting_to_query_output(
                    &account.vesting_schedule,
                    account.vesting_amount,
                    account.cliff_amount,
                ),
            };

            let vesting = VestingData {
                master_address: legacy_schedule
                    .is_none()
                    .then_some(whitelist.admin),
                vesting_denom: NativeDenom::Native(denom),
                vesting_amount: account.vesting_amount,
                vesting_schedule: vesting_schedule_query,

                vested_amount,
                claimable_amount: vested_amount
                    .checked_sub(account.claimed_amount)?,
            };

            Ok(VestingAccountResponse {
                address,
                vestings: vec![vesting],
            })
        }
    }
}
