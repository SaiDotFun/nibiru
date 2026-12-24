use nibiru_std::cw::{Coin, StdError, Timestamp, Uint128};
use nibiru_std::legacy_dec::LegacyDec;

use crate::ctx::Ctx;
use crate::delegation::{self, Source};
use crate::error::{ContractError, ContractResult};
use crate::msg::Hook;
use crate::state;
use crate::types::{
    cons_addr, Commission, CommissionRates, Description, Params, ValAddr,
    Validator,
};

fn invalid(text: &str) -> ContractError {
    ContractError::InvalidRequest(text.to_string())
}

#[allow(clippy::too_many_arguments)]
pub fn create(
    ctx: &mut Ctx,
    params: &Params,
    operator: ValAddr,
    pubkey: [u8; 32],
    description: Description,
    rates: CommissionRates,
    min_self_delegation: Uint128,
    value: Coin,
) -> ContractResult<()> {
    if value.amount.is_zero() {
        return Err(invalid("invalid delegation amount"));
    }
    if description == Description::default() {
        return Err(invalid("empty description"));
    }
    rates.validate()?;
    if min_self_delegation.is_zero() {
        return Err(invalid("minimum self delegation must be a positive integer"));
    }
    if value.amount < min_self_delegation {
        return Err(ContractError::SelfDelegationBelowMinimum);
    }
    if rates.rate < params.min_commission_rate {
        return Err(ContractError::CommissionLtMinRate);
    }
    if state::validator(ctx.storage, &operator)?.is_some() {
        return Err(ContractError::ValidatorOwnerExists);
    }
    let cons_addr = cons_addr(&pubkey);
    if state::validator_by_cons_addr(ctx.storage, &cons_addr)?.is_some() {
        return Err(ContractError::ValidatorPubKeyExists);
    }
    ctx.require_bond_denom(&value)?;
    description.ensure_length()?;

    let commission = Commission {
        commission_rates: rates,
        update_time: ctx.time,
    };
    let validator = Validator::new(
        operator,
        pubkey,
        description,
        commission,
        min_self_delegation,
    );
    state::set_validator(ctx.storage, &validator);
    state::set_cons_addr_index(ctx.storage, &validator);
    ctx.hook(Hook::AfterValidatorCreated {
        validator: validator.operator.clone(),
        consensus_pubkey: pubkey.into(),
    });

    // The self-delegation also puts the validator in the power index.
    let operator = validator.operator.to_string();
    let account = validator.operator.account();
    delegation::delegate(ctx, account, value.amount, Source::Account, validator)?;
    ctx.event(
        "create_validator",
        &[("validator", operator), ("amount", value.to_string())],
    );
    Ok(())
}

pub fn edit(
    ctx: &mut Ctx,
    params: &Params,
    operator: ValAddr,
    description: Description,
    commission_rate: Option<LegacyDec>,
    min_self_delegation: Option<Uint128>,
) -> ContractResult<()> {
    if description == Description::default() {
        return Err(invalid("empty description"));
    }
    if min_self_delegation.is_some_and(|min| min.is_zero()) {
        return Err(invalid("minimum self delegation must be a positive integer"));
    }
    if commission_rate
        .is_some_and(|rate| rate.is_negative() || rate > LegacyDec::ONE)
    {
        return Err(invalid(
            "commission rate must be between 0 and 1 (inclusive)",
        ));
    }

    let mut validator = state::validator(ctx.storage, &operator)?
        .ok_or(ContractError::NoValidatorFound)?;
    validator.description = validator.description.update(description)?;
    if let Some(rate) = commission_rate {
        validator.commission.validate_new_rate(rate, ctx.time)?;
        if rate < params.min_commission_rate {
            // Go returns a plain error here, not ErrCommissionLTMinRate.
            return Err(StdError::generic_err(format!(
                "cannot set validator commission to less than minimum rate of {}",
                params.min_commission_rate
            ))
            .into());
        }
        validator.commission.commission_rates.rate = rate;
        validator.commission.update_time = ctx.time;
    }
    if let Some(min) = min_self_delegation {
        if min <= validator.min_self_delegation {
            return Err(ContractError::MinSelfDelegationDecreased);
        }
        if min > validator.tokens {
            return Err(ContractError::SelfDelegationBelowMinimum);
        }
        validator.min_self_delegation = min;
    }
    state::set_validator(ctx.storage, &validator);
    ctx.event(
        "edit_validator",
        &[
            ("commission_rate", commission_yaml(&validator.commission)),
            (
                "min_self_delegation",
                validator.min_self_delegation.to_string(),
            ),
        ],
    );
    Ok(())
}

/// `Commission.String()`, which the edit event has always carried.
fn commission_yaml(commission: &Commission) -> String {
    let rates = &commission.commission_rates;
    format!(
        "commission_rates:\n  max_change_rate: \"{}\"\n  max_rate: \"{}\"\n  \
         rate: \"{}\"\nupdate_time: \"{}\"\n",
        rates.max_change_rate,
        rates.max_rate,
        rates.rate,
        rfc3339_nano(commission.update_time),
    )
}

fn rfc3339_nano(time: Timestamp) -> String {
    let text = crate::time::sortable(time);
    format!("{}Z", text.trim_end_matches('0').trim_end_matches('.'))
}

/// Jails a validator, which takes it out of the power index.
pub fn jail(ctx: &mut Ctx, validator: &mut Validator) -> ContractResult<()> {
    if validator.jailed {
        return Err(StdError::generic_err(format!(
            "cannot jail already jailed validator {}",
            validator.operator
        ))
        .into());
    }
    validator.jailed = true;
    state::set_validator(ctx.storage, validator);
    Ok(state::remove_power_index(ctx.storage, validator)?)
}

pub fn unjail(ctx: &mut Ctx, validator: &mut Validator) -> ContractResult<()> {
    if !validator.jailed {
        return Err(StdError::generic_err(format!(
            "cannot unjail already unjailed validator {}",
            validator.operator
        ))
        .into());
    }
    validator.jailed = false;
    state::set_validator(ctx.storage, validator);
    Ok(state::set_power_index(ctx.storage, validator)?)
}

/// Deletes an unbonded validator that has no delegations left.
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
