//! The queues that finish unbonding validators, unbonding delegations and
//! redelegations when their time comes.
//!
//! Go drains every mature list in one block. Here a block finishes at most
//! [`MAX_MATURE_PER_BLOCK`] entries of each queue and leaves the rest, in
//! order, for the next block.

use nibiru_std::cw::{Order, StdError, StdResult, Storage, Uint128};
use nibiru_std::proto::cosmos::staking::v1beta1 as pb;
use prost::Message;

use crate::ctx::Ctx;
use crate::error::ContractResult;
use crate::msg::Effect;
use crate::state::{self, key};
use crate::types::{BondStatus, ValAddr, Validator};
use crate::validator;

/// Entries of each queue finished per block.
pub const MAX_MATURE_PER_BLOCK: usize = 100;

/// Queues an unbonding validator under its completion time and height.
pub(crate) fn queue_validator(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    let key = validator_key(validator);
    let mut slice: pb::ValAddresses = state::load_proto(storage, &key)?;
    slice.addresses.push(validator.operator.to_string());
    storage.set(&key, &slice.encode_to_vec());
    Ok(())
}

pub(crate) fn unqueue_validator(
    storage: &mut dyn Storage,
    validator: &Validator,
) -> StdResult<()> {
    let key = validator_key(validator);
    let mut slice: pb::ValAddresses = state::load_proto(storage, &key)?;
    let operator = validator.operator.to_string();
    slice.addresses.retain(|address| *address != operator);
    save_slice(storage, &key, &slice);
    Ok(())
}

fn validator_key(validator: &Validator) -> Vec<u8> {
    key::validator_queue(validator.unbonding_time, validator.unbonding_height)
}

/// An empty message encodes to no bytes, and an empty list has no record.
fn save_slice(storage: &mut dyn Storage, key: &[u8], slice: &impl Message) {
    let bytes = slice.encode_to_vec();
    if bytes.is_empty() {
        storage.remove(key);
    } else {
        storage.set(key, &bytes);
    }
}

// Imported lists can exceed the VM's per-value write limit. Keep the
// original bytes until the remaining entries fit in a single write.
const MAX_VALUE_BYTES: usize = 128 * 1024;

fn offset_key(key: &[u8]) -> Vec<u8> {
    [&[key::QUEUE_OFFSET][..], key].concat()
}

/// Takes the first entries out of a queue, up to and including the list at
/// `last`.
fn take_mature<M: Message + Default, T>(
    storage: &mut dyn Storage,
    prefix: u8,
    last: Vec<u8>,
    entries: fn(&mut M) -> &mut Vec<T>,
) -> StdResult<Vec<T>> {
    let mut taken = vec![];
    let mut touched = vec![];
    let end = [last.as_slice(), &[0]].concat();
    for (key, bytes) in
        storage.range(Some(&[prefix]), Some(&end), Order::Ascending)
    {
        let mut slice = M::decode(bytes.as_slice())
            .map_err(|e| StdError::generic_err(e.to_string()))?;
        let offset = if bytes.len() > MAX_VALUE_BYTES {
            state::load_proto::<u32>(storage, &offset_key(&key))? as usize
        } else {
            0
        };
        let list = entries(&mut slice);
        if offset > list.len() {
            return Err(StdError::generic_err("queue offset exceeds list"));
        }
        list.drain(..offset);
        let count = list.len().min(MAX_MATURE_PER_BLOCK - taken.len());
        taken.extend(list.drain(..count));
        touched.push((key, slice, offset, count));
        if taken.len() == MAX_MATURE_PER_BLOCK {
            break;
        }
    }
    for (key, slice, offset, count) in touched {
        if slice.encoded_len() > MAX_VALUE_BYTES {
            storage.set(
                &offset_key(&key),
                &((offset + count) as u32).encode_to_vec(),
            );
        } else {
            save_slice(storage, &key, &slice);
            if offset != 0 {
                storage.remove(&offset_key(&key));
            }
        }
    }
    Ok(taken)
}

/// Finishes what is due: validators, then delegations, then redelegations.
pub(crate) fn finish_mature(ctx: &mut Ctx) -> ContractResult<()> {
    finish_validators(ctx)?;
    finish_unbondings(ctx)?;
    finish_redelegations(ctx)
}

fn finish_validators(ctx: &mut Ctx) -> ContractResult<()> {
    let last = key::validator_queue(ctx.time, ctx.height);
    let mature = take_mature(
        ctx.storage,
        key::VALIDATOR_QUEUE,
        last,
        |slice: &mut pb::ValAddresses| &mut slice.addresses,
    )?;
    for operator in mature {
        let operator: ValAddr = operator.parse()?;
        let mut record = state::must_validator(ctx.storage, &operator)?;
        if !record.is_unbonding() {
            return Err(StdError::generic_err(format!(
                "validator {operator} is queued but not unbonding"
            ))
            .into());
        }
        record.status = BondStatus::Unbonded;
        if record.delegator_shares.is_zero() {
            validator::remove(ctx, &record)?;
        } else {
            state::set_validator(ctx.storage, &record);
        }
    }
    Ok(())
}

fn finish_unbondings(ctx: &mut Ctx) -> ContractResult<()> {
    let last = key::time(key::UNBONDING_QUEUE, ctx.time);
    let mature = take_mature(
        ctx.storage,
        key::UNBONDING_QUEUE,
        last,
        |slice: &mut pb::DvPairs| &mut slice.pairs,
    )?;
    for pair in mature {
        // An earlier queue entry for the same pair may have finished it.
        let Some(mut ubd) = state::unbonding_delegation(
            ctx.storage,
            &pair.delegator_address.parse()?,
            &pair.validator_address.parse()?,
        )?
        else {
            continue;
        };
        let (done, waiting): (Vec<_>, Vec<_>) = ubd
            .entries
            .into_iter()
            .partition(|entry| entry.is_mature(ctx.time));
        ubd.entries = waiting;
        state::save_unbonding_delegation(ctx.storage, &ubd);

        let mut total = Uint128::zero();
        // Slashing can leave an entry with nothing to pay.
        for entry in done.iter().filter(|entry| !entry.balance.is_zero()) {
            total += entry.balance;
            let amount = ctx.coin(entry.balance);
            ctx.effects.push(Effect::UndelegateCoins {
                delegator: ubd.delegator.clone(),
                amount,
            });
        }
        ctx.event(
            "complete_unbonding",
            &[
                ("amount", coins_text(ctx, total)),
                ("validator", pair.validator_address),
                ("delegator", pair.delegator_address),
            ],
        );
    }
    Ok(())
}

fn finish_redelegations(ctx: &mut Ctx) -> ContractResult<()> {
    let last = key::time(key::REDELEGATION_QUEUE, ctx.time);
    let mature = take_mature(
        ctx.storage,
        key::REDELEGATION_QUEUE,
        last,
        |slice: &mut pb::DvvTriplets| &mut slice.triplets,
    )?;
    for triplet in mature {
        // An earlier queue entry for the same triplet may have finished it.
        let Some(mut red) = state::redelegation(
            ctx.storage,
            &triplet.delegator_address.parse()?,
            &triplet.validator_src_address.parse()?,
            &triplet.validator_dst_address.parse()?,
        )?
        else {
            continue;
        };
        let (done, waiting): (Vec<_>, Vec<_>) = red
            .entries
            .into_iter()
            .partition(|entry| entry.is_mature(ctx.time));
        red.entries = waiting;
        state::save_redelegation(ctx.storage, &red);

        let mut total = Uint128::zero();
        for entry in &done {
            total += entry.initial_balance;
        }
        ctx.event(
            "complete_redelegation",
            &[
                ("amount", coins_text(ctx, total)),
                ("delegator", triplet.delegator_address),
                ("source_validator", triplet.validator_src_address),
                ("destination_validator", triplet.validator_dst_address),
            ],
        );
    }
    Ok(())
}

/// `sdk.Coins.String()`, which is empty for a zero amount.
fn coins_text(ctx: &Ctx, amount: Uint128) -> String {
    if amount.is_zero() {
        String::new()
    } else {
        ctx.coin(amount).to_string()
    }
}

#[test]
fn imported_list_drains_in_order_across_blocks() {
    use nibiru_std::cw::testing::MockStorage;
    let mut storage = MockStorage::new();
    let key = vec![key::UNBONDING_QUEUE, 1];
    let slice = pb::DvPairs {
        pairs: (0..1600)
            .map(|n| pb::DvPair {
                delegator_address: format!("{n:048}"),
                validator_address: "v".repeat(48),
            })
            .collect(),
    };
    storage.set(&key, &slice.encode_to_vec());
    for expected in slice.pairs.chunks(MAX_MATURE_PER_BLOCK) {
        let page = take_mature(
            &mut storage,
            key::UNBONDING_QUEUE,
            key.clone(),
            |s: &mut pb::DvPairs| &mut s.pairs,
        )
        .unwrap();
        assert_eq!(page, expected);
        if let Some(bytes) = storage.get(&key) {
            if bytes.len() > MAX_VALUE_BYTES {
                assert_eq!(bytes, slice.encode_to_vec());
            }
        }
    }
    assert!(storage.range(None, None, Order::Ascending).next().is_none());
}
