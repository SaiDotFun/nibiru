use nibiru_std::cw::{Coin, StdError, Timestamp, Uint128};
use nibiru_std::legacy_dec::LegacyDec;

use crate::ctx::Ctx;
use crate::error::{ContractError, ContractResult};
use crate::msg::{Effect, Hook};
use crate::state;
use crate::time::rfc3339;
use crate::types::{
    whole_tokens, AccAddr, Delegation, Params, Pool, Redelegation,
    RedelegationEntry, UnbondingDelegation, UnbondingEntry, ValAddr, Validator,
};
use crate::validator;

/// Where newly delegated tokens are now.
#[derive(Clone, Copy, PartialEq)]
pub enum Source {
    Account,
    Pool(Pool),
}

fn positive(amount: &Coin, error: &str) -> ContractResult<()> {
    if amount.amount.is_zero() {
        return Err(ContractError::InvalidRequest(error.to_string()));
    }
    Ok(())
}

fn existing(ctx: &Ctx, operator: &ValAddr) -> ContractResult<Validator> {
    state::validator(ctx.storage, operator)?
        .ok_or(ContractError::NoValidatorFound)
}

/// Adds tokens to a validator and gives the delegator shares for them. Pass
/// the validator exactly as stored.
pub fn delegate(
    ctx: &mut Ctx,
    delegator: AccAddr,
    amount: Uint128,
    source: Source,
    mut validator: Validator,
) -> ContractResult<LegacyDec> {
    if validator.invalid_ex_rate() {
        return Err(ContractError::DelegatorShareExRateInvalid);
    }
    let found =
        state::delegation(ctx.storage, &delegator, &validator.operator)?;
    ctx.hook(match &found {
        Some(delegation) => Hook::BeforeDelegationSharesModified {
            delegator: delegator.clone(),
            validator: (&validator).into(),
            shares: delegation.shares,
        },
        None => Hook::BeforeDelegationCreated {
            delegator: delegator.clone(),
            validator: (&validator).into(),
        },
    });

    let pool = validator.pool();
    match source {
        Source::Account => {
            let amount = ctx.coin(amount);
            ctx.effects.push(Effect::DelegateCoins {
                delegator: delegator.clone(),
                pool,
                amount,
            });
        }
        Source::Pool(from) if from != pool => ctx.move_pool(pool, amount),
        Source::Pool(_) => {}
    }

    state::remove_power_index(ctx.storage, &validator)?;
    let issued = validator.add_tokens(amount)?;
    state::set_validator(ctx.storage, &validator);
    state::set_power_index(ctx.storage, &validator)?;

    let mut delegation = found.unwrap_or_else(|| Delegation {
        delegator,
        validator: validator.operator.clone(),
        shares: LegacyDec::ZERO,
    });
    delegation.shares = delegation.shares.add(issued)?;
    save_delegation(ctx, delegation, &validator);
    Ok(issued)
}

fn save_delegation(
    ctx: &mut Ctx,
    delegation: Delegation,
    validator: &Validator,
) {
    state::set_delegation(ctx.storage, &delegation);
    ctx.hook(Hook::AfterDelegationModified {
        delegator: delegation.delegator,
        validator: validator.into(),
        shares: delegation.shares,
    });
}

/// Takes shares from a delegation and returns the tokens they were worth. The
/// tokens stay in the validator's pool, and the caller decides where they go.
/// The validator is `None` if this removed it.
pub fn unbond(
    ctx: &mut Ctx,
    delegator: &AccAddr,
    operator: &ValAddr,
    shares: LegacyDec,
) -> ContractResult<(Uint128, Option<Validator>)> {
    let mut delegation = state::delegation(ctx.storage, delegator, operator)?
        .ok_or(ContractError::NoDelegatorForAddress)?;
    let mut validator = existing(ctx, operator)?;
    ctx.hook(Hook::BeforeDelegationSharesModified {
        delegator: delegator.clone(),
        validator: (&validator).into(),
        shares: delegation.shares,
    });
    if delegation.shares < shares {
        return Err(ContractError::NotEnoughDelegationShares(
            delegation.shares.to_string(),
        ));
    }
    delegation.shares = delegation.shares.sub(shares)?;

    // An operator who drops below their promised minimum goes to jail.
    if delegator.0 == operator.0
        && !validator.jailed
        && whole_tokens(validator.tokens_from_shares(delegation.shares)?)?
            < validator.min_self_delegation
    {
        validator::jail(ctx, &mut validator)?;
    }

    if delegation.shares.is_zero() {
        state::remove_delegation(ctx.storage, &delegation);
    } else {
        // Go runs this hook before the validator loses the tokens.
        save_delegation(ctx, delegation, &validator);
    }

    state::remove_power_index(ctx.storage, &validator)?;
    let amount = validator.remove_shares(shares)?;
    if validator.delegator_shares.is_zero() && validator.is_unbonded() {
        validator::remove(ctx, &validator)?;
        return Ok((amount, None));
    }
    state::set_validator(ctx.storage, &validator);
    state::set_power_index(ctx.storage, &validator)?;
    Ok((amount, Some(validator)))
}

/// The shares to remove for an amount of tokens.
fn unbond_shares(
    ctx: &Ctx,
    delegator: &AccAddr,
    operator: &ValAddr,
    amount: Uint128,
) -> ContractResult<LegacyDec> {
    let validator = existing(ctx, operator)?;
    let delegation = state::delegation(ctx.storage, delegator, operator)?
        .ok_or(ContractError::NoDelegation)?;
    let shares = validator.shares_from_tokens(amount)?;
    if validator.shares_from_tokens_truncated(amount)? > delegation.shares {
        return Err(ContractError::InvalidRequest(
            "invalid shares amount".to_string(),
        ));
    }
    // Rounding can ask for slightly more than the delegation holds.
    Ok(shares.min(delegation.shares))
}

fn unbonding_end(ctx: &Ctx, params: &Params) -> ContractResult<Timestamp> {
    ctx.time
        .nanos()
        .checked_add(params.unbonding_time.u64())
        .map(Timestamp::from_nanos)
        .ok_or_else(|| StdError::generic_err("time overflow").into())
}

pub fn msg_delegate(
    ctx: &mut Ctx,
    delegator: AccAddr,
    operator: ValAddr,
    amount: Coin,
) -> ContractResult<()> {
    positive(&amount, "invalid delegation amount")?;
    let validator = existing(ctx, &operator)?;
    ctx.require_bond_denom(&amount)?;
    let shares = delegate(
        ctx,
        delegator.clone(),
        amount.amount,
        Source::Account,
        validator,
    )?;
    ctx.event(
        "delegate",
        &[
            ("validator", operator.to_string()),
            ("delegator", delegator.to_string()),
            ("amount", amount.to_string()),
            ("new_shares", shares.to_string()),
        ],
    );
    Ok(())
}

pub fn undelegate(
    ctx: &mut Ctx,
    params: &Params,
    delegator: AccAddr,
    operator: ValAddr,
    amount: Coin,
) -> ContractResult<Timestamp> {
    positive(&amount, "invalid shares amount")?;
    let shares = unbond_shares(ctx, &delegator, &operator, amount.amount)?;
    ctx.require_bond_denom(&amount)?;
    let mut ubd =
        state::unbonding_delegation(ctx.storage, &delegator, &operator)?
            .unwrap_or_else(|| UnbondingDelegation {
                delegator: delegator.clone(),
                validator: operator.clone(),
                entries: vec![],
            });
    if ubd.entries.len() >= params.max_entries as usize {
        return Err(ContractError::MaxUnbondingDelegationEntries);
    }

    let (balance, validator) = unbond(ctx, &delegator, &operator, shares)?;
    if validator.is_some_and(|v| v.is_bonded()) {
        ctx.move_pool(Pool::NotBonded, balance);
    }

    let completion_time = unbonding_end(ctx, params)?;
    ubd.add_entry(UnbondingEntry {
        creation_height: ctx.height,
        completion_time,
        initial_balance: balance,
        balance,
        unbonding_id: state::next_unbonding_id(ctx.storage)?,
    })?;
    state::save_unbonding_delegation(ctx.storage, &ubd);
    state::queue_unbonding(ctx.storage, &ubd, completion_time)?;
    ctx.event(
        "unbond",
        &[
            ("validator", operator.to_string()),
            ("amount", amount.to_string()),
            ("delegator", delegator.to_string()),
            ("completion_time", rfc3339(Some(completion_time))),
        ],
    );
    Ok(completion_time)
}

/// Returns when the redelegation completes, or `None` if it already has.
pub fn begin_redelegate(
    ctx: &mut Ctx,
    params: &Params,
    delegator: AccAddr,
    src: ValAddr,
    dst: ValAddr,
    amount: Coin,
) -> ContractResult<Option<Timestamp>> {
    positive(&amount, "invalid shares amount")?;
    let shares = unbond_shares(ctx, &delegator, &src, amount.amount)?;
    ctx.require_bond_denom(&amount)?;
    if src == dst {
        return Err(ContractError::SelfRedelegation);
    }
    let dst_validator = state::validator(ctx.storage, &dst)?
        .ok_or(ContractError::BadRedelegationDst)?;
    let source_pool = existing(ctx, &src)?.pool();
    // Stake that is still slashable for one validator cannot move twice.
    if state::has_receiving_redelegation(ctx.storage, &delegator, &src) {
        return Err(ContractError::TransitiveRedelegation);
    }
    let mut red = state::redelegation(ctx.storage, &delegator, &src, &dst)?
        .unwrap_or_else(|| Redelegation {
            delegator: delegator.clone(),
            validator_src: src.clone(),
            validator_dst: dst.clone(),
            entries: vec![],
        });
    if red.entries.len() >= params.max_entries as usize {
        return Err(ContractError::MaxRedelegationEntries);
    }

    let (balance, src_validator) = unbond(ctx, &delegator, &src, shares)?;
    if balance.is_zero() {
        return Err(ContractError::TinyRedelegationAmount);
    }
    let shares_dst = delegate(
        ctx,
        delegator.clone(),
        balance,
        Source::Pool(source_pool),
        dst_validator,
    )?;

    let completion = match src_validator {
        Some(v) if v.is_unbonded() => None,
        Some(v) if v.is_unbonding() => {
            Some((v.unbonding_time, v.unbonding_height))
        }
        // Bonded, or removed just now. Go waits the full period for both.
        _ => Some((unbonding_end(ctx, params)?, ctx.height)),
    };
    if let Some((completion_time, creation_height)) = completion {
        red.entries.push(RedelegationEntry {
            creation_height,
            completion_time,
            initial_balance: balance,
            shares_dst,
            unbonding_id: state::next_unbonding_id(ctx.storage)?,
        });
        state::save_redelegation(ctx.storage, &red);
        state::queue_redelegation(ctx.storage, &red, completion_time)?;
    }

    let completion_time = completion.map(|(time, _)| time);
    ctx.event(
        "redelegate",
        &[
            ("source_validator", src.to_string()),
            ("destination_validator", dst.to_string()),
            ("amount", amount.to_string()),
            ("completion_time", rfc3339(completion_time)),
        ],
    );
    Ok(completion_time)
}

pub fn cancel_unbonding(
    ctx: &mut Ctx,
    delegator: AccAddr,
    operator: ValAddr,
    amount: Coin,
    creation_height: i64,
) -> ContractResult<()> {
    positive(&amount, "invalid amount")?;
    if creation_height <= 0 {
        return Err(ContractError::InvalidRequest("invalid height".to_string()));
    }
    ctx.require_bond_denom(&amount)?;
    let validator = existing(ctx, &operator)?;
    if validator.invalid_ex_rate() {
        return Err(ContractError::DelegatorShareExRateInvalid);
    }
    if validator.jailed {
        return Err(ContractError::ValidatorJailed);
    }
    let mut ubd =
        state::unbonding_delegation(ctx.storage, &delegator, &operator)?
            .ok_or_else(|| {
                // Go returns a gRPC status here, which has no error code.
                StdError::generic_err(format!(
                    "unbonding delegation with delegator {delegator} not found \
                     for validator {operator}"
                ))
            })?;
    let index = ubd
        .entries
        .iter()
        .position(|entry| entry.creation_height == creation_height)
        .ok_or_else(|| {
            ContractError::NotFound(format!(
                "unbonding delegation entry is not found at block height \
                 {creation_height}"
            ))
        })?;
    let entry = &mut ubd.entries[index];
    if entry.balance < amount.amount {
        return Err(ContractError::InvalidRequest(
            "amount is greater than the unbonding delegation entry balance"
                .to_string(),
        ));
    }
    if entry.completion_time < ctx.time {
        return Err(ContractError::InvalidRequest(
            "unbonding delegation is already processed".to_string(),
        ));
    }
    entry.balance -= amount.amount;
    if entry.balance.is_zero() {
        ubd.entries.remove(index);
    } else {
        entry.initial_balance -= amount.amount;
    }

    delegate(
        ctx,
        delegator.clone(),
        amount.amount,
        Source::Pool(Pool::NotBonded),
        validator,
    )?;
    state::save_unbonding_delegation(ctx.storage, &ubd);
    ctx.event(
        "cancel_unbonding_delegation",
        &[
            ("amount", amount.to_string()),
            ("validator", operator.to_string()),
            ("delegator", delegator.to_string()),
            ("creation_height", creation_height.to_string()),
        ],
    );
    Ok(())
}
