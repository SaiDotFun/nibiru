//! The queues that finish unbonding validators, unbonding delegations and
//! redelegations when their time comes.
//!
//! Go drains every mature list in one block. Here a block finishes at most
//! [`MAX_MATURE_PER_BLOCK`] entries of each queue and leaves the rest, in
//! order, for the next block.

use nibiru_std::cw::{StdError, Uint128};

use crate::ctx::Ctx;
use crate::error::ContractResult;
use crate::msg::Effect;
use crate::state;
use crate::types::BondStatus;
use crate::validator;

/// Entries of each queue finished per block.
pub const MAX_MATURE_PER_BLOCK: usize = 100;

/// Finishes what is due: validators, then delegations, then redelegations.
pub(crate) fn finish_mature(ctx: &mut Ctx) -> ContractResult<()> {
    finish_validators(ctx)?;
    finish_unbondings(ctx)?;
    finish_redelegations(ctx)
}

fn finish_validators(ctx: &mut Ctx) -> ContractResult<()> {
    let mature = state::take_validators(
        ctx.storage,
        ctx.time,
        ctx.height,
        MAX_MATURE_PER_BLOCK,
    )?;
    for operator in mature {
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
    let mature =
        state::take_unbondings(ctx.storage, ctx.time, MAX_MATURE_PER_BLOCK)?;
    for (delegator, validator) in mature {
        // An earlier queue entry for the same pair may have finished it.
        let Some(mut ubd) =
            state::unbonding_delegation(ctx.storage, &delegator, &validator)?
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
                ("validator", validator.to_string()),
                ("delegator", delegator.to_string()),
            ],
        );
    }
    Ok(())
}

fn finish_redelegations(ctx: &mut Ctx) -> ContractResult<()> {
    let mature =
        state::take_redelegations(ctx.storage, ctx.time, MAX_MATURE_PER_BLOCK)?;
    for (delegator, src, dst) in mature {
        // An earlier queue entry for the same triplet may have finished it.
        let Some(mut red) =
            state::redelegation(ctx.storage, &delegator, &src, &dst)?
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
                ("delegator", delegator.to_string()),
                ("source_validator", src.to_string()),
                ("destination_validator", dst.to_string()),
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
