//! F1 reward accounting. Rewards per token accumulate over periods, and a
//! period ends whenever a validator's stake changes. A delegation earns its
//! stake times the difference between two periods' accumulated ratios.
use nibiru_std::cw::{
    ensure, Event, Order, Response, StdError, StdResult, Storage, Uint128,
};
use nibiru_std::cw_state::Bound;

use nibiru_std::legacy_dec::LegacyDec as Dec;
use x_staking::msg::ValidatorStake;
use x_staking::types::{AccAddr, ValAddr};

use crate::coins::{coins_to_string, Coin, DecCoins};
use crate::msg::HostMsg;
use crate::state::{
    add_to_pool, HistoricalRewards, StartingInfo, ValidatorRewards,
    COMMUNITY_POOL, CONFIG, HISTORICAL, PARAMS, SLASHES, STARTING_INFOS,
    VALIDATORS, WITHDRAW_ADDRS,
};

/// One validator's part of a block's fees.
pub struct Share {
    pub validator: ValAddr,
    pub commission_rate: Dec,
    pub power: u64,
}

fn load_validator(
    storage: &dyn Storage,
    validator: &[u8],
) -> StdResult<ValidatorRewards> {
    VALIDATORS
        .may_load(storage, validator)?
        .ok_or_else(|| StdError::generic_err("no validator distribution info"))
}

/// What `shares` are worth in tokens, rounded by `divide`.
fn price(
    validator: &ValidatorStake,
    shares: Dec,
    divide: fn(Dec, Dec) -> StdResult<Dec>,
) -> StdResult<Dec> {
    divide(
        shares.mul_int(validator.tokens)?,
        validator.delegator_shares,
    )
}

/// Splits fees among last block's voters by power. The community pool gets
/// the tax and every rounding remainder.
pub fn allocate(
    storage: &mut dyn Storage,
    fees: &DecCoins,
    shares: Vec<Share>,
) -> StdResult<Response<HostMsg>> {
    let total: u128 = shares.iter().map(|s| u128::from(s.power)).sum();
    let mut response = Response::new();
    let mut remaining = fees.clone();
    if total > 0 {
        let total = Dec::from_int(Uint128::from(total));
        let kept = Dec::ONE.sub(PARAMS.load(storage)?.community_tax)?;
        let distributed = fees.map(|amount| amount.mul_truncate(kept))?;
        for share in shares {
            let power = Dec::from_int(Uint128::from(share.power));
            let fraction = power.quo_truncate(total)?;
            let reward =
                distributed.map(|amount| amount.mul_truncate(fraction))?;
            remaining = remaining.sub(&reward)?;
            response =
                allocate_to_validator(storage, &share, &reward, response)?;
        }
    }
    add_to_pool(storage, &remaining)?;
    Ok(response)
}

fn allocate_to_validator(
    storage: &mut dyn Storage,
    share: &Share,
    reward: &DecCoins,
    response: Response<HostMsg>,
) -> StdResult<Response<HostMsg>> {
    let commission = reward.map(|amount| amount.mul(share.commission_rate))?;
    VALIDATORS.update(
        storage,
        &share.validator.0,
        |record| -> StdResult<_> {
            let mut record = record.unwrap_or_default();
            record.commission = record.commission.add(&commission)?;
            record.current = record.current.add(&reward.sub(&commission)?)?;
            record.outstanding = record.outstanding.add(reward)?;
            Ok(record)
        },
    )?;
    let event = |name: &str, amount: &DecCoins| {
        amount_event(name, amount.to_string())
            .add_attribute("validator", share.validator.to_string())
    };
    Ok(response
        .add_event(event("commission", &commission))
        .add_event(event("rewards", reward)))
}

/// The Go module emits an empty amount for no coins. The host rejects empty
/// attribute values, so the attribute is left out instead.
fn amount_event(name: &str, amount: String) -> Event {
    let event = Event::new(name);
    if amount.is_empty() {
        return event;
    }
    event.add_attribute("amount", amount)
}

/// Starts the records of a new validator.
pub fn create_validator(
    storage: &mut dyn Storage,
    validator: &[u8],
) -> StdResult<()> {
    let first = HistoricalRewards {
        ratio: DecCoins::default(),
        references: 1,
    };
    HISTORICAL.save(storage, (validator, 0), &first)?;
    let record = ValidatorRewards {
        period: 1,
        ..Default::default()
    };
    VALIDATORS.save(storage, validator, &record)
}

/// Pays the last commission, gives the pool what remains, and deletes every
/// record of the validator.
pub fn remove_validator(
    storage: &mut dyn Storage,
    operator: &ValAddr,
) -> StdResult<Response<HostMsg>> {
    let validator = operator.0.as_slice();
    let record = VALIDATORS.may_load(storage, validator)?.unwrap_or_default();
    let (coins, change) = record.commission.truncate()?;
    let unclaimed = record.outstanding.sub(&record.commission)?;
    add_to_pool(storage, &change.add(&unclaimed)?)?;
    let response = pay(storage, &operator.account(), &coins)?;

    VALIDATORS.remove(storage, validator);
    SLASHES.sub_prefix(validator).clear(storage, None);
    HISTORICAL.prefix(validator).clear(storage, None);
    Ok(response)
}

/// The accumulated ratio if the current period ended now.
fn ending_ratio(
    storage: &dyn Storage,
    validator: &[u8],
    record: &ValidatorRewards,
    tokens: Uint128,
) -> StdResult<DecCoins> {
    let last = record.period.checked_sub(1).ok_or_else(|| {
        StdError::generic_err("validator rewards have no period")
    })?;
    let ratio = HISTORICAL.load(storage, (validator, last))?.ratio;
    if tokens.is_zero() {
        return Ok(ratio);
    }
    let tokens = Dec::from_int(tokens);
    ratio.add(&record.current.map(|amount| amount.quo_truncate(tokens))?)
}

/// Ends the current period and returns it with its accumulated ratio. The
/// caller saves `record`.
fn end_period(
    storage: &mut dyn Storage,
    validator: &[u8],
    record: &mut ValidatorRewards,
    tokens: Uint128,
) -> StdResult<(u64, DecCoins)> {
    let ratio = ending_ratio(storage, validator, record, tokens)?;
    let current = std::mem::take(&mut record.current);
    if tokens.is_zero() {
        // Nobody can claim rewards of a validator without tokens.
        add_to_pool(storage, &current)?;
        record.outstanding = record.outstanding.sub(&current)?;
    }
    let ended = record.period;
    drop_reference(storage, validator, ended - 1)?;
    let historical = HistoricalRewards {
        ratio: ratio.clone(),
        references: 1,
    };
    HISTORICAL.save(storage, (validator, ended), &historical)?;
    record.period += 1;
    Ok((ended, ratio))
}

/// Ends the period without touching any delegation.
pub fn advance_period(
    storage: &mut dyn Storage,
    validator: &[u8],
    tokens: Uint128,
) -> StdResult<u64> {
    let mut record = load_validator(storage, validator)?;
    let (ended, _) = end_period(storage, validator, &mut record, tokens)?;
    VALIDATORS.save(storage, validator, &record)?;
    Ok(ended)
}

fn add_reference(
    storage: &mut dyn Storage,
    validator: &[u8],
    period: u64,
) -> StdResult<()> {
    let key = (validator, period);
    let mut historical = HISTORICAL.load(storage, key)?;
    ensure!(
        historical.references <= 2,
        StdError::generic_err("reference count should never exceed 2")
    );
    historical.references += 1;
    HISTORICAL.save(storage, key, &historical)
}

fn drop_reference(
    storage: &mut dyn Storage,
    validator: &[u8],
    period: u64,
) -> StdResult<()> {
    let key = (validator, period);
    let mut historical = HISTORICAL.load(storage, key)?;
    match historical.references {
        0 => Err(StdError::generic_err("cannot set negative reference count")),
        1 => {
            HISTORICAL.remove(storage, key);
            Ok(())
        }
        _ => {
            historical.references -= 1;
            HISTORICAL.save(storage, key, &historical)
        }
    }
}

/// Records a delegation that starts earning after the last ended period.
pub fn start_delegation(
    storage: &mut dyn Storage,
    height: u64,
    delegator: &AccAddr,
    validator: &ValidatorStake,
    shares: Dec,
) -> StdResult<()> {
    let key = validator.operator.0.as_slice();
    let period = load_validator(storage, key)?.period;
    let previous_period = period.checked_sub(1).ok_or_else(|| {
        StdError::generic_err("validator rewards have no period")
    })?;
    add_reference(storage, key, previous_period)?;
    let info = StartingInfo {
        previous_period,
        // Truncate so a delegation cannot earn more than it is owed.
        stake: price(validator, shares, Dec::quo_truncate)?,
        height,
    };
    STARTING_INFOS.save(storage, (key, &delegator.0), &info)
}

/// Rewards from the delegation's start through a period with ratio `ending`.
fn earned(
    storage: &dyn Storage,
    height: u64,
    validator: &ValidatorStake,
    shares: Dec,
    start: StartingInfo,
    ending: &DecCoins,
) -> StdResult<DecCoins> {
    let key = validator.operator.0.as_slice();
    let mut rewards = DecCoins::default();
    if start.height == height {
        return Ok(rewards);
    }
    let mut period = start.previous_period;
    let mut tokens = start.stake;
    let mut starting = HISTORICAL.load(storage, (key, period))?.ratio;
    let mut add = |tokens: Dec, from: &DecCoins, to: &DecCoins| {
        let part = to.sub(from)?.map(|ratio| ratio.mul_truncate(tokens))?;
        rewards = rewards.add(&part)?;
        StdResult::Ok(())
    };

    if height > start.height {
        // Each slash ended a period. The stake shrinks from there on.
        let slashes = SLASHES.sub_prefix(key).range(
            storage,
            Some(Bound::inclusive((start.height, 0))),
            Some(Bound::inclusive((height, u64::MAX))),
            Order::Ascending,
        );
        for slash in slashes {
            let ((_, slash_period), fraction) = slash?;
            if slash_period <= period {
                continue;
            }
            let ratio = HISTORICAL.load(storage, (key, slash_period))?.ratio;
            add(tokens, &starting, &ratio)?;
            tokens = tokens.mul_truncate(Dec::ONE.sub(fraction)?)?;
            starting = ratio;
            period = slash_period;
        }
    }

    // Slashing step by step can round to slightly more than staking's single
    // computation. Go tolerates three atomics and treats more as corruption.
    let current = price(validator, shares, Dec::quo)?;
    if tokens > current {
        ensure!(
            tokens <= current.add(Dec::from_atomics("3")?)?,
            StdError::generic_err(format!(
                "calculated final stake {tokens} greater than current stake \
                 {current}"
            ))
        );
        tokens = current;
    }
    add(tokens, &starting, ending)?;
    Ok(rewards)
}

/// What a withdrawal at this height would earn, before truncation.
pub fn pending(
    storage: &dyn Storage,
    height: u64,
    delegator: &AccAddr,
    validator: &ValidatorStake,
    shares: Dec,
) -> StdResult<DecCoins> {
    let key = validator.operator.0.as_slice();
    let record = load_validator(storage, key)?;
    let start = load_start(storage, &delegator.0, key)?;
    let ending = ending_ratio(storage, key, &record, validator.tokens)?;
    earned(storage, height, validator, shares, start, &ending)
}

fn load_start(
    storage: &dyn Storage,
    delegator: &[u8],
    validator: &[u8],
) -> StdResult<StartingInfo> {
    STARTING_INFOS
        .may_load(storage, (validator, delegator))?
        .ok_or_else(|| StdError::generic_err("no delegation distribution info"))
}

/// Pays a delegation's rewards and deletes its record. Returns the whole
/// coins paid, or one zero coin.
pub fn withdraw(
    storage: &mut dyn Storage,
    height: u64,
    delegator: &AccAddr,
    validator: &ValidatorStake,
    shares: Dec,
) -> StdResult<(Vec<Coin>, Response<HostMsg>)> {
    let key = validator.operator.0.as_slice();
    let start = load_start(storage, &delegator.0, key)?;
    let start_period = start.previous_period;
    let mut record = load_validator(storage, key)?;
    let (_, ending) = end_period(storage, key, &mut record, validator.tokens)?;
    // Rounding can exceed what is left by the final digits.
    let rewards = earned(storage, height, validator, shares, start, &ending)?
        .intersect(&record.outstanding);
    let (mut coins, change) = rewards.truncate()?;

    record.outstanding = record.outstanding.sub(&rewards)?;
    VALIDATORS.save(storage, key, &record)?;
    add_to_pool(storage, &change)?;
    drop_reference(storage, key, start_period)?;
    STARTING_INFOS.remove(storage, (key, &delegator.0));

    let response = pay(storage, delegator, &coins)?;
    if coins.is_empty() {
        coins.push(Coin {
            denom: CONFIG.load(storage)?.base_denom,
            amount: Default::default(),
        });
    }
    let event = Event::new("withdraw_rewards")
        .add_attribute("amount", coins_to_string(&coins))
        .add_attribute("validator", validator.operator.to_string())
        .add_attribute("delegator", delegator.to_string());
    Ok((coins, response.add_event(event)))
}

/// Pays whole commission coins. The fraction stays as commission.
pub fn withdraw_commission(
    storage: &mut dyn Storage,
    operator: &AccAddr,
) -> StdResult<(Vec<Coin>, Response<HostMsg>)> {
    let validator = operator.0.as_slice();
    let mut record =
        VALIDATORS.may_load(storage, validator)?.unwrap_or_default();
    ensure!(
        !record.commission.is_empty(),
        StdError::generic_err("no validator commission to withdraw")
    );
    let (coins, change) = record.commission.truncate()?;
    record.commission = change;
    record.outstanding =
        record.outstanding.sub(&DecCoins::from_coins(&coins)?)?;
    VALIDATORS.save(storage, validator, &record)?;
    let event = amount_event("withdraw_commission", coins_to_string(&coins));
    let response = pay(storage, operator, &coins)?.add_event(event);
    Ok((coins, response))
}

/// Ends a period at the slash, so earlier rewards keep the full stake.
pub fn slash(
    storage: &mut dyn Storage,
    height: u64,
    validator: &ValidatorStake,
    fraction: Dec,
) -> StdResult<()> {
    ensure!(
        !fraction.is_negative() && fraction <= Dec::ONE,
        StdError::generic_err("slash fraction must be from 0 to 1")
    );
    let key = validator.operator.0.as_slice();
    let ended = advance_period(storage, key, validator.tokens)?;
    add_reference(storage, key, ended)?;
    SLASHES.save(storage, (key, height, ended), &fraction)
}

pub fn spend_pool(
    storage: &mut dyn Storage,
    amount: &DecCoins,
) -> StdResult<()> {
    let pool = COMMUNITY_POOL.load(storage)?.sub(amount).map_err(|_| {
        StdError::generic_err(
            "community pool does not have sufficient coins to distribute",
        )
    })?;
    COMMUNITY_POOL.save(storage, &pool)
}

/// Sends whole coins to the account's withdraw address.
fn pay(
    storage: &dyn Storage,
    account: &AccAddr,
    coins: &[Coin],
) -> StdResult<Response<HostMsg>> {
    if coins.is_empty() {
        return Ok(Response::new());
    }
    Ok(Response::new().add_message(HostMsg::SendFromModule {
        to: withdraw_address(storage, account)?,
        amount: coins.to_vec(),
    }))
}

pub fn withdraw_address(
    storage: &dyn Storage,
    account: &AccAddr,
) -> StdResult<AccAddr> {
    let address = WITHDRAW_ADDRS.may_load(storage, &account.0)?;
    Ok(address.map_or_else(|| account.clone(), |to| AccAddr(to.0)))
}
