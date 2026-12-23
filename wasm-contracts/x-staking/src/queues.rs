//! Stake on its way out: unbonding delegations, redelegations and validators,
//! and the queues that finish them when their time comes.
//!
//! The Go keeper keeps one list per completion time and drains every mature
//! list in one block. Here each queue entry is its own record, so adding one
//! costs the same however many share a timestamp, and a block finishes at most
//! [`MAX_MATURE_PER_BLOCK`] entries of each kind. The rest stay queued in order.

use nibiru_std::cw::{
    Binary, Decimal256, Empty, Order, StdError, StdResult, Storage, Timestamp,
    Uint128,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map, PrefixBound};

use crate::state::{BondStatus, Validator, VALIDATORS};
use crate::valset::{self, Effect};

/// Entries of each queue finished per block.
pub const MAX_MATURE_PER_BLOCK: usize = 100;

#[cw_serde]
pub struct UnbondingEntry {
    pub id: u64,
    pub creation_height: u64,
    pub completion_time: Timestamp,
    pub initial_balance: Uint128,
    /// What is left to pay out after slashing.
    pub balance: Uint128,
}

#[cw_serde]
pub struct RedelegationEntry {
    pub id: u64,
    pub creation_height: u64,
    pub completion_time: Timestamp,
    pub initial_balance: Uint128,
    pub shares_dst: Decimal256,
}

/// Counts unbonding operations. Holds the last id given out.
const UNBONDING_ID: Item<u64> = Item::new("unbonding_id");

/// (delegator, validator)
pub const UNBONDINGS: Map<(&[u8], &[u8]), Vec<UnbondingEntry>> =
    Map::new("unbondings");
/// (validator, delegator)
pub const UNBONDINGS_BY_VALIDATOR: Map<(&[u8], &[u8]), Empty> =
    Map::new("unbondings_by_val");
/// (delegator, source, destination)
pub const REDELEGATIONS: Map<(&[u8], &[u8], &[u8]), Vec<RedelegationEntry>> =
    Map::new("redelegations");
/// (source, delegator, destination)
pub const REDELEGATIONS_BY_SRC: Map<(&[u8], &[u8], &[u8]), Empty> =
    Map::new("redelegations_by_src");
/// (destination, delegator, source)
pub const REDELEGATIONS_BY_DST: Map<(&[u8], &[u8], &[u8]), Empty> =
    Map::new("redelegations_by_dst");

/// (completion time, unbonding id) -> (delegator, validator)
pub const UNBONDING_QUEUE: Map<(u64, u64), (Binary, Binary)> =
    Map::new("unbonding_queue");
/// (completion time, unbonding id) -> (delegator, source, destination)
pub const REDELEGATION_QUEUE: Map<(u64, u64), (Binary, Binary, Binary)> =
    Map::new("redelegation_queue");
/// (completion time, height, operator). Validators that leave the set in one
/// block do so in address order, which is the order of this key.
pub const VALIDATOR_QUEUE: Map<(u64, u64, &[u8]), Empty> =
    Map::new("validator_queue");

pub fn next_unbonding_id(storage: &mut dyn Storage) -> StdResult<u64> {
    let id = UNBONDING_ID.may_load(storage)?.unwrap_or_default() + 1;
    UNBONDING_ID.save(storage, &id)?;
    Ok(id)
}

pub fn unbonding_entries(
    storage: &dyn Storage,
    delegator: &[u8],
    validator: &[u8],
) -> StdResult<Vec<UnbondingEntry>> {
    Ok(UNBONDINGS
        .may_load(storage, (delegator, validator))?
        .unwrap_or_default())
}

pub fn redelegation_entries(
    storage: &dyn Storage,
    delegator: &[u8],
    src: &[u8],
    dst: &[u8],
) -> StdResult<Vec<RedelegationEntry>> {
    Ok(REDELEGATIONS
        .may_load(storage, (delegator, src, dst))?
        .unwrap_or_default())
}

/// Whether the delegator has a redelegation into `dst` that has not finished.
pub fn has_receiving_redelegation(
    storage: &dyn Storage,
    delegator: &[u8],
    dst: &[u8],
) -> bool {
    !REDELEGATIONS_BY_DST
        .prefix((dst, delegator))
        .is_empty(storage)
}

/// Starts paying `balance` back to the delegator at `completion_time`. The
/// caller has checked the entry limit.
pub fn begin_unbonding(
    storage: &mut dyn Storage,
    delegator: &[u8],
    validator: &[u8],
    height: u64,
    completion_time: Timestamp,
    balance: Uint128,
) -> StdResult<()> {
    let id = next_unbonding_id(storage)?;
    let mut entries = unbonding_entries(storage, delegator, validator)?;
    // Unbondings from the same block share an entry.
    match entries.iter_mut().find(|entry| {
        entry.creation_height == height
            && entry.completion_time == completion_time
    }) {
        Some(entry) => {
            entry.initial_balance = entry.initial_balance.checked_add(balance)?;
            entry.balance = entry.balance.checked_add(balance)?;
        }
        None => entries.push(UnbondingEntry {
            id,
            creation_height: height,
            completion_time,
            initial_balance: balance,
            balance,
        }),
    }
    UNBONDINGS.save(storage, (delegator, validator), &entries)?;
    UNBONDINGS_BY_VALIDATOR.save(storage, (validator, delegator), &Empty {})?;
    UNBONDING_QUEUE.save(
        storage,
        (completion_time.nanos(), id),
        &(delegator.into(), validator.into()),
    )
}

/// Records stake moved between validators, which stays slashable for the source
/// validator's faults until `completion_time`. The caller has checked the entry
/// limit.
#[allow(clippy::too_many_arguments)]
pub fn begin_redelegation(
    storage: &mut dyn Storage,
    delegator: &[u8],
    src: &[u8],
    dst: &[u8],
    height: u64,
    completion_time: Timestamp,
    balance: Uint128,
    shares_dst: Decimal256,
) -> StdResult<()> {
    let id = next_unbonding_id(storage)?;
    let mut entries = redelegation_entries(storage, delegator, src, dst)?;
    entries.push(RedelegationEntry {
        id,
        creation_height: height,
        completion_time,
        initial_balance: balance,
        shares_dst,
    });
    REDELEGATIONS.save(storage, (delegator, src, dst), &entries)?;
    REDELEGATIONS_BY_SRC.save(storage, (src, delegator, dst), &Empty {})?;
    REDELEGATIONS_BY_DST.save(storage, (dst, delegator, src), &Empty {})?;
    REDELEGATION_QUEUE.save(
        storage,
        (completion_time.nanos(), id),
        &(delegator.into(), src.into(), dst.into()),
    )
}

pub(crate) fn enqueue_validator(
    storage: &mut dyn Storage,
    operator: &[u8],
    validator: &Validator,
) -> StdResult<()> {
    VALIDATOR_QUEUE.save(
        storage,
        validator_queue_key(operator, validator),
        &Empty {},
    )
}

pub(crate) fn dequeue_validator(
    storage: &mut dyn Storage,
    operator: &[u8],
    validator: &Validator,
) {
    VALIDATOR_QUEUE.remove(storage, validator_queue_key(operator, validator));
}

fn validator_queue_key<'a>(
    operator: &'a [u8],
    validator: &Validator,
) -> (u64, u64, &'a [u8]) {
    (
        validator.unbonding_time.nanos(),
        validator.unbonding_height,
        operator,
    )
}

/// Finishes unbondings whose time has come: validators, then delegations, then
/// redelegations.
pub(crate) fn process_mature(
    storage: &mut dyn Storage,
    now: Timestamp,
    effects: &mut Vec<Effect>,
) -> StdResult<()> {
    finish_validators(storage, now, effects)?;
    finish_unbondings(storage, now, effects)?;
    finish_redelegations(storage, now, effects)
}

fn finish_validators(
    storage: &mut dyn Storage,
    now: Timestamp,
    effects: &mut Vec<Effect>,
) -> StdResult<()> {
    let mature = VALIDATOR_QUEUE
        .prefix_range(
            storage,
            None,
            Some(PrefixBound::inclusive((now.nanos(), u64::MAX))),
            Order::Ascending,
        )
        .take(MAX_MATURE_PER_BLOCK)
        .collect::<StdResult<Vec<_>>>()?;
    for ((time, height, operator), _) in mature {
        let operator = operator.as_slice();
        VALIDATOR_QUEUE.remove(storage, (time, height, operator));
        let mut validator = VALIDATORS.load(storage, operator)?;
        if validator.status != BondStatus::Unbonding {
            return Err(StdError::generic_err(
                "validator in the unbonding queue is not unbonding",
            ));
        }
        validator.status = BondStatus::Unbonded;
        if validator.delegator_shares.is_zero() {
            remove_validator(storage, operator, &validator, effects)?;
        } else {
            VALIDATORS.save(storage, operator, &validator)?;
        }
    }
    Ok(())
}

/// Deletes an unbonded validator that no one delegates to.
pub fn remove_validator(
    storage: &mut dyn Storage,
    operator: &[u8],
    validator: &Validator,
    effects: &mut Vec<Effect>,
) -> StdResult<()> {
    if validator.status != BondStatus::Unbonded || !validator.tokens.is_zero() {
        return Err(StdError::generic_err(
            "only an unbonded validator without tokens can be removed",
        ));
    }
    VALIDATORS.remove(storage, operator);
    valset::unrank(storage, operator, validator)?;
    effects.push(Effect::ValidatorRemoved {
        operator: operator.into(),
        consensus_pubkey: validator.consensus_pubkey.clone(),
    });
    Ok(())
}

fn finish_unbondings(
    storage: &mut dyn Storage,
    now: Timestamp,
    effects: &mut Vec<Effect>,
) -> StdResult<()> {
    let mature = UNBONDING_QUEUE
        .prefix_range(
            storage,
            None,
            Some(PrefixBound::inclusive(now.nanos())),
            Order::Ascending,
        )
        .take(MAX_MATURE_PER_BLOCK)
        .collect::<StdResult<Vec<_>>>()?;
    for (key, (delegator, validator)) in mature {
        UNBONDING_QUEUE.remove(storage, key);
        let pair = (delegator.as_slice(), validator.as_slice());
        // An earlier queue entry for this pair may have finished it.
        let Some(entries) = UNBONDINGS.may_load(storage, pair)? else {
            continue;
        };
        let (done, waiting): (Vec<_>, Vec<_>) = entries
            .into_iter()
            .partition(|entry| entry.completion_time <= now);
        if waiting.is_empty() {
            UNBONDINGS.remove(storage, pair);
            UNBONDINGS_BY_VALIDATOR.remove(storage, (pair.1, pair.0));
        } else if !done.is_empty() {
            UNBONDINGS.save(storage, pair, &waiting)?;
        }
        let mut total = Uint128::zero();
        for entry in done.iter().filter(|entry| !entry.balance.is_zero()) {
            total = total.checked_add(entry.balance)?;
            effects.push(Effect::PayUnbonding {
                delegator: delegator.clone(),
                amount: entry.balance,
            });
        }
        effects.push(Effect::UnbondingCompleted {
            delegator,
            validator,
            amount: total,
        });
    }
    Ok(())
}

fn finish_redelegations(
    storage: &mut dyn Storage,
    now: Timestamp,
    effects: &mut Vec<Effect>,
) -> StdResult<()> {
    let mature = REDELEGATION_QUEUE
        .prefix_range(
            storage,
            None,
            Some(PrefixBound::inclusive(now.nanos())),
            Order::Ascending,
        )
        .take(MAX_MATURE_PER_BLOCK)
        .collect::<StdResult<Vec<_>>>()?;
    for (key, (delegator, src, dst)) in mature {
        REDELEGATION_QUEUE.remove(storage, key);
        let (del, from, to) =
            (delegator.as_slice(), src.as_slice(), dst.as_slice());
        // An earlier queue entry for this triple may have finished it.
        let Some(entries) = REDELEGATIONS.may_load(storage, (del, from, to))?
        else {
            continue;
        };
        let (done, waiting): (Vec<_>, Vec<_>) = entries
            .into_iter()
            .partition(|entry| entry.completion_time <= now);
        if waiting.is_empty() {
            REDELEGATIONS.remove(storage, (del, from, to));
            REDELEGATIONS_BY_SRC.remove(storage, (from, del, to));
            REDELEGATIONS_BY_DST.remove(storage, (to, del, from));
        } else if !done.is_empty() {
            REDELEGATIONS.save(storage, (del, from, to), &waiting)?;
        }
        let mut total = Uint128::zero();
        for entry in &done {
            total = total.checked_add(entry.initial_balance)?;
        }
        effects.push(Effect::RedelegationCompleted {
            delegator,
            src_validator: src,
            dst_validator: dst,
            amount: total,
        });
    }
    Ok(())
}
