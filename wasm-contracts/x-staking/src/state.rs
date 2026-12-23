//! Storage layout: the same keys and value bytes as the Go x/staking store,
//! except that index records hold one byte. Wasm storage refuses empty values.
//! Only their keys are ever read, so records copied from Go still work.
//!
//! The Go keeper can therefore read this contract's store directly, and
//! activation copies records without converting them. Four Go record kinds have
//! no reader left and are not written here: the unbonding ID index and type
//! (0x38, 0x39), historical info (0x50) and the last validator updates (0x61).
//!
//! | Prefix | Rest of the key | Value |
//! |---|---|---|
//! | 0x11 | operator | last bonded power, Int64Value |
//! | 0x12 | | last total power, IntProto |
//! | 0x21 | operator | [`Validator`] |
//! | 0x22 | consensus address | operator bytes |
//! | 0x23 | power u64, inverted operator | operator bytes |
//! | 0x31 | delegator, validator | [`Delegation`] |
//! | 0x32 | delegator, validator | [`UnbondingDelegation`] |
//! | 0x33 | validator, delegator | one byte (Go: empty) |
//! | 0x34 | delegator, source, destination | [`Redelegation`] |
//! | 0x35 | source, delegator, destination | one byte (Go: empty) |
//! | 0x36 | destination, delegator, source | one byte (Go: empty) |
//! | 0x37 | | last unbonding ID, u64 |
//! | 0x41 | time | DvPairs |
//! | 0x42 | time | DvvTriplets |
//! | 0x43 | time length u64, time, height u64 | ValAddresses |
//! | 0x51 | | [`Params`] |
//!
//! Integers are big endian. Each address has a one-byte length in front. Times
//! are text such as `2026-12-23T07:21:00.000000000`.
use nibiru_std::cw::{Order, StdError, StdResult, Storage, Timestamp};
use nibiru_std::proto::cosmos::staking::v1beta1 as pb;
use prost::Message;

use crate::time::sortable;
use crate::types::{
    AccAddr, ConsAddr, Delegation, Params, Record, Redelegation,
    UnbondingDelegation, ValAddr, Validator,
};

pub mod key {
    use super::*;

    pub const LAST_VALIDATOR_POWER: u8 = 0x11;
    pub const LAST_TOTAL_POWER: u8 = 0x12;
    pub const VALIDATOR: u8 = 0x21;
    pub const VALIDATOR_BY_CONS_ADDR: u8 = 0x22;
    pub const VALIDATOR_BY_POWER: u8 = 0x23;
    pub const DELEGATION: u8 = 0x31;
    pub const UNBONDING_DELEGATION: u8 = 0x32;
    pub const UNBONDING_BY_VALIDATOR: u8 = 0x33;
    pub const REDELEGATION: u8 = 0x34;
    pub const REDELEGATION_BY_SRC: u8 = 0x35;
    pub const REDELEGATION_BY_DST: u8 = 0x36;
    pub const UNBONDING_ID: u8 = 0x37;
    pub const UNBONDING_QUEUE: u8 = 0x41;
    pub const REDELEGATION_QUEUE: u8 = 0x42;
    pub const VALIDATOR_QUEUE: u8 = 0x43;
    pub const PARAMS: u8 = 0x51;

    /// A record kind followed by length-prefixed addresses.
    pub fn of(prefix: u8, addresses: &[&[u8]]) -> Vec<u8> {
        let mut key = vec![prefix];
        for address in addresses {
            key.push(address.len() as u8);
            key.extend_from_slice(address);
        }
        key
    }

    /// Splits what follows the prefix byte into its addresses.
    pub fn addresses(key: &[u8]) -> StdResult<Vec<Vec<u8>>> {
        let mut rest = &key[1..];
        let mut out = vec![];
        while let Some((&len, tail)) = rest.split_first() {
            if tail.len() < len as usize {
                return Err(StdError::generic_err("invalid staking key"));
            }
            let (address, next) = tail.split_at(len as usize);
            out.push(address.to_vec());
            rest = next;
        }
        Ok(out)
    }

    /// Sorts by power. Among equals, a reverse scan yields the lowest operator
    /// address first.
    pub fn by_power(validator: &Validator) -> StdResult<Vec<u8>> {
        let operator = &validator.operator.0;
        let mut key = vec![VALIDATOR_BY_POWER];
        key.extend(validator.potential_power()?.to_be_bytes());
        key.push(operator.len() as u8);
        key.extend(operator.iter().map(|byte| !byte));
        Ok(key)
    }

    pub fn time(prefix: u8, time: Timestamp) -> Vec<u8> {
        [&[prefix][..], sortable(time).as_bytes()].concat()
    }

    pub fn validator_queue(time: Timestamp, height: i64) -> Vec<u8> {
        let time = sortable(time);
        [
            &[VALIDATOR_QUEUE][..],
            &(time.len() as u64).to_be_bytes(),
            time.as_bytes(),
            &height.to_be_bytes(),
        ]
        .concat()
    }
}

/// Value of an index record.
const PRESENT: &[u8] = &[1];

fn load<T: Record>(storage: &dyn Storage, key: &[u8]) -> StdResult<Option<T>> {
    storage.get(key).map(|bytes| T::decode(&bytes)).transpose()
}

/// Decodes a protobuf value, or returns the empty message when it is absent.
pub fn load_proto<T: Message + Default>(
    storage: &dyn Storage,
    key: &[u8],
) -> StdResult<T> {
    T::decode(storage.get(key).unwrap_or_default().as_slice())
        .map_err(|e| StdError::generic_err(e.to_string()))
}

/// Every record under a prefix, in ascending key order.
pub fn scan<'a>(
    storage: &'a dyn Storage,
    prefix: &[u8],
) -> Box<dyn Iterator<Item = (Vec<u8>, Vec<u8>)> + 'a> {
    storage.range(Some(prefix), Some(&prefix_end(prefix)), Order::Ascending)
}

/// The first key after a prefix.
pub fn prefix_end(prefix: &[u8]) -> Vec<u8> {
    let mut end = prefix.to_vec();
    while end.last() == Some(&0xff) {
        end.pop();
    }
    // Every record kind is below 0xff, so one byte always remains.
    *end.last_mut().expect("record prefixes are not all 0xff") += 1;
    end
}

pub fn params(storage: &dyn Storage) -> StdResult<Params> {
    load(storage, &[key::PARAMS])?
        .ok_or_else(|| StdError::not_found("staking params"))
}

pub fn set_params(storage: &mut dyn Storage, params: &Params) {
    storage.set(&[key::PARAMS], &params.encode());
}

pub fn validator(
    storage: &dyn Storage,
    operator: &ValAddr,
) -> StdResult<Option<Validator>> {
    load(storage, &key::of(key::VALIDATOR, &[&operator.0]))
}

pub fn must_validator(
    storage: &dyn Storage,
    operator: &ValAddr,
) -> StdResult<Validator> {
    validator(storage, operator)?
        .ok_or_else(|| StdError::not_found(format!("validator {operator}")))
}

pub fn operator_by_cons_addr(
    storage: &dyn Storage,
    cons_addr: &ConsAddr,
) -> Option<ValAddr> {
    storage
        .get(&key::of(key::VALIDATOR_BY_CONS_ADDR, &[&cons_addr.0]))
        .map(ValAddr)
}

pub fn validator_by_cons_addr(
    storage: &dyn Storage,
    cons_addr: &ConsAddr,
) -> StdResult<Option<Validator>> {
    match operator_by_cons_addr(storage, cons_addr) {
        Some(operator) => validator(storage, &operator),
        None => Ok(None),
    }
}

/// Writes the validator record only. See [`set_power_index`].
pub fn set_validator(storage: &mut dyn Storage, validator: &Validator) {
    storage.set(
        &key::of(key::VALIDATOR, &[&validator.operator.0]),
        &validator.encode(),
    );
}

pub fn set_cons_addr_index(storage: &mut dyn Storage, validator: &Validator) {
    storage.set(
        &key::of(key::VALIDATOR_BY_CONS_ADDR, &[&validator.cons_addr().0]),
        &validator.operator.0,
    );
}

/// Indexes the validator by power. Jailed validators stay out.
pub fn set_power_index(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    if !validator.jailed {
        storage.set(&key::by_power(validator)?, &validator.operator.0);
    }
    Ok(())
}

/// Call this with the record as it was before its tokens change.
pub fn remove_power_index(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    storage.remove(&key::by_power(validator)?);
    Ok(())
}

/// Removes a validator's record and indexes, except its last bonded power.
pub fn remove_validator_records(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    storage.remove(&key::of(key::VALIDATOR, &[&validator.operator.0]));
    storage.remove(&key::of(
        key::VALIDATOR_BY_CONS_ADDR,
        &[&validator.cons_addr().0],
    ));
    remove_power_index(storage, validator)
}

fn delegation_key(delegator: &AccAddr, validator: &ValAddr) -> Vec<u8> {
    key::of(key::DELEGATION, &[&delegator.0, &validator.0])
}

pub fn delegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    validator: &ValAddr,
) -> StdResult<Option<Delegation>> {
    load(storage, &delegation_key(delegator, validator))
}

pub fn set_delegation(storage: &mut dyn Storage, delegation: &Delegation) {
    storage.set(
        &delegation_key(&delegation.delegator, &delegation.validator),
        &delegation.encode(),
    );
}

pub fn remove_delegation(storage: &mut dyn Storage, delegation: &Delegation) {
    storage.remove(&delegation_key(
        &delegation.delegator,
        &delegation.validator,
    ));
}

pub fn unbonding_delegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    validator: &ValAddr,
) -> StdResult<Option<UnbondingDelegation>> {
    load(
        storage,
        &key::of(key::UNBONDING_DELEGATION, &[&delegator.0, &validator.0]),
    )
}

/// Writes the record and its index, or removes both when no entry is left.
pub fn save_unbonding_delegation(
    storage: &mut dyn Storage,
    ubd: &UnbondingDelegation,
) {
    let (delegator, validator) = (&ubd.delegator.0, &ubd.validator.0);
    let record = key::of(key::UNBONDING_DELEGATION, &[delegator, validator]);
    let index = key::of(key::UNBONDING_BY_VALIDATOR, &[validator, delegator]);
    if ubd.entries.is_empty() {
        storage.remove(&record);
        storage.remove(&index);
    } else {
        storage.set(&record, &ubd.encode());
        storage.set(&index, PRESENT);
    }
}

/// In the order slashing visits them.
pub fn unbonding_delegations_from(
    storage: &dyn Storage,
    validator: &ValAddr,
) -> StdResult<Vec<UnbondingDelegation>> {
    scan(
        storage,
        &key::of(key::UNBONDING_BY_VALIDATOR, &[&validator.0]),
    )
    .map(|(index, _)| {
        let delegator = AccAddr(key::addresses(&index)?.swap_remove(1));
        unbonding_delegation(storage, &delegator, validator)?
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
    load(
        storage,
        &key::of(key::REDELEGATION, &[&delegator.0, &src.0, &dst.0]),
    )
}

/// Writes the record and its indexes, or removes them when no entry is left.
pub fn save_redelegation(storage: &mut dyn Storage, red: &Redelegation) {
    let (delegator, src, dst) =
        (&red.delegator.0, &red.validator_src.0, &red.validator_dst.0);
    let record = key::of(key::REDELEGATION, &[delegator, src, dst]);
    let by_src = key::of(key::REDELEGATION_BY_SRC, &[src, delegator, dst]);
    let by_dst = key::of(key::REDELEGATION_BY_DST, &[dst, delegator, src]);
    if red.entries.is_empty() {
        storage.remove(&record);
        storage.remove(&by_src);
        storage.remove(&by_dst);
    } else {
        storage.set(&record, &red.encode());
        storage.set(&by_src, PRESENT);
        storage.set(&by_dst, PRESENT);
    }
}

/// In the order slashing visits them.
pub fn redelegations_from(
    storage: &dyn Storage,
    src: &ValAddr,
) -> StdResult<Vec<Redelegation>> {
    scan(storage, &key::of(key::REDELEGATION_BY_SRC, &[&src.0]))
        .map(|(index, _)| {
            let mut parts = key::addresses(&index)?;
            let dst = ValAddr(parts.swap_remove(2));
            let delegator = AccAddr(parts.swap_remove(1));
            redelegation(storage, &delegator, src, &dst)?
                .ok_or_else(|| StdError::not_found("redelegation"))
        })
        .collect()
}

pub fn has_receiving_redelegation(
    storage: &dyn Storage,
    delegator: &AccAddr,
    dst: &ValAddr,
) -> bool {
    scan(
        storage,
        &key::of(key::REDELEGATION_BY_DST, &[&dst.0, &delegator.0]),
    )
    .next()
    .is_some()
}

/// Returns a new ID for an unbonding operation, starting at 1.
pub fn next_unbonding_id(storage: &mut dyn Storage) -> StdResult<u64> {
    let last = match storage.get(&[key::UNBONDING_ID]) {
        Some(bytes) => u64::from_be_bytes(
            bytes
                .try_into()
                .map_err(|_| StdError::generic_err("invalid unbonding ID"))?,
        ),
        None => 0,
    };
    let id = last + 1;
    storage.set(&[key::UNBONDING_ID], &id.to_be_bytes());
    Ok(id)
}

pub fn queue_unbonding(
    storage: &mut dyn Storage,
    ubd: &UnbondingDelegation,
    completion: Timestamp,
) -> StdResult<()> {
    let key = key::time(key::UNBONDING_QUEUE, completion);
    let mut slice: pb::DvPairs = load_proto(storage, &key)?;
    slice.pairs.push(pb::DvPair {
        delegator_address: ubd.delegator.to_string(),
        validator_address: ubd.validator.to_string(),
    });
    storage.set(&key, &slice.encode_to_vec());
    Ok(())
}

pub fn queue_redelegation(
    storage: &mut dyn Storage,
    red: &Redelegation,
    completion: Timestamp,
) -> StdResult<()> {
    let key = key::time(key::REDELEGATION_QUEUE, completion);
    let mut slice: pb::DvvTriplets = load_proto(storage, &key)?;
    slice.triplets.push(pb::DvvTriplet {
        delegator_address: red.delegator.to_string(),
        validator_src_address: red.validator_src.to_string(),
        validator_dst_address: red.validator_dst.to_string(),
    });
    storage.set(&key, &slice.encode_to_vec());
    Ok(())
}

/// Power in the validator set of the last block, or `None` if not in it.
pub fn last_validator_power(
    storage: &dyn Storage,
    operator: &ValAddr,
) -> StdResult<Option<i64>> {
    storage
        .get(&key::of(key::LAST_VALIDATOR_POWER, &[&operator.0]))
        .map(|bytes| {
            // prost encodes a bare i64 as google.protobuf.Int64Value.
            i64::decode(bytes.as_slice())
                .map_err(|e| StdError::generic_err(e.to_string()))
        })
        .transpose()
}

pub fn set_last_validator_power(
    storage: &mut dyn Storage,
    operator: &ValAddr,
    power: Option<i64>,
) {
    let key = key::of(key::LAST_VALIDATOR_POWER, &[&operator.0]);
    match power {
        Some(power) => storage.set(&key, &power.encode_to_vec()),
        None => storage.remove(&key),
    }
}

pub fn set_last_total_power(storage: &mut dyn Storage, power: u128) {
    // IntProto and StringValue share one encoding: string field 1.
    storage.set(&[key::LAST_TOTAL_POWER], &power.to_string().encode_to_vec());
}

#[cfg(test)]
#[path = "state_test.rs"]
mod tests;
