//! The bonded set: which validators sign blocks, and with how much power.
//!
//! Matches `ApplyAndReturnValidatorSetUpdates` in the Go staking keeper,
//! including the order of updates and hooks. A block that leaves the top of the
//! power index alone reads no validator records and writes nothing.

use std::cmp::Ordering;

use nibiru_std::cw::{StdError, Uint128};
use nibiru_std::proto::cosmos::staking::v1beta1::ValidatorUpdates;
use nibiru_std::proto::tendermint::abci::ValidatorUpdate;
use nibiru_std::proto::tendermint::crypto::{public_key::Sum, PublicKey};

use crate::ctx::Ctx;
use crate::error::ContractResult;
use crate::msg::Hook;
use crate::queues;
use crate::state;
use crate::types::{BondStatus, Pool, Validator};

/// Runs the staking work at the end of a block and returns the changes for
/// consensus, in Go's order.
pub fn end_block(ctx: &mut Ctx) -> ContractResult<ValidatorUpdates> {
    // The set changes first, so that a validator whose unbonding takes no time
    // is unbonded within the block it leaves.
    let updates = update_set(ctx)?;
    queues::finish_mature(ctx)?;
    Ok(ValidatorUpdates { updates })
}

fn update_set(ctx: &mut Ctx) -> ContractResult<Vec<ValidatorUpdate>> {
    let params = state::params(ctx.storage)?;
    let mut leaving = state::last_powers(ctx.storage)?;
    let mut updates = vec![];
    let mut total_power = 0u128;
    let mut to_bonded = Uint128::zero();
    let mut to_not_bonded = Uint128::zero();

    for (operator, power) in
        state::strongest(ctx.storage, params.max_validators)?
    {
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
                state::unqueue_validator(ctx.storage, &validator)?;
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
        state::queue_validator(ctx.storage, &validator)?;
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
