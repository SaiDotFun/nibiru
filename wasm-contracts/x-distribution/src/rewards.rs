//! F1 reward accounting. Rewards per token accumulate over periods, and a
//! period ends whenever a validator's stake changes. A delegation earns its
//! stake times the difference between two periods' accumulated ratios.
use nibiru_std::cw::{
    ensure, Event, Order, Response, StdError, StdResult, Storage,
};
use nibiru_std::cw_state::Bound;

use crate::decimal::{coins_to_string, Coin, Dec, DecCoins};
use crate::msg::{HostMsg, Stake};
use crate::state::{
    add_to_pool, HistoricalRewards, StartingInfo, ValidatorRewards,
    COMMUNITY_POOL, CONFIG, HISTORICAL, PARAMS, SLASHES, STARTING_INFOS,
    VALIDATORS, WITHDRAW_ADDRS,
};
use crate::{account_string, operator_string};

/// One validator's part of a block's fees.
pub struct Share {
    pub validator: Vec<u8>,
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

impl Stake {
    fn price(&self, divide: fn(Dec, Dec) -> StdResult<Dec>) -> StdResult<Dec> {
        divide(
            self.shares.mul_int(self.validator_tokens)?,
            self.validator_shares,
        )
    }
}

/// Splits fees among last block's voters by power. The community pool gets
/// the tax and every rounding remainder.
pub fn allocate(
    storage: &mut dyn Storage,
    fees: &DecCoins,
    shares: Vec<Share>,
    mut response: Response<HostMsg>,
) -> StdResult<Response<HostMsg>> {
    let total: u128 = shares.iter().map(|s| u128::from(s.power)).sum();
    let mut remaining = fees.clone();
    if total > 0 {
        let total = Dec::try_from(nibiru_std::cw::Uint256::from(total))?;
        let kept = Dec::one().sub(PARAMS.load(storage)?.community_tax)?;
        let distributed = fees.map(|amount| amount.mul_truncate(kept))?;
        for share in shares {
            let power =
                Dec::try_from(nibiru_std::cw::Uint256::from(share.power))?;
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
    VALIDATORS.update(storage, &share.validator, |record| -> StdResult<_> {
        let mut record = record.unwrap_or_default();
        record.commission = record.commission.add(&commission)?;
        record.current = record.current.add(&reward.sub(&commission)?)?;
        record.outstanding = record.outstanding.add(reward)?;
        Ok(record)
    })?;
    let operator = operator_string(&share.validator)?;
    let event = |name: &str, amount: &DecCoins| {
        amount_event(name, amount.to_string())
            .add_attribute("validator", &operator)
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
    validator: &[u8],
    response: Response<HostMsg>,
) -> StdResult<Response<HostMsg>> {
    let record = VALIDATORS.may_load(storage, validator)?.unwrap_or_default();
    let (coins, change) = record.commission.truncate()?;
    let unclaimed = record.outstanding.sub(&record.commission)?;
    add_to_pool(storage, &change.add(&unclaimed)?)?;
    let response = pay(storage, validator, &coins, response)?;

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
    tokens: Dec,
) -> StdResult<DecCoins> {
    let last = record.period.checked_sub(1).ok_or_else(|| {
        StdError::generic_err("validator rewards have no period")
    })?;
    let ratio = HISTORICAL.load(storage, (validator, last))?.ratio;
    if tokens.is_zero() {
        return Ok(ratio);
    }
    ratio.add(&record.current.map(|amount| amount.quo_truncate(tokens))?)
}

/// Ends the current period and returns it with its accumulated ratio. The
/// caller saves `record`.
fn end_period(
    storage: &mut dyn Storage,
    validator: &[u8],
    record: &mut ValidatorRewards,
    tokens: Dec,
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
    tokens: Dec,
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
    delegator: &[u8],
    validator: &[u8],
    stake: &Stake,
) -> StdResult<()> {
    let period = load_validator(storage, validator)?.period;
    let previous_period = period.checked_sub(1).ok_or_else(|| {
        StdError::generic_err("validator rewards have no period")
    })?;
    add_reference(storage, validator, previous_period)?;
    let info = StartingInfo {
        previous_period,
        // Truncate so a delegation cannot earn more than it is owed.
        stake: stake.price(Dec::quo_truncate)?,
        height,
    };
    STARTING_INFOS.save(storage, (validator, delegator), &info)
}

/// Rewards from the delegation's start through a period with ratio `ending`.
fn earned(
    storage: &dyn Storage,
    height: u64,
    validator: &[u8],
    start: StartingInfo,
    stake: &Stake,
    ending: &DecCoins,
) -> StdResult<DecCoins> {
    let mut rewards = DecCoins::default();
    if start.height == height {
        return Ok(rewards);
    }
    let mut period = start.previous_period;
    let mut tokens = start.stake;
    let mut starting = HISTORICAL.load(storage, (validator, period))?.ratio;
    let mut add = |tokens: Dec, from: &DecCoins, to: &DecCoins| {
        let part = to.sub(from)?.map(|ratio| ratio.mul_truncate(tokens))?;
        rewards = rewards.add(&part)?;
        StdResult::Ok(())
    };

    if height > start.height {
        // Each slash ended a period. The stake shrinks from there on.
        let slashes = SLASHES.sub_prefix(validator).range(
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
            let ratio =
                HISTORICAL.load(storage, (validator, slash_period))?.ratio;
            add(tokens, &starting, &ratio)?;
            tokens = tokens.mul_truncate(Dec::one().sub(fraction)?)?;
            starting = ratio;
            period = slash_period;
        }
    }

    // Slashing step by step can round to slightly more than staking's single
    // computation. Go tolerates three atomics and treats more as corruption.
    let current = stake.price(Dec::quo)?;
    if tokens > current {
        ensure!(
            tokens <= current.add(Dec::atomics(3))?,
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
    delegator: &[u8],
    validator: &[u8],
    stake: &Stake,
) -> StdResult<DecCoins> {
    let record = load_validator(storage, validator)?;
    let start = load_start(storage, delegator, validator)?;
    let tokens = stake.validator_tokens.try_into()?;
    let ending = ending_ratio(storage, validator, &record, tokens)?;
    earned(storage, height, validator, start, stake, &ending)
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
    delegator: &[u8],
    validator: &[u8],
    stake: &Stake,
    response: Response<HostMsg>,
) -> StdResult<(Vec<Coin>, Response<HostMsg>)> {
    let start = load_start(storage, delegator, validator)?;
    let start_period = start.previous_period;
    let mut record = load_validator(storage, validator)?;
    let tokens = stake.validator_tokens.try_into()?;
    let (_, ending) = end_period(storage, validator, &mut record, tokens)?;
    // Rounding can exceed what is left by the final digits.
    let rewards = earned(storage, height, validator, start, stake, &ending)?
        .intersect(&record.outstanding);
    let (mut coins, change) = rewards.truncate()?;

    record.outstanding = record.outstanding.sub(&rewards)?;
    VALIDATORS.save(storage, validator, &record)?;
    add_to_pool(storage, &change)?;
    drop_reference(storage, validator, start_period)?;
    STARTING_INFOS.remove(storage, (validator, delegator));

    let response = pay(storage, delegator, &coins, response)?;
    if coins.is_empty() {
        coins.push(Coin {
            denom: CONFIG.load(storage)?.base_denom,
            amount: Default::default(),
        });
    }
    let event = Event::new("withdraw_rewards")
        .add_attribute("amount", coins_to_string(&coins))
        .add_attribute("validator", operator_string(validator)?)
        .add_attribute("delegator", account_string(delegator)?);
    Ok((coins, response.add_event(event)))
}

/// Pays whole commission coins. The fraction stays as commission.
pub fn withdraw_commission(
    storage: &mut dyn Storage,
    validator: &[u8],
) -> StdResult<(Vec<Coin>, Response<HostMsg>)> {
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
    let response =
        pay(storage, validator, &coins, Response::new())?.add_event(event);
    Ok((coins, response))
}

/// Ends a period at the slash, so earlier rewards keep the full stake.
pub fn slash(
    storage: &mut dyn Storage,
    height: u64,
    validator: &[u8],
    tokens: Dec,
    fraction: Dec,
) -> StdResult<()> {
    ensure!(
        !fraction.is_negative() && fraction <= Dec::one(),
        StdError::generic_err("slash fraction must be from 0 to 1")
    );
    let ended = advance_period(storage, validator, tokens)?;
    add_reference(storage, validator, ended)?;
    SLASHES.save(storage, (validator, height, ended), &fraction)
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
    account: &[u8],
    coins: &[Coin],
    response: Response<HostMsg>,
) -> StdResult<Response<HostMsg>> {
    if coins.is_empty() {
        return Ok(response);
    }
    Ok(response.add_message(HostMsg::SendFromModule {
        to: withdraw_address(storage, account)?,
        amount: coins.to_vec(),
    }))
}

pub fn withdraw_address(
    storage: &dyn Storage,
    account: &[u8],
) -> StdResult<String> {
    match WITHDRAW_ADDRS.may_load(storage, account)? {
        Some(address) => account_string(&address),
        None => account_string(account),
    }
}
