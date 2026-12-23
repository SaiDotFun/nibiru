//! Storage layout: JSON values in the storage maps of `nibiru-std`.
//!
//! Addresses in keys are raw bytes, so scans keep the byte order of the Go
//! module. A value never repeats an address that its key already has.
use std::collections::BTreeMap;

use nibiru_std::cw::{
    Empty, Order, StdError, StdResult, Storage, Timestamp, Uint128,
};
use nibiru_std::cw_state::{Bound, Item, KeyDeserialize, Map, PrimaryKey};
use nibiru_std::legacy_dec::LegacyDec;
use serde::{de::DeserializeOwned, Serialize};

use crate::types::{
    AccAddr, ConsAddr, Delegation, Params, Redelegation, RedelegationEntry,
    UnbondingDelegation, UnbondingEntry, ValAddr, Validator,
};

type Pair<'a> = (&'a [u8], &'a [u8]);
type Triple<'a> = (&'a [u8], &'a [u8], &'a [u8]);
/// Power, address length, operator with every bit inverted. A descending scan
/// yields the most power first, with ties in the Go module's order.
type PowerKey = (u64, u8, Vec<u8>);

const PARAMS: Item<Params> = Item::new("params");
const LAST_TOTAL_POWER: Item<Uint128> = Item::new("last_total_power");
const LAST_UNBONDING_ID: Item<u64> = Item::new("last_unbonding_id");
/// By operator.
const LAST_POWERS: Map<&[u8], i64> = Map::new("last_powers");
/// By operator.
const VALIDATORS: Map<&[u8], Validator> = Map::new("validators");
/// Consensus address to operator.
const OPERATORS: Map<&[u8], ValAddr> = Map::new("operators");
const BY_POWER: Map<PowerKey, Empty> = Map::new("validators_by_power");
/// Shares by delegator and validator.
const DELEGATIONS: Map<Pair, LegacyDec> = Map::new("delegations");
/// Entries by delegator and validator.
const UNBONDINGS: Map<Pair, Vec<UnbondingEntry>> = Map::new("unbondings");
/// Validator, delegator.
const UNBONDINGS_BY_VALIDATOR: Map<Pair, Empty> =
    Map::new("unbondings_by_validator");
/// Entries by delegator, source and destination.
const REDELEGATIONS: Map<Triple, Vec<RedelegationEntry>> =
    Map::new("redelegations");
/// Source, delegator, destination.
const REDELEGATIONS_BY_SRC: Map<Triple, Empty> =
    Map::new("redelegations_by_src");
/// Destination, delegator, source.
const REDELEGATIONS_BY_DST: Map<Triple, Empty> =
    Map::new("redelegations_by_dst");
/// By completion time in nanoseconds.
const UNBONDING_QUEUE: Map<u64, Vec<(AccAddr, ValAddr)>> =
    Map::new("unbonding_queue");
/// By completion time in nanoseconds: delegator, source, destination.
const REDELEGATION_QUEUE: Map<u64, Vec<(AccAddr, ValAddr, ValAddr)>> =
    Map::new("redelegation_queue");
/// By completion time in nanoseconds, then height.
const VALIDATOR_QUEUE: Map<(u64, i64), Vec<ValAddr>> =
    Map::new("validator_queue");

/// Unwraps a write. It fails only for a value JSON cannot express, and every
/// record here is a struct, list, string or integer.
fn saved(result: StdResult<()>) {
    result.expect("staking records serialize")
}

pub fn params(storage: &dyn Storage) -> StdResult<Params> {
    PARAMS.load(storage)
}

pub fn set_params(storage: &mut dyn Storage, params: &Params) {
    saved(PARAMS.save(storage, params))
}

pub fn validator(
    storage: &dyn Storage,
    operator: &ValAddr,
) -> StdResult<Option<Validator>> {
    VALIDATORS.may_load(storage, &operator.0)
}

pub fn must_validator(
    storage: &dyn Storage,
    operator: &ValAddr,
) -> StdResult<Validator> {
    validator(storage, operator)?
        .ok_or_else(|| StdError::not_found(format!("validator {operator}")))
}

pub fn validator_by_cons_addr(
    storage: &dyn Storage,
    cons_addr: &ConsAddr,
) -> StdResult<Option<Validator>> {
    match OPERATORS.may_load(storage, &cons_addr.0)? {
        Some(operator) => validator(storage, &operator),
        None => Ok(None),
    }
}

/// Writes the validator record only. See [`set_power_index`].
pub fn set_validator(storage: &mut dyn Storage, validator: &Validator) {
    saved(VALIDATORS.save(storage, &validator.operator.0, validator))
}

pub fn set_cons_addr_index(storage: &mut dyn Storage, validator: &Validator) {
    let cons_addr = validator.cons_addr();
    saved(OPERATORS.save(storage, &cons_addr.0, &validator.operator))
}

fn power_key(validator: &Validator) -> StdResult<PowerKey> {
    let operator = &validator.operator.0;
    Ok((
        validator.potential_power()? as u64,
        operator.len() as u8,
        operator.iter().map(|byte| !byte).collect(),
    ))
}

/// Indexes the validator by power. Jailed validators stay out.
pub fn set_power_index(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    if !validator.jailed {
        BY_POWER.save(storage, power_key(validator)?, &Empty {})?;
    }
    Ok(())
}

/// Call this with the record as it was before its tokens change.
pub fn remove_power_index(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    BY_POWER.remove(storage, power_key(validator)?);
    Ok(())
}

/// The unjailed validators and their power, strongest first.
pub fn by_power(
    storage: &dyn Storage,
) -> impl Iterator<Item = StdResult<(ValAddr, i64)>> + '_ {
    BY_POWER
        .keys(storage, None, None, Order::Descending)
        .map(|key| {
            let (power, _, inverted) = key?;
            let operator = inverted.iter().map(|byte| !byte).collect();
            Ok((ValAddr(operator), power as i64))
        })
}

/// The `count` strongest validators that have enough power to bond.
pub fn strongest(
    storage: &dyn Storage,
    count: u32,
) -> StdResult<Vec<(ValAddr, i64)>> {
    by_power(storage)
        .take(count as usize)
        .take_while(|entry| !matches!(entry, Ok((_, 0))))
        .collect()
}

/// Every validator, by operator.
pub fn validators(
    storage: &dyn Storage,
) -> impl Iterator<Item = StdResult<Validator>> + '_ {
    VALIDATORS
        .range_raw(storage, None, None, Order::Ascending)
        .map(|record| record.map(|(_, validator)| validator))
}

/// Removes a validator's record and indexes, except its last bonded power.
pub fn remove_validator_records(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    VALIDATORS.remove(storage, &validator.operator.0);
    OPERATORS.remove(storage, &validator.cons_addr().0);
    remove_power_index(storage, validator)
}

pub fn delegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    validator: &ValAddr,
) -> StdResult<Option<Delegation>> {
    let shares = DELEGATIONS.may_load(storage, (&delegator.0, &validator.0))?;
    Ok(shares.map(|shares| Delegation {
        delegator: delegator.clone(),
        validator: validator.clone(),
        shares,
    }))
}

/// Up to `limit` delegations after `start_after`, in validator order.
pub fn delegations_of(
    storage: &dyn Storage,
    delegator: &AccAddr,
    start_after: Option<&ValAddr>,
    limit: usize,
) -> StdResult<Vec<Delegation>> {
    let min = start_after.map(|last| Bound::exclusive(last.0.as_slice()));
    DELEGATIONS
        .prefix(&delegator.0)
        .range(storage, min, None, Order::Ascending)
        .take(limit)
        .map(|record| {
            let (validator, shares) = record?;
            Ok(Delegation {
                delegator: delegator.clone(),
                validator: ValAddr(validator),
                shares,
            })
        })
        .collect()
}

pub fn set_delegation(storage: &mut dyn Storage, delegation: &Delegation) {
    let key: Pair = (&delegation.delegator.0, &delegation.validator.0);
    saved(DELEGATIONS.save(storage, key, &delegation.shares))
}

pub fn remove_delegation(storage: &mut dyn Storage, delegation: &Delegation) {
    DELEGATIONS
        .remove(storage, (&delegation.delegator.0, &delegation.validator.0));
}

pub fn unbonding_delegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    validator: &ValAddr,
) -> StdResult<Option<UnbondingDelegation>> {
    let entries = UNBONDINGS.may_load(storage, (&delegator.0, &validator.0))?;
    Ok(entries.map(|entries| UnbondingDelegation {
        delegator: delegator.clone(),
        validator: validator.clone(),
        entries,
    }))
}

/// Writes the record and its index, or removes both when no entry is left.
pub fn save_unbonding_delegation(
    storage: &mut dyn Storage,
    ubd: &UnbondingDelegation,
) {
    let record: Pair = (&ubd.delegator.0, &ubd.validator.0);
    let index: Pair = (&ubd.validator.0, &ubd.delegator.0);
    if ubd.entries.is_empty() {
        UNBONDINGS.remove(storage, record);
        UNBONDINGS_BY_VALIDATOR.remove(storage, index);
    } else {
        saved(UNBONDINGS.save(storage, record, &ubd.entries));
        saved(UNBONDINGS_BY_VALIDATOR.save(storage, index, &Empty {}));
    }
}

/// In the order slashing visits them. The Go module's keys start with the
/// address length, so shorter delegators come first.
pub fn unbonding_delegations_from(
    storage: &dyn Storage,
    validator: &ValAddr,
) -> StdResult<Vec<UnbondingDelegation>> {
    let mut delegators = UNBONDINGS_BY_VALIDATOR
        .prefix(&validator.0)
        .keys(storage, None, None, Order::Ascending)
        .collect::<StdResult<Vec<_>>>()?;
    delegators.sort_by_key(Vec::len);
    delegators
        .into_iter()
        .map(|delegator| {
            unbonding_delegation(storage, &AccAddr(delegator), validator)?
                .ok_or_else(|| StdError::not_found("unbonding delegation"))
        })
        .collect()
}

pub fn redelegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    src: &ValAddr,
    dst: &ValAddr,
) -> StdResult<Option<Redelegation>> {
    let entries =
        REDELEGATIONS.may_load(storage, (&delegator.0, &src.0, &dst.0))?;
    Ok(entries.map(|entries| Redelegation {
        delegator: delegator.clone(),
        validator_src: src.clone(),
        validator_dst: dst.clone(),
        entries,
    }))
}

/// Writes the record and its indexes, or removes them when no entry is left.
pub fn save_redelegation(storage: &mut dyn Storage, red: &Redelegation) {
    let (delegator, src, dst): Triple =
        (&red.delegator.0, &red.validator_src.0, &red.validator_dst.0);
    if red.entries.is_empty() {
        REDELEGATIONS.remove(storage, (delegator, src, dst));
        REDELEGATIONS_BY_SRC.remove(storage, (src, delegator, dst));
        REDELEGATIONS_BY_DST.remove(storage, (dst, delegator, src));
    } else {
        let empty = Empty {};
        saved(REDELEGATIONS.save(storage, (delegator, src, dst), &red.entries));
        saved(REDELEGATIONS_BY_SRC.save(storage, (src, delegator, dst), &empty));
        saved(REDELEGATIONS_BY_DST.save(storage, (dst, delegator, src), &empty));
    }
}

/// In the order slashing visits them, which puts shorter addresses first.
pub fn redelegations_from(
    storage: &dyn Storage,
    src: &ValAddr,
) -> StdResult<Vec<Redelegation>> {
    let mut pairs = REDELEGATIONS_BY_SRC
        .sub_prefix(&src.0)
        .keys(storage, None, None, Order::Ascending)
        .collect::<StdResult<Vec<_>>>()?;
    // A delegator's length is part of its key. The last address has none.
    pairs.sort_by(|(a, x), (b, y)| {
        (a.len(), a, x.len()).cmp(&(b.len(), b, y.len()))
    });
    pairs
        .into_iter()
        .map(|(delegator, dst)| {
            redelegation(storage, &AccAddr(delegator), src, &ValAddr(dst))?
                .ok_or_else(|| StdError::not_found("redelegation"))
        })
        .collect()
}

pub fn has_receiving_redelegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    dst: &ValAddr,
) -> bool {
    REDELEGATIONS_BY_DST
        .prefix((&dst.0, &delegator.0))
        .keys_raw(storage, None, None, Order::Ascending)
        .next()
        .is_some()
}

/// Returns a new ID for an unbonding operation, starting at 1.
pub fn next_unbonding_id(storage: &mut dyn Storage) -> StdResult<u64> {
    let id = LAST_UNBONDING_ID.may_load(storage)?.unwrap_or_default() + 1;
    LAST_UNBONDING_ID.save(storage, &id)?;
    Ok(id)
}

fn push<K, T>(
    storage: &mut dyn Storage,
    queue: &Map<K, Vec<T>>,
    key: K,
    entry: T,
) -> StdResult<()>
where
    K: for<'a> PrimaryKey<'a> + Copy,
    T: Serialize + DeserializeOwned,
{
    let mut list = queue.may_load(storage, key)?.unwrap_or_default();
    list.push(entry);
    queue.save(storage, key, &list)
}

pub fn queue_unbonding(
    storage: &mut dyn Storage,
    ubd: &UnbondingDelegation,
    completion: Timestamp,
) -> StdResult<()> {
    let entry = (ubd.delegator.clone(), ubd.validator.clone());
    push(storage, &UNBONDING_QUEUE, completion.nanos(), entry)
}

pub fn queue_redelegation(
    storage: &mut dyn Storage,
    red: &Redelegation,
    completion: Timestamp,
) -> StdResult<()> {
    let entry = (
        red.delegator.clone(),
        red.validator_src.clone(),
        red.validator_dst.clone(),
    );
    push(storage, &REDELEGATION_QUEUE, completion.nanos(), entry)
}

fn validator_queue_key(validator: &Validator) -> (u64, i64) {
    (validator.unbonding_time.nanos(), validator.unbonding_height)
}

/// Queues an unbonding validator under its completion time and height.
pub fn queue_validator(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    let key = validator_queue_key(validator);
    push(storage, &VALIDATOR_QUEUE, key, validator.operator.clone())
}

pub fn unqueue_validator(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    let key = validator_queue_key(validator);
    let mut list = VALIDATOR_QUEUE.may_load(storage, key)?.unwrap_or_default();
    list.retain(|operator| *operator != validator.operator);
    save_list(storage, &VALIDATOR_QUEUE, key, &list)
}

/// An empty list has no record.
fn save_list<K, T>(
    storage: &mut dyn Storage,
    queue: &Map<K, Vec<T>>,
    key: K,
    list: &Vec<T>,
) -> StdResult<()>
where
    K: for<'a> PrimaryKey<'a>,
    T: Serialize + DeserializeOwned,
{
    if list.is_empty() {
        queue.remove(storage, key);
        Ok(())
    } else {
        queue.save(storage, key, list)
    }
}

/// Takes the first `limit` entries out of a queue, up to and including the
/// list at `last`.
fn take<K, T>(
    storage: &mut dyn Storage,
    queue: &Map<K, Vec<T>>,
    last: K,
    limit: usize,
) -> StdResult<Vec<T>>
where
    K: for<'a> PrimaryKey<'a> + KeyDeserialize<Output = K> + Copy + 'static,
    T: Serialize + DeserializeOwned,
{
    let mut taken = vec![];
    let mut touched = vec![];
    let max = Some(Bound::inclusive(last));
    for record in queue.range(storage, None, max, Order::Ascending) {
        let (key, mut list) = record?;
        let count = list.len().min(limit - taken.len());
        taken.extend(list.drain(..count));
        touched.push((key, list));
        if taken.len() == limit {
            break;
        }
    }
    for (key, list) in touched {
        save_list(storage, queue, key, &list)?;
    }
    Ok(taken)
}

pub fn take_validators(
    storage: &mut dyn Storage,
    now: Timestamp,
    height: i64,
    limit: usize,
) -> StdResult<Vec<ValAddr>> {
    take(storage, &VALIDATOR_QUEUE, (now.nanos(), height), limit)
}

pub fn take_unbondings(
    storage: &mut dyn Storage,
    now: Timestamp,
    limit: usize,
) -> StdResult<Vec<(AccAddr, ValAddr)>> {
    take(storage, &UNBONDING_QUEUE, now.nanos(), limit)
}

pub fn take_redelegations(
    storage: &mut dyn Storage,
    now: Timestamp,
    limit: usize,
) -> StdResult<Vec<(AccAddr, ValAddr, ValAddr)>> {
    take(storage, &REDELEGATION_QUEUE, now.nanos(), limit)
}

/// The set that consensus holds after the last block, by operator.
pub fn last_powers(storage: &dyn Storage) -> StdResult<BTreeMap<ValAddr, i64>> {
    LAST_POWERS
        .range(storage, None, None, Order::Ascending)
        .map(|record| record.map(|(operator, power)| (ValAddr(operator), power)))
        .collect()
}

pub fn set_last_validator_power(
    storage: &mut dyn Storage,
    operator: &ValAddr,
    power: Option<i64>,
) {
    match power {
        Some(power) => saved(LAST_POWERS.save(storage, &operator.0, &power)),
        None => LAST_POWERS.remove(storage, &operator.0),
    }
}

pub fn set_last_total_power(storage: &mut dyn Storage, power: u128) {
    saved(LAST_TOTAL_POWER.save(storage, &power.into()))
}

#[cfg(test)]
#[path = "state_test.rs"]
mod tests;
