//! The bonded set: which validators sign blocks, and with how much power.
//!
//! Matches `ApplyAndReturnValidatorSetUpdates` in the Go staking keeper,
//! including the order of updates and hooks. A block that leaves the top of the
//! power index alone reads no validator records and writes nothing.

use std::cmp::Ordering;
use std::collections::BTreeMap;

use nibiru_std::cw::{Order, StdError, StdResult, Storage, Uint128};
use nibiru_std::proto::cosmos::staking::v1beta1::ValidatorUpdates;
use nibiru_std::proto::tendermint::abci::ValidatorUpdate;
use nibiru_std::proto::tendermint::crypto::{public_key::Sum, PublicKey};
use prost::Message;

use crate::ctx::Ctx;
use crate::error::ContractResult;
use crate::msg::Hook;
use crate::queues;
use crate::state::{self, key};
use crate::types::{BondStatus, Pool, ValAddr, Validator};

/// Runs the staking work at the end of a block and returns the changes for
/// consensus, in Go's order.
pub fn end_block(ctx: &mut Ctx) -> ContractResult<ValidatorUpdates> {
    // The set changes first, so that a validator whose unbonding takes no time
    // is unbonded within the block it leaves.
    let updates = update_set(ctx)?;
    queues::finish_mature(ctx)?;
    Ok(ValidatorUpdates { updates })
}

/// Deletes an unbonded validator that nobody delegates to.
pub fn remove(ctx: &mut Ctx, validator: &Validator) -> ContractResult<()> {
    if !validator.is_unbonded() || !validator.tokens.is_zero() {
        return Err(StdError::generic_err(
            "only an unbonded validator without tokens can be removed",
        )
        .into());
    }
    state::remove_validator_records(ctx.storage, validator)?;
    ctx.hook(Hook::AfterValidatorRemoved {
        validator: validator.operator.clone(),
        cons_addr: validator.cons_addr(),
    });
    Ok(())
}

/// The set that consensus holds after the last block, by operator.
fn last_set(storage: &dyn Storage) -> StdResult<BTreeMap<ValAddr, i64>> {
    state::scan(storage, &[key::LAST_VALIDATOR_POWER])
        .map(|(key, power)| {
            let operator = ValAddr(key::addresses(&key)?.swap_remove(0));
            // prost encodes a bare i64 as google.protobuf.Int64Value.
            let power = i64::decode(power.as_slice())
                .map_err(|e| StdError::generic_err(e.to_string()))?;
            Ok((operator, power))
        })
        .collect()
}

/// The unjailed validators with the most power, strongest first.
fn strongest(
    storage: &dyn Storage,
    count: u32,
) -> StdResult<Vec<(ValAddr, i64)>> {
    let prefix = [key::VALIDATOR_BY_POWER];
    let end = state::prefix_end(&prefix);
    let mut top = vec![];
    for (key, operator) in storage
        .range(Some(&prefix), Some(&end), Order::Descending)
        .take(count as usize)
    {
        let power = key
            .get(1..9)
            .and_then(|bytes| bytes.try_into().ok())
            .map(i64::from_be_bytes)
            .ok_or_else(|| StdError::generic_err("invalid power index key"))?;
        // Validators below one unit of power do not bond.
        if power == 0 {
            break;
        }
        top.push((ValAddr(operator), power));
    }
    Ok(top)
}

fn update_set(ctx: &mut Ctx) -> ContractResult<Vec<ValidatorUpdate>> {
    let params = state::params(ctx.storage)?;
    let mut leaving = last_set(ctx.storage)?;
    let mut updates = vec![];
    let mut total_power = 0u128;
    let mut to_bonded = Uint128::zero();
    let mut to_not_bonded = Uint128::zero();

    for (operator, power) in strongest(ctx.storage, params.max_validators)? {
        total_power += power as u128;
        // Everyone in the last set is bonded, so equal power means no change.
        if leaving.remove(&operator) == Some(power) {
            continue;
        }
        let mut validator = state::must_validator(ctx.storage, &operator)?;
        if validator.jailed || validator.potential_power()? != power {
            return Err(StdError::generic_err(format!(
                "power index disagrees with validator {operator}"
            ))
            .into());
        }
        if !validator.is_bonded() {
            if validator.is_unbonding() {
                queues::unqueue_validator(ctx.storage, &validator)?;
            }
            validator.status = BondStatus::Bonded;
            state::set_validator(ctx.storage, &validator);
            to_bonded += validator.tokens;
            ctx.hook(Hook::AfterValidatorBonded {
                validator: operator.clone(),
                cons_addr: validator.cons_addr(),
            });
        }
        state::set_last_validator_power(ctx.storage, &operator, Some(power));
        updates.push(update(&validator, power));
    }

    for operator in leaving.into_keys() {
        let mut validator = state::must_validator(ctx.storage, &operator)?;
        if !validator.is_bonded() {
            return Err(StdError::generic_err(format!(
                "validator {operator} is in the last set but not bonded"
            ))
            .into());
        }
        let id = state::next_unbonding_id(ctx.storage)?;
        validator.status = BondStatus::Unbonding;
        validator.unbonding_time =
            ctx.time.plus_nanos(params.unbonding_time.u64());
        validator.unbonding_height = ctx.height;
        validator.unbonding_ids.push(id);
        state::set_validator(ctx.storage, &validator);
        queues::queue_validator(ctx.storage, &validator)?;
        state::set_last_validator_power(ctx.storage, &operator, None);
        to_not_bonded += validator.tokens;
        updates.push(update(&validator, 0));
    }

    // One net transfer between the pools.
    match to_bonded.cmp(&to_not_bonded) {
        Ordering::Greater => {
            ctx.move_pool(Pool::Bonded, to_bonded - to_not_bonded)
        }
        Ordering::Less => {
            ctx.move_pool(Pool::NotBonded, to_not_bonded - to_bonded)
        }
        Ordering::Equal => {}
    }
    if !updates.is_empty() {
        state::set_last_total_power(ctx.storage, total_power);
    }
    Ok(updates)
}

fn update(validator: &Validator, power: i64) -> ValidatorUpdate {
    ValidatorUpdate {
        pub_key: Some(PublicKey {
            sum: Some(Sum::Ed25519(validator.consensus_pubkey.to_vec().into())),
        }),
        power,
    }
}

#[cfg(test)]
#[path = "valset_test.rs"]
mod tests;
