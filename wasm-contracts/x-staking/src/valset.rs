//! The bonded set: which validators sign blocks, and with how much power.
//!
//! Matches `ApplyAndReturnValidatorSetUpdates` in the Go staking keeper,
//! including the order of updates and hooks. A block that leaves the top of the
//! power index alone reads no validator records and writes nothing.

use std::collections::BTreeMap;

use nibiru_std::cw::{
    Binary, BlockInfo, Empty, Order, StdError, StdResult, Storage, Uint128,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};

use crate::queues;
use crate::state::{
    BondStatus, Params, Validator, POWER_REDUCTION, VALIDATORS,
};

/// Unjailed validators, ranked. Read in descending order, the keys give the
/// highest power first and break ties by the lower operator address.
const BY_POWER: Map<(u64, Vec<u8>), Empty> = Map::new("by_power");

/// The set that consensus holds after the last block.
const LAST: Item<LastSet> = Item::new("last_set");

#[cw_serde]
#[derive(Default)]
pub struct LastSet {
    pub total_power: u64,
    /// Sorted by operator address.
    pub validators: Vec<LastValidator>,
}

#[cw_serde]
pub struct LastValidator {
    pub operator: Binary,
    pub power: u64,
}

/// One change to the consensus validator set. Zero power removes the validator.
#[cw_serde]
pub struct ValidatorUpdate {
    pub consensus_pubkey: Binary,
    pub power: u64,
}

/// Work outside this contract's storage, in the order it must run. Addresses
/// are raw bytes.
#[cw_serde]
pub enum Effect {
    /// Run the `AfterValidatorBonded` hooks.
    ValidatorBonded {
        operator: Binary,
        consensus_pubkey: Binary,
    },
    /// Run the `AfterValidatorBeginUnbonding` hooks.
    ValidatorBeganUnbonding {
        operator: Binary,
        consensus_pubkey: Binary,
    },
    /// Run the `AfterValidatorRemoved` hooks.
    ValidatorRemoved {
        operator: Binary,
        consensus_pubkey: Binary,
    },
    /// Move staked tokens from the not-bonded pool to the bonded pool.
    MoveToBonded { amount: Uint128 },
    /// Move staked tokens from the bonded pool to the not-bonded pool.
    MoveToNotBonded { amount: Uint128 },
    /// Pay a finished unbonding out of the not-bonded pool.
    PayUnbonding { delegator: Binary, amount: Uint128 },
    /// Emit `complete_unbonding`.
    UnbondingCompleted {
        delegator: Binary,
        validator: Binary,
        amount: Uint128,
    },
    /// Emit `complete_redelegation`.
    RedelegationCompleted {
        delegator: Binary,
        src_validator: Binary,
        dst_validator: Binary,
        amount: Uint128,
    },
}

#[cw_serde]
#[derive(Default)]
pub struct EndBlock {
    /// For consensus, in this order.
    pub updates: Vec<ValidatorUpdate>,
    pub effects: Vec<Effect>,
}

/// Runs the staking work at the end of a block.
pub fn end_block(
    storage: &mut dyn Storage,
    block: &BlockInfo,
    params: &Params,
) -> StdResult<EndBlock> {
    // The set changes first, so a validator that leaves it with no unbonding
    // period is fully unbonded within the same block.
    let mut out = update_set(storage, block, params)?;
    queues::process_mature(storage, block.time, &mut out.effects)?;
    Ok(out)
}

/// Consensus power of an amount of staked tokens.
pub fn power(tokens: Uint128) -> StdResult<u64> {
    // Consensus stores power as a signed 64-bit integer.
    i64::try_from(tokens.u128() / POWER_REDUCTION)
        .map(|power| power as u64)
        .map_err(|_| StdError::generic_err("consensus power overflows int64"))
}

fn rank_key(tokens: Uint128, operator: &[u8]) -> StdResult<(u64, Vec<u8>)> {
    let len = u8::try_from(operator.len())
        .map_err(|_| StdError::generic_err("operator address is too long"))?;
    let mut key = vec![len];
    key.extend(operator.iter().map(|byte| !byte));
    Ok((power(tokens)?, key))
}

fn ranked_operator(key: &[u8]) -> Vec<u8> {
    key[1..].iter().map(|byte| !byte).collect()
}

/// Adds a validator to the ranking. Jailed validators stay out of it.
pub fn rank(
    storage: &mut dyn Storage,
    operator: &[u8],
    validator: &Validator,
) -> StdResult<()> {
    if validator.jailed {
        return Ok(());
    }
    BY_POWER.save(
        storage,
        rank_key(validator.tokens, operator)?,
        &Empty {},
    )
}

/// Removes a validator from the ranking. Call this with the record as it was
/// before its tokens change.
pub fn unrank(
    storage: &mut dyn Storage,
    operator: &[u8],
    validator: &Validator,
) -> StdResult<()> {
    BY_POWER.remove(storage, rank_key(validator.tokens, operator)?);
    Ok(())
}

/// The set that consensus holds after the last block.
pub fn last_set(storage: &dyn Storage) -> StdResult<LastSet> {
    Ok(LAST.may_load(storage)?.unwrap_or_default())
}

fn load(storage: &dyn Storage, operator: &[u8]) -> StdResult<Validator> {
    VALIDATORS.load(storage, operator)
}

fn update_set(
    storage: &mut dyn Storage,
    block: &BlockInfo,
    params: &Params,
) -> StdResult<EndBlock> {
    let mut out = EndBlock::default();
    let mut leaving: BTreeMap<Vec<u8>, u64> = last_set(storage)?
        .validators
        .into_iter()
        .map(|last| (last.operator.into(), last.power))
        .collect();

    let mut top = Vec::new();
    for key in BY_POWER
        .keys(storage, None, None, Order::Descending)
        .take(params.max_validators as usize)
    {
        let (power, key) = key?;
        if power == 0 {
            break;
        }
        top.push((ranked_operator(&key), power));
    }

    let mut total_power = 0u64;
    let mut to_bonded = Uint128::zero();
    let mut to_not_bonded = Uint128::zero();
    for (operator, new_power) in &top {
        total_power = total_power
            .checked_add(*new_power)
            .ok_or_else(|| StdError::generic_err("total power overflows"))?;
        // Members of the last set are bonded, so equal power means no change.
        if leaving.remove(operator) == Some(*new_power) {
            continue;
        }
        let mut validator = load(storage, operator)?;
        if validator.jailed || power(validator.tokens)? != *new_power {
            return Err(StdError::generic_err(
                "power ranking disagrees with the validator record",
            ));
        }
        if validator.status != BondStatus::Bonded {
            if validator.status == BondStatus::Unbonding {
                queues::dequeue_validator(storage, operator, &validator);
            }
            validator.status = BondStatus::Bonded;
            VALIDATORS.save(storage, operator, &validator)?;
            to_bonded = to_bonded.checked_add(validator.tokens)?;
            out.effects.push(Effect::ValidatorBonded {
                operator: operator.clone().into(),
                consensus_pubkey: validator.consensus_pubkey.clone(),
            });
        }
        out.updates.push(ValidatorUpdate {
            consensus_pubkey: validator.consensus_pubkey,
            power: *new_power,
        });
    }

    for operator in leaving.keys() {
        let mut validator = load(storage, operator)?;
        if validator.status != BondStatus::Bonded {
            return Err(StdError::generic_err(
                "validator in the last set is not bonded",
            ));
        }
        queues::next_unbonding_id(storage)?;
        validator.status = BondStatus::Unbonding;
        validator.unbonding_height = block.height;
        validator.unbonding_time =
            block.time.plus_nanos(params.unbonding_time_ns);
        VALIDATORS.save(storage, operator, &validator)?;
        queues::enqueue_validator(storage, operator, &validator)?;
        to_not_bonded = to_not_bonded.checked_add(validator.tokens)?;
        out.effects.push(Effect::ValidatorBeganUnbonding {
            operator: operator.clone().into(),
            consensus_pubkey: validator.consensus_pubkey.clone(),
        });
        out.updates.push(ValidatorUpdate {
            consensus_pubkey: validator.consensus_pubkey,
            power: 0,
        });
    }

    // One net transfer between the pools.
    if to_bonded > to_not_bonded {
        out.effects.push(Effect::MoveToBonded {
            amount: to_bonded - to_not_bonded,
        });
    } else if to_not_bonded > to_bonded {
        out.effects.push(Effect::MoveToNotBonded {
            amount: to_not_bonded - to_bonded,
        });
    }

    if !out.updates.is_empty() {
        top.sort_unstable();
        LAST.save(
            storage,
            &LastSet {
                total_power,
                validators: top
                    .into_iter()
                    .map(|(operator, power)| LastValidator {
                        operator: operator.into(),
                        power,
                    })
                    .collect(),
            },
        )?;
    }
    Ok(out)
}

#[cfg(test)]
#[path = "valset_test.rs"]
mod tests;
