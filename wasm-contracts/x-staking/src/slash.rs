use nibiru_std::cw::{StdError, StdResult, Uint128};

use crate::ctx::Ctx;
use nibiru_std::legacy_dec::LegacyDec;
use crate::delegation::unbond;
use crate::error::ContractResult;
use crate::msg::Hook;
use crate::state;
use crate::types::{
    ConsAddr, Pool, Redelegation, UnbondingDelegation, POWER_REDUCTION,
};

/// Slashes a validator for a fault at `infraction_height`, when it had
/// `power`. Stake that left since then pays first. Returns the tokens burned
/// from the validator itself.
pub fn slash(
    ctx: &mut Ctx,
    cons_addr: &ConsAddr,
    infraction_height: i64,
    power: i64,
    factor: LegacyDec,
) -> ContractResult<Uint128> {
    let invalid = |text: &str| Err(StdError::generic_err(text).into());
    if factor.is_negative() {
        return invalid("attempted to slash with a negative slash factor");
    }
    if infraction_height > ctx.height {
        return invalid("impossible attempt to slash future infraction");
    }
    let Ok(power) = u128::try_from(power) else {
        return invalid("negative power");
    };
    let mut remaining = LegacyDec::from_int((power * POWER_REDUCTION).into())
        .mul(factor)?
        .truncate_int()?.try_into().map_err(StdError::from)?;

    let Some(mut validator) =
        state::validator_by_cons_addr(ctx.storage, cons_addr)?
    else {
        // Slashed to nothing and removed earlier.
        return Ok(Uint128::zero());
    };
    if validator.is_unbonded() {
        return invalid("should not be slashing unbonded validator");
    }

    if infraction_height < ctx.height {
        let operator = &validator.operator;
        for ubd in state::unbonding_delegations_from(ctx.storage, operator)? {
            let slashed = slash_unbonding(ctx, ubd, infraction_height, factor)?;
            remaining = remaining.saturating_sub(slashed);
        }
        for red in state::redelegations_from(ctx.storage, operator)? {
            let slashed =
                slash_redelegation(ctx, red, infraction_height, factor)?;
            remaining = remaining.saturating_sub(slashed);
        }
    }

    let burned = remaining.min(validator.tokens);
    if !validator.tokens.is_zero() {
        // The share of current stake lost, which distribution records.
        let fraction = LegacyDec::from_int(burned)
            .quo_round_up(LegacyDec::from_int(validator.tokens))?;
        ctx.hook(Hook::BeforeValidatorSlashed {
            validator: (&validator).into(),
            fraction: fraction.min(LegacyDec::ONE),
        });
    }
    state::remove_power_index(ctx.storage, &validator)?;
    validator.tokens -= burned;
    state::set_validator(ctx.storage, &validator);
    state::set_power_index(ctx.storage, &validator)?;
    ctx.burn(validator.pool(), burned);
    Ok(burned)
}

/// Returns what the fault costs these entries, even if they hold less.
fn slash_unbonding(
    ctx: &mut Ctx,
    mut ubd: UnbondingDelegation,
    infraction_height: i64,
    factor: LegacyDec,
) -> StdResult<Uint128> {
    let mut total = Uint128::zero();
    let mut burned = Uint128::zero();
    for entry in &mut ubd.entries {
        if entry.creation_height < infraction_height
            || entry.is_mature(ctx.time)
        {
            continue;
        }
        let slash = factor.mul_int(entry.initial_balance)?.truncate_int()?.try_into().map_err(StdError::from)?;
        total = total.checked_add(slash)?;
        let taken = slash.min(entry.balance);
        entry.balance -= taken;
        burned += taken;
    }
    if !burned.is_zero() {
        state::save_unbonding_delegation(ctx.storage, &ubd);
    }
    ctx.burn(Pool::NotBonded, burned);
    Ok(total)
}

/// Follows redelegated stake to its new validator. Tokens the delegator is
/// already unbonding there pay first, then the delegation.
fn slash_redelegation(
    ctx: &mut Ctx,
    red: Redelegation,
    infraction_height: i64,
    factor: LegacyDec,
) -> ContractResult<Uint128> {
    let (delegator, dst) = (&red.delegator, &red.validator_dst);
    let mut total = Uint128::zero();
    let mut burned_bonded = Uint128::zero();
    let mut burned_not_bonded = Uint128::zero();
    for entry in &red.entries {
        if entry.creation_height < infraction_height
            || entry.is_mature(ctx.time)
        {
            continue;
        }
        let mut slash =
            factor.mul_int(entry.initial_balance)?.truncate_int()?.try_into().map_err(StdError::from)?;
        total = total.checked_add(slash).map_err(StdError::from)?;

        if let Some(mut ubd) =
            state::unbonding_delegation(ctx.storage, delegator, dst)?
        {
            let before = slash;
            for unbonding in &mut ubd.entries {
                if unbonding.creation_height < infraction_height
                    || unbonding.is_mature(ctx.time)
                {
                    continue;
                }
                let taken = slash.min(unbonding.balance);
                slash -= taken;
                unbonding.balance -= taken;
                burned_not_bonded += taken;
            }
            if slash != before {
                state::save_unbonding_delegation(ctx.storage, &ubd);
            }
        }

        let shares = factor.mul(entry.shares_dst)?;
        if shares.is_zero() || slash.is_zero() {
            continue;
        }
        let Some(delegation) =
            state::delegation(ctx.storage, delegator, dst)?
        else {
            continue;
        };
        let (tokens, validator) =
            unbond(ctx, delegator, dst, shares.min(delegation.shares))?;
        let validator = validator.ok_or_else(|| {
            StdError::generic_err("destination validator not found")
        })?;
        match validator.pool() {
            Pool::Bonded => burned_bonded += tokens,
            Pool::NotBonded => burned_not_bonded += tokens,
        }
    }
    ctx.burn(Pool::Bonded, burned_bonded);
    ctx.burn(Pool::NotBonded, burned_not_bonded);
    Ok(total)
}
