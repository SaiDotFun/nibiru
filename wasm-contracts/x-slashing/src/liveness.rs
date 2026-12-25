//! Counts votes and starts the penalty for downtime.

use nibiru_std::cw::{
    from_json, Binary, DepsMut, Env, Event, Int128, Int64, Reply, Response,
    StdError, SubMsg, Uint128,
};
use nibiru_std::cw_utils::parse_execute_response_data;
use nibiru_std::xcontract::HostQuery;

use crate::contract::{bech32_address, cons_address};
use crate::error::ContractError;
use crate::evidence;
use crate::msg::{Params, SigningInfo};
use crate::staking::{self, StakingExecute};
use crate::state::{
    clear_slots, flip_slot, slot_missed, ConsAddress, Counted, Pending, Running,
    Slashed, Work, INFO, PARAMS, PENDING,
};

const SLASH_REPLY: u64 = 1;
/// A validator set chosen in one block starts voting in the next.
const VALIDATOR_UPDATE_DELAY: i64 = 1;

pub(crate) fn load_info(
    storage: &dyn nibiru_std::cw::Storage,
    address: &ConsAddress,
) -> Result<SigningInfo, ContractError> {
    INFO.may_load(storage, address)?.ok_or_else(|| {
        ContractError::MissingSigningInfo(bech32_address(address))
    })
}

/// Stops counting at `height`, before that block's vote.
fn pause(
    deps: DepsMut<HostQuery>,
    validator: &Counted,
    height: i64,
) -> Result<(), ContractError> {
    let mut info = load_info(deps.storage, &validator.address)?;
    info.index_offset = Int64::new(height - validator.base);
    info.missed_blocks_counter = Int64::new(validator.missed);
    INFO.save(deps.storage, &validator.address, &info)?;
    Ok(())
}

/// Pauses every running validator at this height. The next vote of each one
/// continues from its stored offset, as after an absence.
pub fn settle(
    mut deps: DepsMut<HostQuery>,
    env: Env,
) -> Result<Response, ContractError> {
    let height = env.block.height as i64;
    let mut running = Running::load(deps.storage)?;
    while !running.list.is_empty() {
        let validator = running.remove(running.list.len() - 1);
        if height < validator.base {
            return Err(StdError::generic_err(format!(
                "settle at height {height} is before {}'s window base {}",
                bech32_address(&validator.address),
                validator.base
            ))
            .into());
        }
        pause(deps.branch(), &validator, height)?;
    }
    running.save(deps.storage);
    Ok(Response::new())
}

pub fn begin_block(
    mut deps: DepsMut<HostQuery>,
    env: Env,
    work: Work,
) -> Result<Response, ContractError> {
    // A validator that left the set keeps its place in the window.
    let mut voters = work
        .votes
        .iter()
        .map(|vote| cons_address(&vote.address))
        .collect::<Result<Vec<_>, _>>()?;
    voters.sort_unstable();
    let mut running = Running::load(deps.storage)?;
    for position in (0..running.list.len()).rev() {
        if voters
            .binary_search(&running.list[position].address)
            .is_err()
        {
            let gone = running.remove(position);
            pause(deps.branch(), &gone, env.block.height as i64)?;
        }
    }
    count_votes(deps, env, running, work, Response::new())
}

/// Handles votes in order until one needs a slash. x/staking applies the
/// slash first, because it can jail other validators, then the reply
/// continues with the rest.
fn count_votes(
    mut deps: DepsMut<HostQuery>,
    env: Env,
    mut running: Running,
    mut work: Work,
    mut response: Response,
) -> Result<Response, ContractError> {
    if work.votes.is_empty() {
        running.save(deps.storage);
        return evidence::handle(deps, env, work, response);
    }
    let height = env.block.height as i64;
    let params = PARAMS.load(deps.storage)?;
    let window = params.signed_blocks_window.i64();
    let max_missed = params.max_missed();
    let staking = staking::address(deps.as_ref())?;
    let statuses = staking::statuses(
        deps.as_ref(),
        &staking,
        work.votes.iter().map(|v| v.address.clone()).collect(),
    )?;

    for (i, status) in statuses.iter().enumerate() {
        let vote = &work.votes[i];
        let address = cons_address(&vote.address)?;
        let found = running.find(&address);
        if status.jailed {
            if let Ok(position) = found {
                let jailed = running.remove(position);
                pause(deps.branch(), &jailed, height)?;
            }
            continue;
        }
        let position = match found {
            Ok(position) => position,
            Err(position) => {
                let info = load_info(deps.storage, &address)?;
                running.insert(
                    position,
                    Counted {
                        address,
                        base: height - info.index_offset.i64(),
                        missed: info.missed_blocks_counter.i64(),
                    },
                );
                position
            }
        };

        let slot = (height - running.list[position].base) % window;
        // Without misses every slot is clear, so skip the read.
        let missed_before = running.list[position].missed > 0
            && slot_missed(deps.storage, &address, slot);
        if missed_before == vote.signed {
            flip_slot(deps.storage, &address, slot);
            running.add_misses(position, if vote.signed { -1 } else { 1 });
        }
        let missed = running.list[position].missed;
        if !vote.signed {
            response = response.add_event(
                Event::new("liveness")
                    .add_attribute("address", bech32_address(&address))
                    .add_attribute("missed_blocks", missed.to_string())
                    .add_attribute("height", height.to_string()),
            );
        }

        if missed > max_missed && status.found {
            let mut info = load_info(deps.storage, &address)?;
            if height > info.start_height.i64().saturating_add(window) {
                running.remove(position);
                running.save(deps.storage);
                clear_slots(deps.storage, &address);
                info.index_offset = Int64::zero();
                info.missed_blocks_counter = Int64::zero();
                info.jailed_until_ns = jail_end(&env, &params);
                INFO.save(deps.storage, &address, &info)?;

                let vote = work.votes.drain(..=i).next_back().expect("a vote");
                let slashed = Slashed {
                    address: vote.address,
                    power: vote.power,
                    double_sign: false,
                    jail: true,
                };
                let infraction_height = height - VALIDATOR_UPDATE_DELAY - 1;
                return slash(
                    deps,
                    staking,
                    Pending {
                        slashed,
                        rest: work,
                    },
                    infraction_height,
                    &params,
                    response,
                );
            }
        }
    }
    running.save(deps.storage);
    work.votes.clear();
    evidence::handle(deps, env, work, response)
}

fn jail_end(env: &Env, params: &Params) -> Int128 {
    Int128::new(
        i128::from(env.block.time.nanos())
            + i128::from(params.downtime_jail_duration_ns.i64()),
    )
}

pub(crate) fn slash(
    deps: DepsMut<HostQuery>,
    staking: String,
    pending: Pending,
    infraction_height: i64,
    params: &Params,
    response: Response,
) -> Result<Response, ContractError> {
    let Slashed {
        address,
        power,
        double_sign,
        jail,
    } = pending.slashed.clone();
    PENDING.save(deps.storage, &pending)?;
    let msg = staking::execute(
        staking,
        &StakingExecute::Slash {
            consensus_address: address,
            infraction_height: Int64::new(infraction_height),
            power,
            fraction: if double_sign {
                params.slash_fraction_double_sign
            } else {
                params.slash_fraction_downtime
            },
            jail,
        },
    )?;
    Ok(response.add_submessage(SubMsg::reply_on_success(msg, SLASH_REPLY)))
}

/// Reports the slash that x/staking applied and handles the rest of the block.
pub fn after_slash(
    deps: DepsMut<HostQuery>,
    env: Env,
    reply: Reply,
) -> Result<Response, ContractError> {
    let Pending { slashed, rest } = PENDING.load(deps.storage)?;
    PENDING.remove(deps.storage);
    let burned = burned_amount(reply)?;

    let address = bech32_address(&cons_address(&slashed.address)?);
    let mut event = Event::new("slash")
        .add_attribute("address", &address)
        .add_attribute("power", slashed.power.to_string());
    let mut response = Response::new();
    if slashed.double_sign {
        response = response.add_event(
            event
                .add_attribute("reason", "double_sign")
                .add_attribute("burned_coins", burned),
        );
        if slashed.jail {
            response = response
                .add_event(Event::new("slash").add_attribute("jailed", address));
        }
    } else {
        event = event
            .add_attribute("reason", "missing_signature")
            .add_attribute("jailed", address)
            .add_attribute("burned_coins", burned);
        response = response.add_event(event);
    }
    let running = Running::load(deps.storage)?;
    count_votes(deps, env, running, rest, response)
}

fn burned_amount(reply: Reply) -> Result<Uint128, ContractError> {
    let invalid = |reason: String| ContractError::StakingReply(reason);
    if reply.id != SLASH_REPLY {
        return Err(invalid(format!("unknown reply id {}", reply.id)));
    }
    let data: Binary = reply
        .result
        .into_result()
        .map_err(invalid)?
        .data
        .ok_or_else(|| invalid("no data".to_string()))?;
    let data = parse_execute_response_data(&data)
        .map_err(|e| invalid(e.to_string()))?
        .data
        .ok_or_else(|| invalid("no burned amount".to_string()))?;
    Ok(from_json(data)?)
}

/// Starts the liveness grace period. A returning validator keeps its window.
pub fn after_validator_bonded(
    deps: DepsMut<HostQuery>,
    env: Env,
    address: &ConsAddress,
) -> Result<Response, ContractError> {
    let start_height = Int64::new(env.block.height as i64);
    let info = match INFO.may_load(deps.storage, address)? {
        Some(info) => SigningInfo {
            start_height,
            ..info
        },
        None => SigningInfo {
            start_height,
            index_offset: Int64::zero(),
            jailed_until_ns: Int128::zero(),
            tombstoned: false,
            missed_blocks_counter: Int64::zero(),
        },
    };
    INFO.save(deps.storage, address, &info)?;
    Ok(Response::new())
}

/// The stored info with the live offset and count of a running validator.
pub fn current_info(
    running: &Running,
    height: u64,
    address: &ConsAddress,
    mut info: SigningInfo,
) -> SigningInfo {
    if let Ok(position) = running.find(address) {
        let validator = &running.list[position];
        // This block's vote is already counted.
        info.index_offset = Int64::new(height as i64 + 1 - validator.base);
        info.missed_blocks_counter = Int64::new(validator.missed);
    }
    info
}
